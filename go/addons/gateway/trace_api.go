package gateway

import (
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/dueckminor/home-assistant-addons/go/utils/network"
	"github.com/gin-gonic/gin"
)

// GET_TraceStatus returns the state of the in-memory request trace.
func (ep *Endpoints) GET_TraceStatus(c *gin.Context) {
	c.JSON(200, ep.Gateway.traceStore.Status())
}

// GET_TraceClient returns the address of the browser which uses the UI. The
// UI is reached via the Home Assistant ingress, so the address is taken from
// X-Forwarded-For. It's only a suggestion: the gateway may see the same
// browser with another address (e.g. IPv4 vs. IPv6).
func (ep *Endpoints) GET_TraceClient(c *gin.Context) {
	ip := ""
	if xff := c.GetHeader("X-Forwarded-For"); xff != "" {
		ip = strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	if ip == "" {
		ip, _, _ = net.SplitHostPort(c.Request.RemoteAddr)
	}
	c.JSON(200, gin.H{"ip": ip})
}

// GET_TraceHostnames returns the hostnames of all routes which can be traced.
func (ep *Endpoints) GET_TraceHostnames(c *gin.Context) {
	hostnames := []string{}
	for _, domain := range ep.Gateway.config.Domains {
		if domain.Redirect != nil && domain.Redirect.Target != "" {
			continue
		}
		for _, route := range domain.Routes {
			if route.Target == "@auth" || strings.HasPrefix(route.Target, "http://") || strings.HasPrefix(route.Target, "https://") {
				hostnames = append(hostnames, route.GetHostname())
			}
		}
	}
	sort.Strings(hostnames)
	c.JSON(200, hostnames)
}

func (ep *Endpoints) POST_TraceStart(c *gin.Context) {
	var cfg network.TraceConfig
	if err := c.ShouldBindJSON(&cfg); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if err := ep.Gateway.traceStore.Start(cfg); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, ep.Gateway.traceStore.Status())
}

func (ep *Endpoints) POST_TraceStop(c *gin.Context) {
	ep.Gateway.traceStore.Stop()
	c.JSON(200, ep.Gateway.traceStore.Status())
}

// GET_TraceEntries returns the recorded entries; with ?since=<id> only newer ones.
func (ep *Endpoints) GET_TraceEntries(c *gin.Context) {
	since, _ := strconv.ParseInt(c.Query("since"), 10, 64)
	c.JSON(200, ep.Gateway.traceStore.Entries(since))
}

func (ep *Endpoints) DELETE_TraceEntries(c *gin.Context) {
	ep.Gateway.traceStore.Clear()
	c.JSON(200, ep.Gateway.traceStore.Status())
}
