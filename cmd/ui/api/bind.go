package api

import (
	"fmt"
	"net"
	"strings"
)

// effectiveHost resolves the host the UI binds to, defaulting an empty value to
// localhost so the safe default is preserved when no --host is supplied.
func effectiveHost(host string) string {
	if strings.TrimSpace(host) == "" {
		return "localhost"
	}
	return host
}

// isLoopbackHost reports whether host is reachable only from the local machine.
func isLoopbackHost(host string) bool {
	return isAllowedHostname(normalizeHostname(host))
}

// isWildcardHost reports whether host asks the server to listen on every
// interface (0.0.0.0 or ::).
func isWildcardHost(host string) bool {
	switch normalizeHostname(host) {
	case "0.0.0.0", "::":
		return true
	default:
		return false
	}
}

// ValidateBindHost checks the --host value. The UI answers only requests
// addressed to a name isAllowedHostname accepts, so a bind address that cannot be
// opened under one of those names would start a server that refuses every
// request. Accepted values are those names themselves, and the wildcards
// 0.0.0.0 and :: (needed inside a container so a published port reaches the
// server). Anything else is rejected with an error that says what to use.
func ValidateBindHost(host string) error {
	h := effectiveHost(host)
	if isWildcardHost(h) {
		return nil
	}
	if isAllowedHostname(normalizeHostname(h)) {
		return nil
	}
	return fmt.Errorf("--host %q is not supported: the UI only answers requests addressed to localhost or a loopback IP address, so every request to that address would be refused. Use the default (localhost), or --host 0.0.0.0 inside a container with the port published on 127.0.0.1", host)
}

// bindAddress is the host:port the UI server listens on. net.JoinHostPort
// brackets IPv6 hosts correctly (e.g. "[::1]:5556").
func bindAddress(host, port string) string {
	return net.JoinHostPort(effectiveHost(host), port)
}

// browserURL is a clickable URL for the running UI. A wildcard bind
// (0.0.0.0 / ::) isn't itself a browsable address, so point the user at
// localhost even though the server listens on every interface.
func browserURL(host, port string) string {
	h := effectiveHost(host)
	if h == "0.0.0.0" || h == "::" {
		h = "localhost"
	}
	return "http://" + net.JoinHostPort(h, port)
}

// shouldWarnNonLocalBind reports whether binding to host exposes the UI beyond
// the local machine. The UI has no authentication, so a non-loopback bind
// warrants a security warning.
func shouldWarnNonLocalBind(host string) bool {
	return !isLoopbackHost(effectiveHost(host))
}
