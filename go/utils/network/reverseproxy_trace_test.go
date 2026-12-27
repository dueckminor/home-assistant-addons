package network

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The tracer must be wired into the complete reverse proxy chain.
func TestReverseProxyRecordsTrace(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("backend"))
	}))
	defer backend.Close()

	store := NewTraceStore()
	if err := store.Start(TraceConfig{Hostnames: []string{"ha.example.com"}}); err != nil {
		t.Fatal(err)
	}
	h := NewHostImplReverseProxy(backend.URL, ReverseProxyOptions{Tracer: store})

	// a real server is needed: httptest.ResponseRecorder is no CloseNotifier
	front := httptest.NewServer(h)
	defer front.Close()

	for _, path := range []string{"/", "/api/websocket", "/some/deep/path.js"} {
		req, _ := http.NewRequest(http.MethodGet, front.URL+path, nil)
		req.Host = "ha.example.com"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: unexpected status %d", path, resp.StatusCode)
		}
	}
	if n := len(store.Entries(0)); n != 3 {
		t.Fatalf("expected 3 trace entries, got %d", n)
	}
}
