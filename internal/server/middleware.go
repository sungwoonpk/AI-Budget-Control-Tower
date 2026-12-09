package server

import (
	"net/http"
	"runtime/debug"
	"sync"
	"time"
)

// statusWriter records the status for the request log.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// logRequests logs method, path and status. It never logs the query string: sign-in links carry their token there.
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r)
		s.opts.Logger.Info("request", "method", r.Method, "path", r.URL.Path, "status", sw.status,
			"ms", time.Since(start).Milliseconds())
	})
}

func (s *Server) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				s.opts.Logger.Error("panic", "value", v, "stack", string(debug.Stack()))
				writeError(w, errInternal)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// ipLimiter is a fixed-window counter per client address.
type ipLimiter struct {
	max    int
	window time.Duration
	now    func() time.Time

	mu      sync.Mutex
	counts  map[string]int
	started time.Time
}

func newIPLimiter(max int, window time.Duration, now func() time.Time) *ipLimiter {
	return &ipLimiter{max: max, window: window, now: now, counts: map[string]int{}}
}

func (l *ipLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Sub(l.started) >= l.window {
		l.counts = map[string]int{}
		l.started = now
	}
	l.counts[key]++
	return l.counts[key] <= l.max
}

// limited applies the per-address limit to the sign-in endpoints.
func (s *Server) limited(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.limit.allow(clientIP(r)) {
			w.Header().Set("Retry-After", "60")
			writeError(w, &apiError{Status: http.StatusTooManyRequests, Code: "rate_limited", Message: "Too many attempts. Wait a minute and try again."})
			return
		}
		next(w, r)
	}
}
