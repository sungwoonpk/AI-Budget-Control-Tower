package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/auth"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
)

// principal is the signed-in member behind a request.
type principal struct {
	Session  auth.Session
	Identity auth.Identity
}

// op is the context an audited change needs.
func (p *principal) op() org.Op {
	return org.Op{OrgID: p.Identity.OrgID, Actor: audit.Member(p.Identity.MemberID)}
}

func isUnsafe(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// api wraps a handler that needs a signed-in member. It finds the session, checks CSRF on anything that changes
// state, and turns a returned error into a JSON error response.
func (s *Server) api(h func(w http.ResponseWriter, r *http.Request, p *principal) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := s.authenticate(r)
		if err != nil {
			if errors.Is(err, auth.ErrBadToken) {
				s.clearSession(w)
			}
			s.fail(w, r, err)
			return
		}
		if isUnsafe(r.Method) {
			if err := s.checkOrigin(r); err != nil {
				s.fail(w, r, err)
				return
			}
			token := r.Header.Get("X-CSRF-Token")
			if token == "" && strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
				token = r.PostFormValue("csrf_token")
			}
			if !p.Session.CSRFMatches(token) {
				s.fail(w, r, &apiError{Status: http.StatusForbidden, Code: "csrf", Message: "The request did not carry the page's security token. Reload the page."})
				return
			}
		}
		if err := h(w, r, p); err != nil {
			s.fail(w, r, err)
		}
	}
}

func (s *Server) authenticate(r *http.Request) (*principal, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil, errSignIn
	}
	sess, id, err := s.opts.Auth.Lookup(r.Context(), c.Value)
	if err != nil {
		return nil, err
	}
	return &principal{Session: sess, Identity: id}, nil
}

// checkOrigin refuses a state-changing request that a browser says came from another site.
func (s *Server) checkOrigin(r *http.Request) error {
	if o := r.Header.Get("Origin"); o != "" && o != s.origin {
		return &apiError{Status: http.StatusForbidden, Code: "bad_origin", Message: "This request came from another site."}
	}
	return nil
}

// fail writes an error response, logging unexpected errors with their detail.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	ae, known := toAPIError(err)
	if !known {
		s.opts.Logger.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	}
	writeError(w, ae)
}

// cookie sets a cookie that script cannot read. Secure follows the base URL: it is on for https and off for the plain
// http of a developer machine, where a Secure cookie would never be sent back.
func (s *Server) cookie(w http.ResponseWriter, name, value, path string, sameSite http.SameSite, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: path, HttpOnly: true, Secure: s.secure, // #nosec G124 -- Secure is set from the base URL scheme
		SameSite: sameSite, MaxAge: maxAge})
}

func (s *Server) setSession(w http.ResponseWriter, cookie string) {
	s.cookie(w, sessionCookie, cookie, "/", http.SameSiteLaxMode, int(s.opts.Auth.SessionTTL.Seconds()))
}

func (s *Server) clearSession(w http.ResponseWriter) {
	s.cookie(w, sessionCookie, "", "/", http.SameSiteLaxMode, -1)
}

// require fails unless the member holds the permission somewhere.
func (p *principal) require(perm auth.Permission) error {
	if !p.Identity.Has(perm) {
		return errForbidden
	}
	return nil
}
