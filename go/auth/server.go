package auth

import (
	"crypto"
	"encoding/base64"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/dueckminor/home-assistant-addons/go/services/smtp"
	"github.com/dueckminor/home-assistant-addons/go/utils/crypto/rand"
	"github.com/dueckminor/home-assistant-addons/go/utils/ginutil"

	"github.com/dueckminor/home-assistant-addons/go/embed/auth_dist"

	"github.com/gin-contrib/cors"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt"
)

func NewAuthServer(r *gin.Engine, distDir string, dataDir string) (a *AuthServer, err error) {
	a = new(AuthServer)
	a.dataDir = dataDir
	a.clients = NewAuthClientConfigManager(path.Join(dataDir, "clients"))

	a.config, err = NewAuthServerConfigFile(path.Join(dataDir, "server.yml"))
	if err != nil {
		return nil, err
	}

	a.users, err = NewUsers(dataDir)
	if err != nil {
		return nil, err
	}

	a.loginLimiter = NewDefaultLoginRateLimiter()

	if distDir != "" {
		ginutil.ServeFromUri(r, distDir)
	} else {
		ginutil.ServeEmbedFS(r, auth_dist.FS, "dist")
	}

	a.Register(r)
	return a, nil
}

type AuthServer struct {
	dataDir      string
	config       *AuthServerConfig
	clients      AuthClientConfigManager
	sessionStore sessions.Store
	users        Users
	loginLimiter *LoginRateLimiter
	// for the password reset
	hostname   string
	domain     string
	smtpClient *smtp.Client
	clientCA   clientCertIssuer
}

// clientCertIssuer is the subset of pki.ClientCA needed by the auth server.
// Using an interface avoids importing the pki package from auth.
type clientCertIssuer interface {
	IssueClientCert(name string) (pfxData []byte, password string, err error)
	CACertPEM() string
}

// SetClientCA registers a client CA so authenticated users can generate and download PKCS#12 certs.
func (a *AuthServer) SetClientCA(ca clientCertIssuer) {
	a.clientCA = ca
}

func (a *AuthServer) Register(r *gin.Engine) {

	store := a.GetSessionStore()

	// Configure CORS to allow the 'next' header and credentials
	config := cors.DefaultConfig()
	config.AllowAllOrigins = true
	config.AllowCredentials = true
	config.AllowHeaders = append(config.AllowHeaders, "next")
	r.Use(cors.New(config))
	r.Use(authSecurityHeadersMiddleware())

	rg := r.Group("")
	rg.Use(sessions.Sessions("MYPI_AUTH_SESSION", store))
	rg.POST("/login", a.loginRateLimitMiddleware(), a.login)
	rg.POST("/logout", a.handleLogout)
	rg.GET("/status", a.handleStatus)
	rg.GET("/oauth/authorize", a.handleOauthAuthorize)
	rg.POST("/oauth/token", a.handleOauthToken)
	rg.POST("/send_reset_password_mail", a.sendResetPasswordMail)
	rg.POST("/reset_password", a.resetPassword)

	authed := rg.Group("")
	authed.Use(a.requireAuth)
	authed.POST("/certificates", a.generateCertificate)
	authed.GET("/ca-cert", a.downloadCACert)
}

func (a *AuthServer) loginRateLimitMiddleware() gin.HandlerFunc {
	if a.loginLimiter == nil {
		return func(c *gin.Context) {
			c.Next()
		}
	}
	return a.loginLimiter.Middleware()
}

func (a *AuthServer) Users() Users {
	return a.users
}

func (a *AuthServer) GetPublicKey() (p crypto.PublicKey) {
	return a.config.JWTKey.Public()
}

func (a *AuthServer) GetAuthClientConfig(clientId string) (c *AuthClientConfig, err error) {
	return a.clients.NewAuthClientConfig(clientId, false)
}

// SessionMaxAge is the lifetime of the session cookies. The gateway sessions
// are renewed while they are in use (see sessionRefreshInterval), so this is
// effectively the maximum period of inactivity.
const SessionMaxAge = 30 * 24 * time.Hour

func (a *AuthServer) GetSessionStore() sessions.Store {
	if a.sessionStore == nil {
		store := cookie.NewStore(a.config.AuthKey, a.config.EncKey)
		store.Options(sessions.Options{
			Path:     "/",
			MaxAge:   int(SessionMaxAge.Seconds()),
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
		})
		a.sessionStore = store
	}
	return a.sessionStore
}

func (a *AuthServer) EnableSMTP(hostname string, domain string, smtpClient *smtp.Client) {
	a.hostname = hostname
	a.domain = domain
	a.smtpClient = smtpClient
}

func (a *AuthServer) login(c *gin.Context) {
	var params struct {
		Username string
		Password string
	}
	err := c.BindJSON(&params)
	if err != nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}

	if !a.users.CheckPassword(params.Username, params.Password) {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}

	session := sessions.Default(c)

	secret, _ := session.Get("secret").(string)

	if len(secret) == 0 {
		domain := ""
		host, _, _ := net.SplitHostPort(c.Request.Host)
		addr := net.ParseIP(host)
		if addr != nil {
			origin := c.Request.Header["Origin"]
			if len(origin) == 1 {
				uri, _ := url.Parse(origin[0])
				host = uri.Hostname()
				addr = net.ParseIP(host)
			}
		}

		if addr == nil {
			hostParts := strings.Split(host, ".")
			if len(hostParts) > 1 {
				domain = strings.Join(hostParts[1:], ".")
			}
		}

		secret, _ = rand.GetString(48)
		session.Set("secret", secret)
		session.Set("domain", domain)
		session.Set("username", params.Username)
		err = session.Save()
		if err != nil {
			c.AbortWithStatus(http.StatusInternalServerError)
		}
	}
	c.Data(http.StatusOK, "text/plain", []byte("OK"))
}

type ClaimsWithScope struct {
	Scopes []string `json:"scopes,omitempty"`
	jwt.StandardClaims
}

func (a *AuthServer) handleOauthAuthorize(c *gin.Context) {
	session := sessions.Default(c)
	secret, _ := session.Get("secret").(string)

	if len(secret) > 0 {
		authRequest, err := NewRequest()
		if err != nil {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}

		values := c.Request.URL.Query()
		authRequest.RedirectURI = values.Get("redirect_uri")
		redirectURI, err := url.Parse(authRequest.RedirectURI)
		if err != nil {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		values = redirectURI.Query()
		values.Add("code", authRequest.Id)
		redirectURI.RawQuery = values.Encode()
		c.Header("Location", redirectURI.String())
		c.AbortWithStatus(http.StatusFound)
	}

	c.Request.URL.Path = "/"
	c.Header("Location", c.Request.URL.String())
	c.AbortWithStatus(http.StatusFound)
}

type OauthTokenResponse struct {
	AccessToken string `json:"access_token"`
}

func (a *AuthServer) basicAuth(c *gin.Context) string {
	s := strings.SplitN(c.Request.Header.Get("Authorization"), " ", 2)
	if len(s) != 2 {
		return ""
	}
	b, err := base64.StdEncoding.DecodeString(s[1])
	if err != nil {
		return ""
	}
	pair := strings.SplitN(string(b), ":", 2)
	if len(pair) != 2 {
		return ""
	}

	clientID := pair[0]
	if len(clientID) == 0 {
		return ""
	}
	if strings.Contains(clientID, "..") || strings.ContainsAny(clientID, "/\\") {
		return ""
	}

	clientConfig, err := a.clients.GewAuthClientConfig(clientID)
	if err != nil {
		return ""
	}
	if clientConfig.ClientSecret != pair[1] {
		return ""
	}

	return clientID
}

func (a *AuthServer) handleOauthToken(c *gin.Context) {
	err := c.Request.ParseForm()
	if err != nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	code := c.Request.Form.Get("code")
	grantType := c.Request.Form.Get("grant_type")
	responseType := c.Request.Form.Get("response_type")
	redirectURI := c.Request.Form.Get("redirect_uri")
	clientID := c.Request.Form.Get("client_id")

	if grantType != "authorization_code" {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if responseType != "token" {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}

	username := a.basicAuth(c)
	if username != clientID {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}

	authRequest := GetRequest(code)
	if authRequest == nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if authRequest.RedirectURI != redirectURI {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, ClaimsWithScope{})
	jwt, _ := token.SignedString(a.config.JWTKey.RSA())

	response := OauthTokenResponse{
		AccessToken: jwt,
	}
	c.AbortWithStatusJSON(http.StatusOK, response)
}

func (a *AuthServer) handleLogout(c *gin.Context) {
	session := sessions.Default(c)
	session.Clear()
	err := session.Save()
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	c.AbortWithStatus(http.StatusAccepted)
}

func (a *AuthServer) sendResetPasswordMail(c *gin.Context) {
	payload := struct {
		Mail string
	}{}

	c.BindJSON(&payload)

	if payload.Mail == "" {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}

	if a.smtpClient == nil {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}

	go func() {

		user, err := a.Users().StartPasswordReset(payload.Mail)
		if err != nil {
			return
		}

		resetURL := "https://" + a.hostname + "?password_reset=" + user.ResetToken
		a.smtpClient.SendPasswordResetEmail(user.Mail, user.ResetToken, resetURL)
	}()

	c.AbortWithStatus(http.StatusAccepted)
}

func (a *AuthServer) resetPassword(c *gin.Context) {
	payload := struct {
		Token    string
		Password string
	}{}

	c.BindJSON(&payload)

	if payload.Token == "" || payload.Password == "" {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}

	err := a.Users().PasswordReset(payload.Token, payload.Password)
	if err != nil {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}

	c.AbortWithStatus(http.StatusAccepted)
}

type status struct {
	Username string `json:"username"`
}

func (a *AuthServer) handleStatus(c *gin.Context) {
	session := sessions.Default(c)

	username, _ := session.Get("username").(string)

	c.AbortWithStatusJSON(http.StatusOK, status{
		Username: username,
	})
}

func (a *AuthServer) requireAuth(c *gin.Context) {
	session := sessions.Default(c)
	if username, _ := session.Get("username").(string); username == "" {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	c.Next()
}

func (a *AuthServer) generateCertificate(c *gin.Context) {
	if a.clientCA == nil {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	var params struct {
		Name string `json:"name"`
		// Profile: true delivers an Apple configuration profile
		// (.mobileconfig, password embedded), false a plain .p12 file.
		Profile bool `json:"profile"`
	}
	if err := c.ShouldBindJSON(&params); err != nil || params.Name == "" {
		session := sessions.Default(c)
		params.Name, _ = session.Get("username").(string)
	}
	if params.Name == "" {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}

	pfxData, password, err := a.clientCA.IssueClientCert(params.Name)
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}

	if params.Profile {
		// Apple configuration profile with the password embedded, so iOS
		// installs the certificate without asking for a password.
		profile, err := buildMobileconfig(params.Name, pfxData, password)
		if err != nil {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		c.Header("Content-Disposition", "attachment; filename=\""+params.Name+".mobileconfig\"")
		c.Data(http.StatusOK, "application/x-apple-aspen-config", profile)
		return
	}

	c.Header("Content-Disposition", "attachment; filename=\""+params.Name+".p12\"")
	c.Header("X-PKCS12-Password", password)
	// A generic MIME type makes iOS save a plain file (instead of offering
	// to install it for Safari only), which other apps (e.g. the Home
	// Assistant app) can import.
	c.Data(http.StatusOK, "application/octet-stream", pfxData)
}

func (a *AuthServer) downloadCACert(c *gin.Context) {
	if a.clientCA == nil {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	c.Header("Content-Disposition", "attachment; filename=\"gateway-ca.pem\"")
	c.Data(http.StatusOK, "application/x-pem-file", []byte(a.clientCA.CACertPEM()))
}
