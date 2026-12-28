package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dueckminor/home-assistant-addons/go/services/dns"
	"github.com/gin-gonic/gin"
)

type fakeDNSServer struct {
	ipv4, ipv6 dns.ExternalIP
}

func (f *fakeDNSServer) SetExternalIPv4(e dns.ExternalIP) error { f.ipv4 = e; return nil }
func (f *fakeDNSServer) SetExternalIPv6(e dns.ExternalIP) error { f.ipv6 = e; return nil }
func (f *fakeDNSServer) AddDomains(...string) error             { return nil }
func (f *fakeDNSServer) AddProxyDomain(_, _ string) error       { return nil }
func (f *fakeDNSServer) DelDomains(...string) error             { return nil }
func (f *fakeDNSServer) SetChallenge(_, _ string) error         { return nil }

func newDNSTestRouter(t *testing.T) (*gin.Engine, *Gateway, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	file := filepath.Join(t.TempDir(), "config.yml")
	config, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{config: config, dnsServer: &fakeDNSServer{}}
	ep := &Endpoints{Gateway: g}
	r := gin.New()
	r.GET("/dns/external/ipv4", ep.GET_ExternalIpv4)
	r.POST("/dns/external/ipv4", ep.POST_ExternalIpv4)
	r.GET("/dns/external/ipv6", ep.GET_ExternalIpv6)
	r.POST("/dns/external/ipv6", ep.POST_ExternalIpv6)
	return r, g, file
}

func doJSON(r *gin.Engine, method, path, body string) (int, map[string]any) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var result map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &result)
	return w.Code, result
}

func TestDisableExternalIP(t *testing.T) {
	for _, family := range []string{"ipv4", "ipv6"} {
		t.Run(family, func(t *testing.T) {
			r, g, file := newDNSTestRouter(t)
			path := "/dns/external/" + family

			// not configured yet
			if code, _ := doJSON(r, "GET", path, ""); code != http.StatusNotFound {
				t.Fatalf("unconfigured GET: want 404, got %d", code)
			}

			// a test must not change anything
			code, body := doJSON(r, "POST", path, `{"method":"none","test":true}`)
			if code != 200 || body["address"] != "" {
				t.Fatalf("test POST: %d %v", code, body)
			}
			if _, err := os.Stat(file); err == nil {
				t.Fatal("a test run must not save the config")
			}

			// disable
			code, body = doJSON(r, "POST", path, `{"method":"none"}`)
			if code != 200 || body["method"] != "none" || body["address"] != "" {
				t.Fatalf("disable: %d %v", code, body)
			}
			ext, cfg := g.ExternalIPv4(), g.config.Dns.ExternalIpv4
			if family == "ipv6" {
				ext, cfg = g.ExternalIPv6(), g.config.Dns.ExternalIpv6
			}
			if ext != nil || cfg.Method != "none" {
				t.Fatalf("not disabled: ext=%v config=%+v", ext, cfg)
			}
			dnsServer := g.dnsServer.(*fakeDNSServer)
			if dnsServer.ipv4 != nil || dnsServer.ipv6 != nil {
				t.Fatal("the DNS server still has an external IP")
			}

			// persisted and reported as disabled (not as an error)
			saved, err := os.ReadFile(file)
			if err != nil || !strings.Contains(string(saved), "method: none") {
				t.Fatalf("config not saved: %v %q", err, saved)
			}
			code, body = doJSON(r, "GET", path, "")
			if code != 200 || body["method"] != "none" || body["address"] != "" {
				t.Fatalf("GET after disable: %d %v", code, body)
			}

			// the persisted config disables the family after a restart
			reloaded, err := loadConfig(file)
			if err != nil {
				t.Fatal(err)
			}
			g2 := &Gateway{config: reloaded}
			var ext2 any
			if family == "ipv4" {
				e, err := g2.CreateExternalIPv4(reloaded.Dns.ExternalIpv4.Method, "")
				ext2 = e
				if err != nil {
					t.Fatal(err)
				}
			} else {
				e, err := g2.CreateExternalIPv6(reloaded.Dns.ExternalIpv6.Method, "")
				ext2 = e
				if err != nil {
					t.Fatal(err)
				}
			}
			if ext2 != nil {
				t.Fatalf("restart: expected disabled, got %v", ext2)
			}

			// unknown methods are rejected (and must not panic)
			if code, _ := doJSON(r, "POST", path, `{"method":"bogus"}`); code != http.StatusBadRequest {
				t.Fatalf("unknown method: want 400, got %d", code)
			}
		})
	}
}
