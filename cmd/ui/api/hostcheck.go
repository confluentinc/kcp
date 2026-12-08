package api

import (
	"net"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
)

// The UI has no authentication and is meant to be reached on loopback. A web
// page can still talk to it through DNS rebinding: the attacker's domain is
// switched to 127.0.0.1, so the browser treats the UI as same-origin and lets
// the page read its responses. The request then carries the attacker's domain
// in the Host header, so refusing any Host that is not on an allowlist closes
// that path. Publishing a container port on 127.0.0.1 does not help, because
// the rebinding request really does arrive on loopback.

// allowedHostnames are the only Host names the UI answers to. They are fixed in
// code on purpose: the UI is meant to be opened on the local machine (a
// container with its port published on 127.0.0.1 included), and users cannot
// add names.
var allowedHostnames = []string{"localhost", "127.0.0.1", "::1"}

// normalizeHostname reduces a Host header value to a bare,
// lower-case hostname: it drops the port, the IPv6 brackets and a trailing dot.
func normalizeHostname(h string) string {
	h = strings.TrimSpace(h)
	if name, _, err := net.SplitHostPort(h); err == nil {
		h = name
	}
	h = strings.Trim(h, "[]")
	h = strings.TrimSuffix(h, ".")
	return strings.ToLower(h)
}

// hostAllowlist rejects any request whose Host header names a host that is not
// in allowedHostnames. The port is ignored; the name is what an attacker cannot
// control.
func hostAllowlist() echo.MiddlewareFunc {
	set := make(map[string]struct{}, len(allowedHostnames))
	for _, a := range allowedHostnames {
		set[normalizeHostname(a)] = struct{}{}
	}

	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if _, ok := set[normalizeHostname(c.Request().Host)]; !ok {
				return c.JSON(http.StatusForbidden, map[string]any{
					"error":   "host not allowed",
					"message": "The kcp UI only answers requests addressed to localhost, 127.0.0.1 or ::1.",
				})
			}
			return next(c)
		}
	}
}
