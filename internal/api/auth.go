// This file handles login, session inspection and logout.
package api

import (
	"errors"
	"fmt"
	"net"
	"net/http"

	"github.com/pktyagi1/veloos/internal/auth"
)

// login handles POST /api/v1/auth/login with a JSON body {username, password}.
// On success it sets the session cookie and returns the Session (including the
// CSRF token the browser must use from now on).
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	// Rate limit by client IP address to slow down password guessing.
	client, _, _ := net.SplitHostPort(r.RemoteAddr)
	if !s.auth.AllowLogin(client) {
		w.Header().Set("Retry-After", "60")
		s.fail(w, r, http.StatusTooManyRequests, "too many login attempts; wait one minute")
		return
	}

	// An anonymous struct describing the expected JSON body.
	var input struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !s.decode(w, r, &input) {
		return
	}

	id, session, err := s.auth.Login(input.Username, input.Password)
	if errors.Is(err, auth.ErrCredentials) {
		// Failed logins are audited too, which helps detect attacks.
		if auditErr := s.audit.Write("unauthenticated", "auth.login", "", "failure"); auditErr != nil {
			s.fail(w, r, http.StatusInternalServerError, auditErr.Error())
			return
		}
		s.fail(w, r, http.StatusUnauthorized, "invalid username or password")
		return
	}
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	// If we cannot audit the login, undo it: no unrecorded sessions.
	if err := s.audit.Write(session.Username, "auth.login", "", "success"); err != nil {
		s.auth.Logout(id)
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	// Cookie flags:
	//   HttpOnly        - JavaScript cannot read the cookie (protects against XSS theft)
	//   SameSite=Strict - the browser does not send it on requests started by other sites
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: id, Path: "/", HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode, Expires: session.Expires})
	s.respond(w, r, http.StatusOK, session)
}

// session handles GET /api/v1/auth/session. The UI calls it on page load to
// find out whether the user is still signed in.
func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	s.respond(w, r, http.StatusOK, currentSession(r))
}

// sessions handles GET /api/v1/auth/sessions and lists safe session metadata.
func (s *Server) sessions(w http.ResponseWriter, r *http.Request) {
	s.respond(w, r, http.StatusOK, map[string]any{
		"sessions": s.auth.Sessions(currentSession(r).ID),
	})
}

// revokeSession handles DELETE /api/v1/auth/sessions/{id}.
func (s *Server) revokeSession(w http.ResponseWriter, r *http.Request) {
	current := currentSession(r)
	id := r.PathValue("id")
	if id == current.ID {
		s.fail(w, r, http.StatusConflict, "cannot revoke the current session; use sign out")
		return
	}
	if err := s.audit.Write(current.Username, "auth.session.revoke", id, "intent"); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	revoked := s.auth.RevokeSession(id)
	outcome := "success"
	if !revoked {
		outcome = "failure"
	}
	if err := s.audit.Write(current.Username, "auth.session.revoke", id, outcome); err != nil {
		s.fail(w, r, http.StatusInternalServerError, fmt.Sprintf("session revocation outcome %s, but audit recording failed: %v", outcome, err))
		return
	}
	if !revoked {
		s.fail(w, r, http.StatusNotFound, "session not found or already expired")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// logout handles POST /api/v1/auth/logout: it ends the session on the server
// and tells the browser to delete the cookie.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if err := s.audit.Write(currentSession(r).Username, "auth.logout", "", "success"); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	cookie, _ := r.Cookie(cookieName) // protect() already proved the cookie exists
	s.auth.Logout(cookie.Value)
	// MaxAge -1 tells the browser to delete the cookie immediately.
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	w.WriteHeader(http.StatusNoContent) // 204: success, no body
}
