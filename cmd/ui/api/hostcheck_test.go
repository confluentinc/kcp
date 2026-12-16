package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

func TestNormalizeHostname(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"localhost", "localhost"},
		{"localhost:5556", "localhost"},
		{"LOCALHOST:5556", "localhost"},
		{"localhost.", "localhost"},
		{"127.0.0.1:5556", "127.0.0.1"},
		{"[::1]:5556", "::1"},
		{"[::1]", "::1"},
		{"::1", "::1"},
		{"  localhost  ", "localhost"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := normalizeHostname(tc.in); got != tc.want {
			t.Errorf("normalizeHostname(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestHostAllowlist(t *testing.T) {
	e := echo.New()
	e.Use(hostAllowlist())
	e.GET("/state", func(c echo.Context) error { return c.String(http.StatusOK, "ok") })

	cases := []struct {
		host string
		want int
	}{
		{"localhost:5556", http.StatusOK},
		{"localhost", http.StatusOK},
		{"127.0.0.1:5556", http.StatusOK},
		{"[::1]:5556", http.StatusOK},
		{"LOCALHOST:5556", http.StatusOK},
		{"127.0.0.2:5556", http.StatusOK},
		{"[0:0:0:0:0:0:0:1]:5556", http.StatusOK},
		{"[::ffff:127.0.0.1]:5556", http.StatusOK},
		{"kcp-box.example.com:5556", http.StatusForbidden},
		{"0.0.0.0:5556", http.StatusForbidden},
		{"attacker.example.com", http.StatusForbidden},
		{"attacker.example.com:5556", http.StatusForbidden},
		{"localhost.attacker.example.com:5556", http.StatusForbidden},
		{"127.0.0.1.attacker.example.com", http.StatusForbidden},
		{"192.168.1.20:5556", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.host, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/state", nil)
			req.Host = tc.host
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("Host %q: got status %d, want %d", tc.host, rec.Code, tc.want)
			}
		})
	}
}

func TestHostAllowlistResponseFormat(t *testing.T) {
	e := echo.New()
	e.Use(hostAllowlist())
	e.GET("/state", func(c echo.Context) error { return c.String(http.StatusOK, "ok") })

	do := func(accept, host string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/state", nil)
		req.Host = host
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}

	t.Run("browser navigation gets a readable page", func(t *testing.T) {
		rec := do("text/html,application/xhtml+xml,*/*;q=0.8", "192.168.1.20:5599")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("got status %d, want 403", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("Content-Type = %q, want text/html", ct)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "http://localhost:5599") {
			t.Errorf("page should suggest http://localhost:5599, got:\n%s", body)
		}
		if strings.Contains(body, "{{URL}}") {
			t.Errorf("page still has an unreplaced placeholder")
		}
		if got := strings.Count(body, "http://localhost:5599"); got != 2 {
			t.Errorf("page has the suggested URL %d times, want 2 (link and label)", got)
		}
		if strings.Contains(body, "192.168.1.20") {
			t.Errorf("page must not echo the refused host")
		}
	})

	t.Run("page without a port in the Host escapes the placeholder", func(t *testing.T) {
		rec := do("text/html", "192.168.1.20")
		body := rec.Body.String()
		if strings.Contains(body, "localhost:<port>") {
			t.Errorf("page contains an unescaped <port> placeholder")
		}
		if !strings.Contains(body, "http://localhost:&lt;port&gt;") {
			t.Errorf("page should show the escaped placeholder, got:\n%s", body)
		}
	})

	t.Run("api clients get JSON", func(t *testing.T) {
		for _, accept := range []string{"", "application/json", "*/*"} {
			rec := do(accept, "attacker.example.com")
			if rec.Code != http.StatusForbidden {
				t.Fatalf("Accept %q: got status %d, want 403", accept, rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("Accept %q: Content-Type = %q, want application/json", accept, ct)
			}
		}
	})
}

func TestSuggestedURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"192.168.1.20:5599", "http://localhost:5599"},
		{"[2001:db8::1]:8080", "http://localhost:8080"},
		{"example.com", "http://localhost:<port>"},
		{"example.com:\"><script>", "http://localhost:<port>"},
		{"example.com:99999", "http://localhost:<port>"},
		{"", "http://localhost:<port>"},
	}
	for _, tc := range cases {
		if got := suggestedURL(tc.in); got != tc.want {
			t.Errorf("suggestedURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestServerRefusesBadHostOnEveryRoute builds the server the way Run does and
// checks that the host allowlist is in front of every route, the frontend
// included, and that the timeouts are set.
func TestServerRefusesBadHostOnEveryRoute(t *testing.T) {
	ui, err := NewUI(&mockReportService{}, nil, nil, nil, UICmdOpts{})
	if err != nil {
		t.Fatalf("NewUI: %v", err)
	}
	e := ui.newServer()

	if e.Server.ReadHeaderTimeout != serverReadHeaderTimeout ||
		e.Server.ReadTimeout != serverReadTimeout ||
		e.Server.IdleTimeout != serverIdleTimeout {
		t.Errorf("server timeouts not set: header=%v read=%v idle=%v",
			e.Server.ReadHeaderTimeout, e.Server.ReadTimeout, e.Server.IdleTimeout)
	}

	routes := []struct{ method, path string }{
		{http.MethodGet, "/"},
		{http.MethodGet, "/health"},
		{http.MethodGet, "/state"},
		{http.MethodPost, "/upload-state"},
		{http.MethodPost, "/assets/migration"},
		{http.MethodGet, "/no-such-path"},
	}
	for _, r := range routes {
		t.Run(r.method+" "+r.path, func(t *testing.T) {
			req := httptest.NewRequest(r.method, r.path, nil)
			req.Host = "attacker.example.com"
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("bad Host: got status %d, want 403", rec.Code)
			}
		})
	}

	// A good Host must still get through, so the check above is not passing
	// only because every request is refused.
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Host = "localhost:5556"
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("good Host on /health: got status %d, want 200", rec.Code)
	}
}
