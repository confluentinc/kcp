package api

import (
	"html"
	"net"
	"net/http"
	"strconv"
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

// The UI answers to the name "localhost" and to any loopback IP address
// (127.0.0.0/8, ::1 and their other spellings such as [0:0:0:0:0:0:0:1] and
// [::ffff:127.0.0.1]). An IP literal cannot be pointed at another machine by DNS
// rebinding, because the browser sends the address it was given and no DNS
// lookup is involved. The rule is fixed in code on purpose: the UI is meant to
// be opened on the local machine (a container with its port published on
// 127.0.0.1 included), and users cannot add names.

// isAllowedHostname reports whether a normalized hostname (see
// normalizeHostname) is one the UI answers to.
func isAllowedHostname(name string) bool {
	if name == "localhost" {
		return true
	}
	ip := net.ParseIP(name)
	return ip != nil && ip.IsLoopback()
}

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

// hostAllowlist rejects any request whose Host header names a host that
// isAllowedHostname does not accept. The port is ignored; the name is what an
// attacker cannot control.
func hostAllowlist() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if !isAllowedHostname(normalizeHostname(c.Request().Host)) {
				return respondHostNotAllowed(c)
			}
			return next(c)
		}
	}
}

const hostNotAllowedMessage = "The kcp UI only answers requests addressed to localhost or a loopback IP address such as 127.0.0.1 or ::1."

// respondHostNotAllowed answers a refused request with a 403. A browser
// navigation (Accept includes text/html) gets a readable page that says which
// address to open instead. Everything else, such as fetch calls and curl, gets
// the JSON error. Nothing from the request is echoed back except a port number
// that has been parsed as an integer, so the page cannot carry injected markup.
func respondHostNotAllowed(c echo.Context) error {
	c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
	if !strings.Contains(c.Request().Header.Get(echo.HeaderAccept), "text/html") {
		return c.JSON(http.StatusForbidden, map[string]any{
			"error":   "host not allowed",
			"message": hostNotAllowedMessage,
		})
	}
	return c.HTML(http.StatusForbidden, strings.ReplaceAll(hostNotAllowedPage, "{{URL}}", html.EscapeString(suggestedURL(c.Request().Host))))
}

// suggestedURL builds the address to suggest from the port of the refused
// request. The port is kept only if it is a valid number.
func suggestedURL(requestHost string) string {
	if _, port, err := net.SplitHostPort(strings.TrimSpace(requestHost)); err == nil {
		if n, err := strconv.Atoi(port); err == nil && n > 0 && n < 65536 {
			return "http://localhost:" + strconv.Itoa(n)
		}
	}
	return "http://localhost:<port>"
}

const hostNotAllowedPage = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Address not allowed | kcp UI</title>
<style>
  :root { color-scheme: light dark; }
  body { margin: 0; min-height: 100vh; display: flex; align-items: center; justify-content: center;
         font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
         background: #f4f5f7; color: #1f2933; }
  main { max-width: 34rem; margin: 1.5rem; padding: 2rem 2.25rem; background: #fff; border-radius: 12px;
         box-shadow: 0 2px 12px rgba(0, 0, 0, 0.08); border-top: 5px solid #c0392b; }
  .code { font-size: 0.85rem; font-weight: 600; letter-spacing: 0.06em; color: #c0392b; }
  h1 { margin: 0.25rem 0 1rem; font-size: 1.5rem; }
  p { line-height: 1.55; margin: 0 0 1rem; }
  code { background: #eef0f3; padding: 0.15rem 0.4rem; border-radius: 4px; font-size: 0.95em; }
  a.button { display: inline-block; margin-top: 0.25rem; padding: 0.6rem 1.1rem; border-radius: 8px;
             background: #1f6feb; color: #fff; text-decoration: none; font-weight: 600; }
  .small { font-size: 0.9rem; color: #52606d; margin-top: 1.5rem; margin-bottom: 0; }
  @media (prefers-color-scheme: dark) {
    body { background: #14181d; color: #e4e7eb; }
    main { background: #1e242b; box-shadow: none; }
    code { background: #2c343d; }
    .small { color: #9aa5b1; }
  }
</style>
</head>
<body>
<main>
  <div class="code">403 FORBIDDEN</div>
  <h1>This address is not allowed</h1>
  <p>The kcp UI only answers requests addressed to <code>localhost</code> or a loopback IP address such as <code>127.0.0.1</code> or <code>::1</code>. The address you used is none of these.</p>
  <p>Open the UI here instead:</p>
  <p><a class="button" href="{{URL}}">{{URL}}</a></p>
  <p class="small">This check blocks DNS rebinding, where a web page tries to read the UI, which has no authentication, by pointing its own domain at your machine. Using the UI from another machine is not supported.</p>
</main>
</body>
</html>
`
