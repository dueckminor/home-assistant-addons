package network

import (
	"crypto/tls"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/dueckminor/home-assistant-addons/go/auth"
	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
)

type ReverseProxyOptions struct {
	UseTargetHostname    bool
	InsecureTLS          bool
	Auth                 bool
	DisableServiceWorker bool
	AuthClient           *auth.AuthClient
	AuthSecret           string
	SessionStore         sessions.Store
	MetricCallback       MetricCallback
	// TraceFile, if set, enables full request/response tracing into that file.
	// Only effective in debug builds (build tag "release" not set).
	TraceFile string
}

func NewHostImplReverseProxy(uri string, options ...ReverseProxyOptions) http.Handler {
	r := gin.Default()
	_ = r.SetTrustedProxies(nil)

	combinedOptions := ReverseProxyOptions{}

	for _, opt := range options {
		if opt.UseTargetHostname {
			combinedOptions.UseTargetHostname = true
		}
		if opt.InsecureTLS {
			combinedOptions.InsecureTLS = true
		}
		if opt.Auth {
			combinedOptions.Auth = true
		}
		if opt.AuthClient != nil {
			combinedOptions.AuthClient = opt.AuthClient
		}
		if opt.AuthSecret != "" {
			combinedOptions.AuthSecret = opt.AuthSecret
		}
		if opt.SessionStore != nil {
			combinedOptions.SessionStore = opt.SessionStore
		}
		if opt.DisableServiceWorker {
			combinedOptions.DisableServiceWorker = true
		}
		if opt.MetricCallback != nil {
			combinedOptions.MetricCallback = opt.MetricCallback
		}
		if opt.TraceFile != "" {
			combinedOptions.TraceFile = opt.TraceFile
		}
	}

	// must be the first middleware, so that everything is traced
	if mw := newTraceMiddleware(combinedOptions.TraceFile); mw != nil {
		r.Use(mw)
	}

	if combinedOptions.DisableServiceWorker {
		r.Use(func(c *gin.Context) {
			if c.GetHeader("Service-Worker") == "script" {
				c.Header("Content-Type", "application/javascript")
				c.String(http.StatusOK, "self.addEventListener('install',()=>self.skipWaiting());self.addEventListener('activate',()=>self.registration.unregister());")
				c.Abort()
				return
			}
			c.Next()
		})
	}

	if combinedOptions.MetricCallback != nil {
		r.Use(MetricMiddleware(combinedOptions.MetricCallback))
	}

	if combinedOptions.AuthClient != nil {
		r.Use(sessions.Sessions("MYPI_ROUTER_SESSION", combinedOptions.SessionStore))
		if combinedOptions.AuthSecret != "" {
			combinedOptions.AuthClient.Secret = combinedOptions.AuthSecret
		}
		combinedOptions.AuthClient.RegisterHandler(r)
	}

	r.Use(SingleHostReverseProxy(uri, combinedOptions))

	return r
}

func SingleHostReverseProxy(target string, options ReverseProxyOptions) gin.HandlerFunc {
	url, _ := url.Parse(target)
	hostname := url.Hostname()
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(url)
			r.SetXForwarded()
			r.Out.Host = r.In.Host
		},
	}

	proxy.ModifyResponse = func(resp *http.Response) error {
		location := resp.Header.Get("Location")
		if strings.HasPrefix(location, target) {
			newLocation := location[len(target):]
			resp.Header.Set("Location", newLocation)
		}
		return nil
	}

	var tlsConfig *tls.Config

	if options.InsecureTLS {
		tlsConfig = &tls.Config{
			InsecureSkipVerify: true,
		}
		proxy.Transport = &http.Transport{TLSClientConfig: tlsConfig}
	}

	return func(c *gin.Context) {
		if c.IsAborted() {
			return
		}
		req := c.Request
		if options.UseTargetHostname {
			req.Host = hostname
		} else if tlsConfig != nil {
			tlsConfig.ServerName = req.Host
		}
		proxy.ServeHTTP(c.Writer, req)
	}
}
