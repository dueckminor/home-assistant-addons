package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/dueckminor/home-assistant-addons/go/auth"
	"github.com/dueckminor/home-assistant-addons/go/embed/gateway_dist"
	"github.com/dueckminor/home-assistant-addons/go/services/acme"
	"github.com/dueckminor/home-assistant-addons/go/services/dns"
	"github.com/dueckminor/home-assistant-addons/go/services/homeassistant"
	"github.com/dueckminor/home-assistant-addons/go/services/localmetrics"
	"github.com/dueckminor/home-assistant-addons/go/services/smtp"
	"github.com/dueckminor/home-assistant-addons/go/utils/ginutil"
	"github.com/dueckminor/home-assistant-addons/go/utils/network"
	"github.com/dueckminor/home-assistant-addons/go/utils/pki"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func NewGateway(dataDir string, distGateway string, distAuth string) (g *Gateway, err error) {

	configFile := path.Join(dataDir, "config.yml")

	g = &Gateway{
		distGateway: distGateway,
		distAuth:    distAuth,
		dataDir:     dataDir,
	}

	g.config, err = loadConfig(configFile)
	if err != nil {
		return nil, err
	}

	if err = g.initAuthServer(); err != nil {
		return nil, fmt.Errorf("initialize authentication server: %w", err)
	}

	return g, nil
}

type Gateway struct {
	cancel func()
	config *Config

	distGateway string
	distAuth    string
	dataDir     string

	wg sync.WaitGroup

	authServer  *auth.AuthServer
	authClient  *auth.AuthClient
	authHandler *gin.Engine

	clientCA *pki.ClientCA

	dnsServer dns.Server

	acmeClient acme.Client

	httpServer  network.HttpToHttps
	httpsServer network.TLSProxy

	externalIPv4 dns.ExternalIP
	externalIPv6 dns.ExternalIP

	metricsStore     *localmetrics.Store
	metricsCollector *MetricsCollector

	debug bool
}

func (g *Gateway) EnableDebugMode() {
	g.debug = true
}

func (g *Gateway) Wait() {
	g.wg.Wait()
}

func (g *Gateway) startMetricsCollector() {
	store, err := localmetrics.NewStore(path.Join(g.dataDir, "metrics.db"))
	if err != nil {
		fmt.Printf("failed to open metrics store: %v\n", err)
		return
	}
	g.metricsStore = store
	g.metricsCollector = NewMetricsCollector(store)
	store.StartBackgroundCleanup(90)
	fmt.Println("metrics collector started")
}

func (g *Gateway) metricCallback(metric network.Metric) {
	if g.metricsCollector != nil {
		g.metricsCollector.RecordMetric(metric)
	}
}

func (g *Gateway) Start(ctx context.Context, dnsPort int, httpPort int, httpsPort int, configPort int) (err error) {
	ctx, g.cancel = context.WithCancel(ctx)

	defer func() {
		if err != nil {
			g.cancel()
		}
	}()

	err = g.StartDNS(ctx, dnsPort)
	for _, domain := range g.config.Domains {
		if domain.Redirect != nil && domain.Redirect.Target != "" {
			continue
		}
		g.dnsServer.AddDomains(domain.Name)
	}

	// Start metrics collector with local SQLite storage
	g.startMetricsCollector()

	if err == nil {
		err = g.StartHttpServer(ctx, httpPort)
	}
	if err == nil {
		err = g.StartHttpsServer(ctx, httpsPort)
	}
	if err == nil {
		err = g.StartAcmeClient(ctx)
	}
	if err == nil {
		primaryDomain := ""
		for _, domain := range g.config.Domains {
			if domain.Redirect == nil || domain.Redirect.Target == "" {
				primaryDomain = domain.Name
				break
			}
		}
		g.clientCA, err = pki.NewClientCA(path.Join(g.dataDir, "mtls"), primaryDomain)
		if err == nil {
			g.authServer.SetClientCA(g.clientCA)
		}
	}
	if err == nil {
		err = g.StartUI(ctx, 8099)
	}

	for _, domain := range g.config.Domains {
		g.startDomain(domain)
	}

	authRoute := g.config.GetAuthRoute()
	if authRoute != nil {
		g.startAuthServer(authRoute)

		smtpClient := g.GetSMTPClient()
		if smtpClient != nil {
			g.authServer.EnableSMTP(authRoute.GetHostname(), authRoute.domain.Name, smtpClient)
		}

	}

	for _, domain := range g.config.Domains {
		for _, route := range domain.Routes {
			if route.Target != "@auth" {
				g.startRoute(route)
			}
		}

		if domain.Redirect != nil && domain.Redirect.Target != "" {
			g.httpServer.SetHandler("supervisor."+domain.Name, http.HandlerFunc(g.redirectToSupervisor))
		}
	}

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Minute):
				if g.externalIPv4 != nil {
					go g.externalIPv4.Refresh()
				}
				if g.externalIPv6 != nil {
					go g.externalIPv6.Refresh()
				}
			}
		}
	}()

	return nil
}

func (g *Gateway) redirectToSupervisor(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	debugTokenPath := path.Join(g.dataDir, "debug_token")
	debugToken := ""
	if tokenBytes, err := os.ReadFile(debugTokenPath); err == nil {
		debugToken = strings.TrimSpace(string(tokenBytes))
	}
	if debugToken == "" || r.Header.Get("Authorization") != "Bearer "+debugToken {
		http.Error(w, "Supervisor access is not allowed", http.StatusForbidden)
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), r.Method, "http://supervisor"+r.URL.Path, r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Copy headers from original request
	for name, values := range r.Header {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}

	req.Header.Set("Authorization", "Bearer "+os.Getenv("SUPERVISOR_TOKEN"))

	// Copy query parameters
	req.URL.RawQuery = r.URL.RawQuery

	// Forward the request
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	// Copy response headers
	for name, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}

	// Copy status code and body
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

func (g *Gateway) startRoute(route *ConfigRoute) {
	hostname := route.GetHostname()

	if strings.HasPrefix(route.Target, "http://") || strings.HasPrefix(route.Target, "https://") {
		options := network.ReverseProxyOptions{
			UseTargetHostname: route.Options.UseTargetHostname,
			InsecureTLS:       route.Options.Insecure,
			Auth:              route.Options.Auth,
			AuthSecret:        route.Options.AuthSecret,
			MetricCallback:    g.metricCallback,
		}
		if route.Options.Debug {
			options.TraceFile = g.traceFileName(hostname)
		}
		if options.Auth {
			if g.authClient == nil {
				return
			}
			options.AuthClient = new(auth.AuthClient)
			*options.AuthClient = *g.authClient
			options.SessionStore = g.authServer.GetSessionStore()
		}
		g.httpsServer.AddHandler(hostname, network.NewHostImplReverseProxy(route.Target, options))
		if options.Auth && g.clientCA != nil {
			g.httpsServer.SetClientCA(hostname, g.clientCA.Pool())
		}
	}
	if strings.HasPrefix(route.Target, "tcp://") {
		g.httpsServer.AddHandler(hostname, network.NewDialTCPRaw("tcp", route.Target[6:]))
	}
	if strings.HasPrefix(route.Target, "proxy+tcp://") {
		g.httpsServer.AddHandler(hostname, network.NewProxyDial(network.NewDialTCPRaw("tcp", route.Target[12:])))
	}
}

// traceFileName returns the file into which the trace for 'hostname' is
// written: <dataDir>/traces/<hostname>.txt
// It returns an empty string (no tracing) if the hostname is not safe to be
// used as a file name.
func (g *Gateway) traceFileName(hostname string) string {
	if hostname == "" || strings.ContainsAny(hostname, "/\\\x00") || strings.Contains(hostname, "..") {
		fmt.Printf("TRACE: refusing to trace invalid hostname %q\n", hostname)
		return ""
	}
	return path.Join(g.dataDir, "traces", hostname+".txt")
}

func (g *Gateway) stopRoute(route *ConfigRoute) {
	hostname := route.GetHostname()
	g.httpsServer.DeleteHandler(hostname)
}

func (g *Gateway) initAuthServer() error {
	r := gin.Default()
	_ = r.SetTrustedProxies(nil)

	r.Use(network.MetricMiddleware(g.metricCallback))
	r.Use(func(c *gin.Context) {
		c.Set("metric_classification", "auth_page")
		c.Next()
	})

	var err error
	g.authServer, err = auth.NewAuthServer(r, g.distAuth, path.Join(g.dataDir, "auth"))
	if err != nil {
		return err
	}
	g.authHandler = r
	return nil
}

func (g *Gateway) startAuthServer(route *ConfigRoute) {
	if g.authClient != nil {
		panic("only one auth-server allowed")
	}

	acc, err := g.authServer.GetAuthClientConfig("gateway")
	if err != nil {
		panic(err)
	}

	hostname := route.GetHostname()

	g.authClient = &auth.AuthClient{
		AuthURI:      "https://" + hostname,
		ClientID:     acc.ClientId,
		ClientSecret: acc.ClientSecret,
		ServerKey:    g.authServer.GetPublicKey(),
		Secret:       "",
	}

	g.httpsServer.AddHandler(hostname, g.authHandler)
}

func (g *Gateway) AddDomain(domain ConfigDomain) (ConfigDomain, error) {
	existingDomain := g.config.GetDomainByName(domain.Name)
	if existingDomain != nil {
		return ConfigDomain{}, fmt.Errorf("domain %q already exists", domain.Name)
	}
	domain.Guid = uuid.New().String()

	g.startDomain(&domain)

	for _, route := range domain.Routes {
		route.Guid = uuid.New().String()
		route.domain = &domain
		if route.Target == "@auth" {
			g.startAuthServer(route)
		}
		g.startRoute(route)
	}

	g.config.Domains = append(g.config.Domains, &domain)
	g.config.save()
	return domain, nil
}

func (g *Gateway) DelDomain(guid string) error {
	existingDomain := g.config.DeleteDomain(guid)
	if existingDomain == nil {
		return fmt.Errorf("domain with guid %q not found", guid)
	}

	for _, route := range existingDomain.Routes {
		g.stopRoute(route)
	}
	g.stopDomain(existingDomain)

	g.config.save()
	return nil
}

func (g *Gateway) AddRoute(domainGuid string, route ConfigRoute) (ConfigRoute, error) {
	route.Guid = uuid.New().String()
	domain := g.config.GetDomain(domainGuid)
	if domain == nil {
		return ConfigRoute{}, fmt.Errorf("domain with guid %q not found", domainGuid)
	}
	domain.AddRoute(&route)
	g.startRoute(&route)
	g.config.save()
	return route, nil
}

func (g *Gateway) DelRoute(domainGuid string, routeGuid string) error {
	domain := g.config.GetDomain(domainGuid)
	if domain == nil {
		return fmt.Errorf("domain with guid %q not found", domainGuid)
	}
	route := domain.DeleteRoute(routeGuid)
	if route == nil {
		return fmt.Errorf("route with guid %q not found", routeGuid)
	}
	g.stopRoute(route)
	g.config.save()
	return nil
}

func (g *Gateway) UpdateRoute(domainGuid string, routeGuid string, route ConfigRoute) (ConfigRoute, error) {
	domain := g.config.GetDomain(domainGuid)
	if domain == nil {
		return ConfigRoute{}, fmt.Errorf("domain with guid %q not found", domainGuid)
	}
	existingRoute := domain.GetRoute(routeGuid)
	if existingRoute == nil {
		return ConfigRoute{}, fmt.Errorf("route with guid %q not found", routeGuid)
	}

	existingRoute.Options = route.Options
	if existingRoute.Hostname != route.Hostname {
		g.stopRoute(existingRoute)
		existingRoute.Hostname = route.Hostname
	}
	existingRoute.Target = route.Target
	g.startRoute(existingRoute)
	g.config.save()

	return *existingRoute, nil
}

func (g *Gateway) ExternalIPv4() (extIp dns.ExternalIP) {
	return g.externalIPv4
}

func (g *Gateway) ExternalIPv6() (extIp dns.ExternalIP) {
	return g.externalIPv6
}

func (g *Gateway) SetExternalIPv4(extIp dns.ExternalIP) {
	g.externalIPv4 = extIp
	g.dnsServer.SetExternalIPv4(extIp)
}

func (g *Gateway) SetExternalIPv6(extIp dns.ExternalIP) {
	g.externalIPv6 = extIp
	g.dnsServer.SetExternalIPv6(extIp)
}

// externalIPDisabled is the method to switch off an address family (e.g. an
// internet connection without IPv6): no A/AAAA records are answered for it.
const externalIPDisabled = "none"

func (g *Gateway) CreateExternalIPv4(method, params string) (extIp dns.ExternalIP, err error) {
	switch method {
	case "", externalIPDisabled:
		return nil, nil
	case "dns":
		return dns.NewExternalIP("ip4", params), nil
	}
	return nil, fmt.Errorf("unknown external ipv4 method %q", method)
}

func (g *Gateway) CreateExternalIPv6(method, params string) (extIp dns.ExternalIP, err error) {
	switch method {
	case "", externalIPDisabled:
		return nil, nil
	case "dns":
		return dns.NewExternalIP("ip6", params), nil
	case "homeassistant":
		return homeassistant.NewExternalIP(), nil
	}
	return nil, fmt.Errorf("unknown external ipv6 method %q", method)
}

func (g *Gateway) StartDNS(ctx context.Context, port int) (err error) {
	g.externalIPv4, err = g.CreateExternalIPv4(g.config.Dns.ExternalIpv4.Method, g.config.Dns.ExternalIpv4.Param)
	if err != nil {
		return err
	}
	g.externalIPv6, err = g.CreateExternalIPv6(g.config.Dns.ExternalIpv6.Method, g.config.Dns.ExternalIpv6.Param)
	if err != nil {
		return err
	}

	if g.externalIPv4 != nil {
		_, _ = g.externalIPv4.Refresh()
	}
	if g.externalIPv6 != nil {
		_, _ = g.externalIPv6.Refresh()
	}

	g.dnsServer, err = dns.NewServer(fmt.Sprintf(":%d", port))
	if err != nil {
		panic(err)
	}
	g.dnsServer.SetExternalIPv4(g.externalIPv4)
	g.dnsServer.SetExternalIPv6(g.externalIPv6)

	return nil
}

func (g *Gateway) StartAcmeClient(ctx context.Context) (err error) {
	g.acmeClient, err = acme.NewClient(path.Join(g.dataDir, "acme"), g.dnsServer)
	if err != nil {
		return err
	}
	return nil
}

func (g *Gateway) StartHttpServer(ctx context.Context, port int) (err error) {
	g.httpServer, err = network.NewHttpToHttps("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		g.httpServer.Close()
		g.httpServer = nil
	}()
	return nil
}

func (g *Gateway) StartHttpsServer(ctx context.Context, port int) (err error) {
	g.httpsServer, err = network.NewTLSProxy("tcp", fmt.Sprintf(":%d", port))

	if g.debug {
		g.httpsServer.EnableProxyProtocol(true)
	}

	g.httpsServer.SetMetricCallback(g.metricCallback)
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		g.httpServer.Close()
		g.httpServer = nil
	}()
	return nil
}

func (g *Gateway) startDomain(domain *ConfigDomain) {
	if domain.Redirect != nil && domain.Redirect.Target != "" {
		g.startRedirectDomain(domain)
		return
	}

	g.dnsServer.AddDomains(domain.Name)
	domain.serverCertificate = pki.NewServerCertificate(g.acmeClient.DataDir(), domain.Name, g.acmeClient, "*."+domain.Name)
	domain.serverCertificate.SetTLSServer(g.httpsServer)
}

func (g *Gateway) startRedirectDomain(domain *ConfigDomain) {
	g.httpsServer.InternalOnly("*." + domain.Name)
	g.startRoute(&ConfigRoute{
		Hostname: "*",
		Target:   domain.Redirect.GetHTTPSTarget(),
		domain:   domain,
	})
	g.dnsServer.AddProxyDomain(domain.Name, domain.Redirect.GetDNSTarget())
}

func (g *Gateway) stopDomain(domain *ConfigDomain) {
	if domain.Redirect != nil && domain.Redirect.Target != "" {
		g.stopRedirectDomain(domain)
		return
	}

	g.dnsServer.DelDomains(domain.Name)
	domain.serverCertificate.Close()
}

func (g *Gateway) stopRedirectDomain(domain *ConfigDomain) {

}

func (g *Gateway) GetSMTPClient() *smtp.Client {
	if !g.config.Mail.Enabled {
		return nil
	}
	return smtp.NewClient(smtp.Config{
		From:     g.config.Mail.FromEmail,
		Host:     g.config.Mail.SmtpHost,
		Port:     g.config.Mail.SmtpPort,
		Username: g.config.Mail.Email,
		Password: g.config.Mail.Password,
		UseTLS:   g.config.Mail.UseTLS,
	})
}

func (g *Gateway) StartUI(ctx context.Context, port int) error {
	r := gin.Default()
	_ = r.SetTrustedProxies(nil)

	httpServer := &http.Server{
		Addr:    fmt.Sprintf(":%d", port),
		Handler: r,
	}

	go func() {
		<-ctx.Done()
		httpServer.Shutdown(context.Background())
	}()

	if g.distGateway != "" {
		ginutil.ServeFromUri(r, g.distGateway)
	} else {
		ginutil.ServeEmbedFS(r, gateway_dist.FS, "dist")
	}

	ep := Endpoints{Gateway: g}
	api := r.Group("/api")

	if !g.debug {
		// Apply Home Assistant authentication middleware to all API endpoints
		api.Use(ep.CheckHomeAssistantAuth)
	}

	ep.setupEndpoints(api)

	// Development endpoint to test headers without authentication (for debugging only)
	r.GET("/api/dev/headers", func(c *gin.Context) {
		headers := make(map[string]string)
		for name, values := range c.Request.Header {
			if len(values) > 0 {
				headers[name] = values[0]
			}
		}
		c.JSON(200, gin.H{
			"headers": headers,
			"note":    "This endpoint bypasses authentication - for development only",
		})
	})

	g.wg.Add(1)

	go func() {
		defer func() {
			g.wg.Done()
		}()
		fmt.Printf("Config server started on port %d\n", port)
		err := httpServer.ListenAndServe()
		if err != nil {
			fmt.Printf("Config server error: %v\n", err)
		}
	}()

	return nil
}
