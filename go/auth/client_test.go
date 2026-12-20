package auth

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
)

func newTestRouter(t *testing.T) (*gin.Engine, sessions.Store) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	store := cookie.NewStore([]byte("0123456789abcdef0123456789abcdef"))
	store.Options(sessions.Options{Path: "/", MaxAge: int(SessionMaxAge.Seconds())})

	ac := &AuthClient{AuthURI: "https://auth.example.com", ClientID: "gateway"}

	r := gin.New()
	r.Use(sessions.Sessions("TEST_SESSION", store))
	// helper to create a session without going through the login flow
	r.GET("/test/login", func(c *gin.Context) {
		s := sessions.Default(c)
		s.Set("access_token", "token")
		s.Set("hostname", "app.example.com")
		if v, err := strconv.ParseInt(c.Query("refreshed"), 10, 64); err == nil {
			s.Set("refreshed", v)
		}
		_ = s.Save()
	})
	ac.RegisterHandler(r)
	r.NoRoute(func(c *gin.Context) { c.String(http.StatusOK, "backend") })
	return r, store
}

func do(r http.Handler, path string, hdr map[string]string, cookies []*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "https://app.example.com"+path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestUnauthenticatedNavigationIsRedirected(t *testing.T) {
	r, _ := newTestRouter(t)
	w := do(r, "/", nil, nil)
	if w.Code != http.StatusFound {
		t.Fatalf("expected 302, got %d", w.Code)
	}
}

func TestUnauthenticatedWebSocketIsDenied(t *testing.T) {
	r, _ := newTestRouter(t)

	for name, hdr := range map[string]map[string]string{
		"upgrade":    {"Upgrade": "websocket", "Connection": "Upgrade"},
		"sec-fetch":  {"Sec-Fetch-Mode": "websocket"},
		"upgrade-uc": {"Upgrade": "WebSocket"},
	} {
		w := do(r, "/api/websocket", hdr, nil)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: expected 401, got %d", name, w.Code)
		}
		if w.Header().Get("Location") != "" {
			t.Errorf("%s: unexpected redirect to %q", name, w.Header().Get("Location"))
		}
	}
}

func TestSessionIsRefreshed(t *testing.T) {
	r, _ := newTestRouter(t)

	login := do(r, "/test/login", nil, nil)
	cookies := login.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("no session cookie issued")
	}

	// no 'refreshed' timestamp yet -> cookie must be re-issued
	w := do(r, "/", nil, cookies)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	renewed := w.Result().Cookies()
	if len(renewed) == 0 {
		t.Fatal("session was not refreshed")
	}
	if got, want := renewed[0].MaxAge, int(SessionMaxAge.Seconds()); got != want {
		t.Errorf("unexpected MaxAge %d, want %d", got, want)
	}

	// immediately afterwards it must not be re-issued again
	w = do(r, "/", nil, renewed)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if len(w.Result().Cookies()) != 0 {
		t.Error("session refreshed too often")
	}
}

func TestOldSessionIsRefreshedForWebSocket(t *testing.T) {
	r, _ := newTestRouter(t)

	old := time.Now().Add(-2 * sessionRefreshInterval).Unix()
	login := do(r, "/test/login?refreshed="+strconv.FormatInt(old, 10), nil, nil)
	cookies := login.Result().Cookies()

	w := do(r, "/api/websocket", map[string]string{"Upgrade": "websocket"}, cookies)
	if w.Code != http.StatusOK {
		t.Fatalf("authenticated websocket must pass, got %d", w.Code)
	}
	if len(w.Result().Cookies()) == 0 {
		t.Error("old session was not refreshed")
	}
}
