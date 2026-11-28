// This file enforces local access, security headers and authenticated sessions.
package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/pktyagi1/veloos/internal/auth"
)

// cookieName is the name of the browser cookie that holds the session ID.
const cookieName = "veloos_session"

// sessionContextKey is used to attach the current Session to a request.
// Using a private empty struct type (instead of a plain string) guarantees no
// other package can accidentally use the same key.
type sessionContextKey struct{}

// localOnly is "middleware": a function that wraps a handler to run extra checks
// before (or after) it. This one:
//
//  1. Adds browser security headers to every response.
//  2. Allows remote peers only when the daemon has explicitly enabled remote
//     access and the connection is HTTPS.
//  3. Checks the Host header against the configured names to block DNS rebinding.
//  4. For requests that change data, requires the Origin to match the request.
func (s *Server) localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 1. Security headers:
		//    nosniff        - browser must trust our Content-Type, not guess it
		//    no-referrer    - do not leak our URLs to other sites
		//    DENY           - our pages cannot be embedded in another site's frame
		//    CSP            - only load scripts/styles/data from our own origin
		//    no-store       - do not cache responses (they may contain private data)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("Cache-Control", "no-store")

		// 2. Remote peers need both the explicit policy and HTTPS.
		peer, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil || (!loopback(peer) && (!s.access.AllowRemote || r.TLS == nil)) {
			s.fail(w, r, http.StatusForbidden, "local clients only")
			return
		}

		// 3. Require an allowed Host name, or the default local-only names.
		hostname, err := requestHostname(r.Host)
		if err != nil {
			s.fail(w, r, http.StatusForbidden, "invalid host")
			return
		}
		hostname, err = NormalizeAllowedHost(hostname)
		if err != nil {
			s.fail(w, r, http.StatusForbidden, "invalid host")
			return
		}
		authority := hostname
		if strings.Contains(hostname, ":") {
			authority = "[" + hostname + "]"
		}
		if _, port, splitErr := net.SplitHostPort(r.Host); splitErr == nil {
			portNumber, parseErr := strconv.Atoi(port)
			if parseErr != nil || portNumber < 1 || portNumber > 65535 {
				s.fail(w, r, http.StatusForbidden, "invalid host port")
				return
			}
			authority = net.JoinHostPort(hostname, strconv.Itoa(portNumber))
		}
		if len(s.access.AllowedHosts) > 0 {
			if !containsHost(s.access.AllowedHosts, hostname) {
				s.fail(w, r, http.StatusForbidden, "host is not allowed")
				return
			}
		} else if hostname != "localhost" && !loopback(hostname) {
			s.fail(w, r, http.StatusForbidden, "invalid local host")
			return
		}
		websocketScheme := "ws"
		if r.TLS != nil {
			websocketScheme = "wss"
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self' "+websocketScheme+"://"+authority+"; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")

		// 4. Requests that can change data must come from our own page.
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			origin, err := url.Parse(r.Header.Get("Origin"))
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			if err != nil || origin.Scheme != scheme || !strings.EqualFold(origin.Host, r.Host) || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" || origin.User != nil {
				s.fail(w, r, http.StatusForbidden, "same-origin request required")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// loopback reports whether value is a loopback IP address (127.x.x.x or ::1).
func loopback(value string) bool {
	ip := net.ParseIP(value)
	return ip != nil && ip.IsLoopback()
}

// NormalizeAllowedHost validates and canonicalizes one DNS name or IP literal.
func NormalizeAllowedHost(value string) (string, error) {
	if value == "" || strings.TrimSpace(value) != value || strings.ContainsAny(value, "/?#@") {
		return "", errors.New("allowed host must be a DNS name or IP address without a port")
	}
	host := strings.TrimSuffix(strings.ToLower(value), ".")
	if ip := net.ParseIP(host); ip != nil {
		return ip.String(), nil
	}
	if len(host) > 253 {
		return "", errors.New("allowed DNS name exceeds 253 bytes")
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", errors.New("allowed DNS name has an invalid label")
		}
		for _, char := range label {
			if !(char >= 'a' && char <= 'z') && !(char >= '0' && char <= '9') && char != '-' {
				return "", errors.New("allowed DNS name contains an invalid character")
			}
		}
	}
	return host, nil
}

func requestHostname(hostport string) (string, error) {
	if hostname, _, err := net.SplitHostPort(hostport); err == nil {
		return hostname, nil
	}
	if strings.HasPrefix(hostport, "[") && strings.HasSuffix(hostport, "]") {
		hostname := strings.Trim(hostport, "[]")
		if net.ParseIP(hostname) != nil {
			return hostname, nil
		}
	}
	if strings.Contains(hostport, ":") {
		return "", errors.New("invalid host and port")
	}
	return hostport, nil
}

func containsHost(hosts []string, value string) bool {
	for _, host := range hosts {
		if host == value {
			return true
		}
	}
	return false
}

// protect is middleware that only lets signed-in users through.
//
// For requests that change something (anything but GET) it also checks:
//   - the user's role (only "admin" exists today; this is where RBAC will grow)
//   - the CSRF token. A malicious site could make your browser send our cookie,
//     but it cannot read the CSRF token, so it cannot copy it into the header.
//
// On success, the Session is attached to the request so handlers can read it
// with currentSession(r).
func (s *Server) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(cookieName)
		if err != nil {
			s.fail(w, r, http.StatusUnauthorized, "sign in to continue")
			return
		}
		session, ok := s.auth.Lookup(cookie.Value)
		if !ok {
			s.fail(w, r, http.StatusUnauthorized, "session expired; sign in again")
			return
		}
		if r.Method != http.MethodGet {
			if session.Role != "admin" {
				s.fail(w, r, http.StatusForbidden, "administrator role required")
				return
			}
			// Constant-time comparison avoids leaking the token through timing.
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(session.CSRF)) != 1 {
				s.fail(w, r, http.StatusForbidden, "invalid CSRF token")
				return
			}
		}
		// Pass a copy of the request that carries the session in its context.
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sessionContextKey{}, session)))
	})
}

// currentSession returns the Session that protect() attached to the request.
// Only call it from handlers registered through protect().
func currentSession(r *http.Request) auth.Session {
	return r.Context().Value(sessionContextKey{}).(auth.Session)
}
