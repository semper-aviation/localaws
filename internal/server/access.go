package server

import (
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// checkAccess refuses what a web page the user happens to visit could send
// here. Nothing is authenticated, so without it a page could rebind its own
// DNS name to 127.0.0.1 and read everything, or post a form that resets
// state, invokes functions or sends signed webhooks. It returns the status
// and reason to refuse with, or 0.
func (s *Server) checkAccess(r *http.Request) (int, string) {
	// A rebound DNS name reaches 127.0.0.1 carrying its own name as Host.
	if r.Host != "" && !s.localHost(hostOnly(r.Host)) {
		return http.StatusForbidden, fmt.Sprintf("Host %q is not a local name; localaws answers only loopback addresses, localhost and host.docker.internal", r.Host)
	}
	// Browsers send Origin on every cross-origin request but a plain GET;
	// local web apps on other ports (a presigned upload, say) stay allowed.
	if origin := r.Header.Get("Origin"); origin != "" {
		if !s.localURL(origin) {
			return http.StatusForbidden, fmt.Sprintf("requests from %s are refused", origin)
		}
	} else if r.Header.Get("Sec-Fetch-Site") == "cross-site" && !s.localURL(r.Referer()) {
		// A cross-site GET (an <img> or a link) carries no Origin; a local
		// page's still names it in Referer by default.
		return http.StatusForbidden, "cross-site requests are refused"
	}
	// A cross-site form can POST text/plain or a form encoding without a
	// preflight, but never application/json.
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/_localaws/api/") {
		if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
			return http.StatusUnsupportedMediaType, "the localaws API takes Content-Type: application/json"
		}
	}
	return 0, ""
}

// localHost reports whether a host name or IP literal is this machine.
func (s *Server) localHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || host == "host.docker.internal" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	if s.Local != nil {
		if u, err := url.Parse(s.Local.BaseURL()); err == nil && strings.EqualFold(u.Hostname(), host) {
			return true
		}
	}
	return false
}

func (s *Server) localURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && s.localHost(u.Hostname())
}

// hostOnly strips the port from a Host header ("[::1]:4566" → "::1").
func hostOnly(hostport string) string {
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		return host
	}
	return strings.Trim(hostport, "[]")
}
