// Package server is the HTTP interface: sign-in pages, the session cookie, and the JSON API under /api/v1.
package server

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/auth"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/mail"
)

const (
	sessionCookie = "tower_session"
	maxBody       = 1 << 20
)

// Options are the server's dependencies and settings.
type Options struct {
	DB         *db.DB
	Auth       *auth.Service
	OIDC       *auth.OIDC // nil when single sign-on is off
	Mail       mail.Sender
	Logger     *slog.Logger
	BaseURL    string // for example http://localhost:8080
	DefaultOrg string // slug used when a sign-in names none
	Now        func() time.Time
}

// Server holds the routes.
type Server struct {
	opts   Options
	origin string
	secure bool
	mux    *http.ServeMux
	limit  *ipLimiter
	wg     sync.WaitGroup // background work such as sending sign-in emails
}

// New builds the server.
func New(o Options) (*Server, error) {
	u, err := url.Parse(o.BaseURL)
	if err != nil {
		return nil, err
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Server{opts: o, origin: u.Scheme + "://" + u.Host, secure: u.Scheme == "https", mux: http.NewServeMux(),
		limit: newIPLimiter(30, time.Minute, o.Now)}
	s.routes()
	return s, nil
}

// Handler returns the server with its middleware.
func (s *Server) Handler() http.Handler {
	return s.logRequests(s.recoverPanics(s.securityHeaders(s.mux)))
}

// Wait blocks until background work (emails being sent) has finished. Tests and shutdown use it.
func (s *Server) Wait() { s.wg.Wait() }

func (s *Server) routes() {
	m := s.mux
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	m.HandleFunc("GET /readyz", s.ready)
	m.HandleFunc("GET /{$}", s.home)

	// Sign in. These are reachable without a session.
	m.HandleFunc("GET /signin", s.signinPage)
	m.HandleFunc("POST /auth/email", s.limited(s.requestLink))
	m.HandleFunc("GET /auth/email/confirm", s.limited(s.confirmPage))
	m.HandleFunc("POST /auth/email/verify", s.limited(s.verifyLink))
	m.HandleFunc("GET /auth/oidc/start", s.limited(s.oidcStart))
	m.HandleFunc("GET /auth/oidc/callback", s.limited(s.oidcCallback))
	m.HandleFunc("POST /auth/signout", s.api(s.signout))

	// The API.
	m.HandleFunc("GET /api/v1/me", s.api(s.me))
	m.HandleFunc("GET /api/v1/units", s.api(s.listUnits))
	m.HandleFunc("POST /api/v1/units", s.api(s.createUnit))
	m.HandleFunc("PATCH /api/v1/units/{id}", s.api(s.updateUnit))
	m.HandleFunc("GET /api/v1/members", s.api(s.listMembers))
	m.HandleFunc("POST /api/v1/members", s.api(s.createMember))
	m.HandleFunc("GET /api/v1/members/{id}", s.api(s.getMember))
	m.HandleFunc("PATCH /api/v1/members/{id}", s.api(s.updateMember))
	m.HandleFunc("POST /api/v1/members/{id}/roles", s.api(s.grantRole))
	m.HandleFunc("DELETE /api/v1/members/{id}/roles/{grant}", s.api(s.revokeRole))
	m.HandleFunc("POST /api/v1/members/{id}/seats", s.api(s.openSeat))
	m.HandleFunc("POST /api/v1/seats/{id}/close", s.api(s.closeSeat))
	m.HandleFunc("GET /api/v1/tools", s.api(s.listTools))
	m.HandleFunc("POST /api/v1/tools/{id}/enable", s.api(s.enableTool))
	m.HandleFunc("PUT /api/v1/tools/{id}/usage-source", s.api(s.setUsageSource))
	m.HandleFunc("GET /api/v1/sources", s.api(s.listSources))
	m.HandleFunc("POST /api/v1/sources", s.api(s.createSource))
	m.HandleFunc("POST /api/v1/sources/{id}/revoke", s.api(s.revokeSource))
	m.HandleFunc("GET /api/v1/prices", s.api(s.listPrices))
	m.HandleFunc("GET /api/v1/identities/unmatched", s.api(s.listUnmatched))
	m.HandleFunc("POST /api/v1/identities/map", s.api(s.mapIdentity()))
	m.HandleFunc("POST /api/v1/identities/unmap", s.api(s.unmapIdentity()))
	m.HandleFunc("POST /api/v1/identities/status", s.api(s.identityStatus()))
	m.HandleFunc("GET /api/v1/audit", s.api(s.listAudit))
	m.HandleFunc("GET /api/v1/audit/verify", s.api(s.verifyAudit))
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.opts.DB.Pool().Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "database unreachable"})
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ready"})
}

// clientIP is the address the connection came from. Behind a proxy it is the proxy's address; the rate limit then
// applies to the proxy as a whole, which is why the limit is generous. Forwarded headers are not trusted.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
