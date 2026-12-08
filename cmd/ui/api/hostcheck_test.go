package api

import (
	"net/http"
	"net/http/httptest"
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
