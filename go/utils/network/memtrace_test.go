package network

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func newTraceTestRouter(store *TraceStore) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(store.Middleware())
	r.NoRoute(func(c *gin.Context) {
		c.Header("Set-Cookie", "SESSION=supersecretvalue; Path=/; Max-Age=2592000; HttpOnly")
		c.Header("Location", "https://auth.example.com/cb?code=abc123&id=7")
		c.String(http.StatusOK, "ok")
	})
	return r
}

func traceDo(r http.Handler, host, remote, uri string, hdr map[string]string) {
	req := httptest.NewRequest(http.MethodGet, uri, nil)
	req.Host = host
	req.RemoteAddr = remote
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	r.ServeHTTP(httptest.NewRecorder(), req)
}

func TestTraceFilterAndMasking(t *testing.T) {
	store := NewTraceStore()
	r := newTraceTestRouter(store)

	// nothing recorded while inactive
	traceDo(r, "ha.example.com", "10.0.0.1:1234", "/", nil)
	if n := len(store.Entries(0)); n != 0 {
		t.Fatalf("recorded %d entries while inactive", n)
	}

	if err := store.Start(TraceConfig{Hostnames: []string{"HA.example.com"}, ClientIPs: []string{"10.0.0.1"}}); err != nil {
		t.Fatal(err)
	}

	traceDo(r, "ha.example.com:443", "10.0.0.1:1234", "/api/websocket?token=geheim&x=1", map[string]string{
		"Cookie":        "SESSION=supersecretvalue; other=1",
		"Authorization": "Bearer abcdef",
		"Upgrade":       "websocket",
	})
	traceDo(r, "ha.example.com", "10.0.0.2:1234", "/", nil)    // other client
	traceDo(r, "other.example.com", "10.0.0.1:1234", "/", nil) // other host
	traceDo(r, "ha.example.com", "[::ffff:10.0.0.1]:1234", "/secret/mysecret/page", nil)

	st := store.Status()
	if st.Seen != 4 || len(st.Unmatched) != 2 {
		t.Errorf("unexpected diagnostics: seen=%d unmatched=%+v", st.Seen, st.Unmatched)
	}
	for _, u := range st.Unmatched {
		if u.Hostname == "ha.example.com" && (u.Client != "10.0.0.2" || u.Reason != "client address not in filter") {
			t.Errorf("unexpected unmatched entry: %+v", u)
		}
	}

	entries := store.Entries(0)
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}
	e := entries[0]
	if e.Pending || e.Status != 200 || e.Client != "10.0.0.1" {
		t.Errorf("unexpected entry: %+v", e)
	}
	if e.URI != "/api/websocket?token=<6 bytes>&x=1" {
		t.Errorf("query not masked: %q", e.URI)
	}
	if entries[1].URI != "/secret/<8 bytes>/page" {
		t.Errorf("path secret not masked: %q", entries[1].URI)
	}

	dump := ""
	for _, h := range append(e.RequestHeaders, e.ResponseHeaders...) {
		dump += h.Name + ": " + h.Value + "\n"
	}
	for _, secret := range []string{"supersecretvalue", "abcdef", "abc123"} {
		if strings.Contains(dump, secret) {
			t.Errorf("secret %q leaked:\n%s", secret, dump)
		}
	}
	for _, want := range []string{"SESSION=<16 bytes>; other=<1 bytes>", "Bearer <6 bytes>", "Max-Age=2592000", "code=<6 bytes>&id=7"} {
		if !strings.Contains(dump, want) {
			t.Errorf("missing %q in:\n%s", want, dump)
		}
	}

	if got := len(store.Entries(entries[0].ID)); got != 1 {
		t.Errorf("since filter: expected 1, got %d", got)
	}

	store.Stop()
	traceDo(r, "ha.example.com", "10.0.0.1:1234", "/", nil)
	if st := store.Status(); st.Active || st.Entries != 2 {
		t.Errorf("unexpected status after stop: %+v", st)
	}
}

func TestTraceAllClientsAndValidation(t *testing.T) {
	store := NewTraceStore()
	if err := store.Start(TraceConfig{}); err == nil {
		t.Error("expected error without hostnames")
	}
	if err := store.Start(TraceConfig{Hostnames: []string{"a"}, ClientIPs: []string{"nonsense"}}); err == nil {
		t.Error("expected error for invalid client")
	}
	if err := store.Start(TraceConfig{Hostnames: []string{"a.example.com"}, Minutes: 1000}); err != nil {
		t.Fatal(err)
	}
	if d := store.Status().ExpiresAt.Sub(store.Status().StartedAt); d != TraceMaxDuration {
		t.Errorf("duration not capped: %s", d)
	}
	r := newTraceTestRouter(store)
	traceDo(r, "a.example.com", "192.168.1.5:1", "/", nil)
	traceDo(r, "a.example.com", "[2001:db8::1]:1", "/", nil)
	if n := len(store.Entries(0)); n != 2 {
		t.Errorf("expected 2 entries for all clients, got %d", n)
	}
}

func TestTraceCIDRAndRingBuffer(t *testing.T) {
	store := NewTraceStore()
	if err := store.Start(TraceConfig{Hostnames: []string{"a.example.com"}, ClientIPs: []string{"192.168.1.0/24"}}); err != nil {
		t.Fatal(err)
	}
	r := newTraceTestRouter(store)
	traceDo(r, "a.example.com", "192.168.1.5:1", "/", nil)
	traceDo(r, "a.example.com", "192.168.2.5:1", "/", nil)
	if n := len(store.Entries(0)); n != 1 {
		t.Errorf("expected 1 entry for the CIDR, got %d", n)
	}

	for i := 0; i < traceMaxEntries+50; i++ {
		traceDo(r, "a.example.com", "192.168.1.5:1", "/", nil)
	}
	if n := len(store.Entries(0)); n != traceMaxEntries {
		t.Errorf("ring buffer not bounded: %d", n)
	}
}

func TestTraceHijackedConnectionIsMarkedAsUpgraded(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewTraceStore()
	if err := store.Start(TraceConfig{Hostnames: []string{"127.0.0.1"}}); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.Use(store.Middleware())
	r.NoRoute(func(c *gin.Context) {
		conn, rw, err := http.NewResponseController(c.Writer).Hijack()
		if err != nil {
			t.Errorf("hijack failed: %v", err)
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		rw.Flush()
	})
	srv := httptest.NewServer(r)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/websocket", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	entries := store.Entries(0)
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	// the entry is finished asynchronously after the handler returns
	if !entries[0].Upgraded || entries[0].Status != http.StatusSwitchingProtocols {
		t.Errorf("unexpected entry: %+v", entries[0])
	}
}
