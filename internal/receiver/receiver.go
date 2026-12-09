// Package receiver is the OTLP/HTTP endpoint coding agents send telemetry to: POST /v1/logs and POST /v1/metrics,
// authenticated with a source token as a bearer token.
//
// It stores nothing but allow-listed facts (see package otlp) and answers as the OpenTelemetry protocol says: 200 with
// an empty body when everything was taken, 200 with a partial success when some of it was refused (the sender must not
// retry those), and an error status when the whole request failed. gRPC is not served; every agent we support can
// send OTLP over HTTP.
package receiver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/ingest"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/otlp"
)

// Options are the receiver's dependencies and limits.
type Options struct {
	DB     *db.DB
	Logger *slog.Logger
	Now    func() time.Time
	Window ingest.Window // zero means ingest.DefaultWindow

	// BadTokensPerMinute is how many unknown tokens one address may present before it is told to wait. Default 30.
	BadTokensPerMinute int
	// RequestsPerMinute is how many exports one source may send. Default 12000: a few hundred laptops exporting every
	// few seconds.
	RequestsPerMinute int
}

// Receiver serves the OTLP endpoints.
type Receiver struct {
	opts Options
	mux  *http.ServeMux
	bad  *counter
	rate *counter
}

// New builds a receiver.
func New(o Options) *Receiver {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Window == (ingest.Window{}) {
		o.Window = ingest.DefaultWindow
	}
	if o.BadTokensPerMinute == 0 {
		o.BadTokensPerMinute = 30
	}
	if o.RequestsPerMinute == 0 {
		o.RequestsPerMinute = 12000
	}
	r := &Receiver{opts: o, mux: http.NewServeMux(),
		bad: newCounter(o.BadTokensPerMinute, o.Now), rate: newCounter(o.RequestsPerMinute, o.Now)}
	r.mux.HandleFunc("POST /v1/logs", r.export(kindLogs))
	r.mux.HandleFunc("POST /v1/metrics", r.export(kindMetrics))
	r.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	return r
}

// Handler is the receiver as an http.Handler.
func (r *Receiver) Handler() http.Handler { return r.mux }

type kind int

const (
	kindLogs kind = iota
	kindMetrics
)

func (r *Receiver) export(k kind) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		ip := clientIP(req)
		if r.bad.exceeded(ip) {
			fail(w, http.StatusTooManyRequests, "too many unknown tokens from this address; wait a minute", "60")
			return
		}
		token, ok := bearer(req)
		if !ok {
			r.bad.add(ip)
			w.Header().Set("WWW-Authenticate", `Bearer realm="tower"`)
			fail(w, http.StatusUnauthorized, "send the source token as 'Authorization: Bearer <token>'", "")
			return
		}
		orgID, src, err := ingest.Authenticate(req.Context(), r.opts.DB, token)
		switch {
		case errors.Is(err, ingest.ErrBadSourceToken):
			r.bad.add(ip)
			w.Header().Set("WWW-Authenticate", `Bearer realm="tower"`)
			fail(w, http.StatusUnauthorized, "unknown or revoked source token", "")
			return
		case err != nil:
			r.opts.Logger.Error("receiver: authenticate", "error", err)
			fail(w, http.StatusServiceUnavailable, "try again", "5")
			return
		}
		r.rate.add(src.ID)
		if r.rate.exceeded(src.ID) {
			fail(w, http.StatusTooManyRequests, "this source is sending too fast", "30")
			return
		}

		format, err := otlp.FormatOf(req.Header.Get("Content-Type"))
		if err != nil {
			fail(w, http.StatusUnsupportedMediaType, "use application/x-protobuf or application/json", "")
			return
		}
		body, err := otlp.ReadBody(http.MaxBytesReader(w, req.Body, otlp.MaxBody), req.Header.Get("Content-Encoding"))
		var tooBig *http.MaxBytesError
		switch {
		case errors.Is(err, otlp.ErrTooLarge) || errors.As(err, &tooBig):
			fail(w, http.StatusRequestEntityTooLarge, "export larger than 16 MiB; send smaller batches", "")
			return
		case err != nil:
			fail(w, http.StatusBadRequest, "the body could not be read", "")
			return
		}

		var res *otlp.Result
		if k == kindLogs {
			msg, err := otlp.DecodeLogs(format, body)
			if err != nil {
				fail(w, http.StatusBadRequest, "the body is not a valid OTLP logs export", "")
				return
			}
			res = otlp.MapLogs(msg)
		} else {
			msg, err := otlp.DecodeMetrics(format, body)
			if err != nil {
				fail(w, http.StatusBadRequest, "the body is not a valid OTLP metrics export", "")
				return
			}
			res = otlp.MapMetrics(msg)
		}

		rejected, message, err := r.store(req.Context(), orgID, src, res)
		if err != nil {
			r.opts.Logger.Error("receiver: store", "error", err, "source", src.ID)
			fail(w, http.StatusServiceUnavailable, "try again", "5")
			return
		}
		var out proto.Message
		if k == kindLogs {
			out = &collogs.ExportLogsServiceResponse{}
			if rejected > 0 {
				out = &collogs.ExportLogsServiceResponse{PartialSuccess: &collogs.ExportLogsPartialSuccess{
					RejectedLogRecords: rejected, ErrorMessage: message}}
			}
		} else {
			out = &colmetrics.ExportMetricsServiceResponse{}
			if rejected > 0 {
				out = &colmetrics.ExportMetricsServiceResponse{PartialSuccess: &colmetrics.ExportMetricsPartialSuccess{
					RejectedDataPoints: rejected, ErrorMessage: message}}
			}
		}
		enc, err := otlp.EncodeResponse(format, out)
		if err != nil {
			fail(w, http.StatusInternalServerError, "could not encode the response", "")
			return
		}
		if format == otlp.JSON {
			w.Header().Set("Content-Type", "application/json")
		} else {
			w.Header().Set("Content-Type", "application/x-protobuf")
		}
		_, _ = w.Write(enc) // #nosec G705 -- the body is our own encoding of a fixed response message, not sender text
	}
}

// store writes what the export contained and says how much of it the sender should consider refused.
func (r *Receiver) store(ctx context.Context, orgID string, src ingest.Source, res *otlp.Result) (rejected int64, message string, err error) {
	var acc ingest.Accepted
	err = r.opts.DB.InOrg(ctx, orgID, func(tx pgx.Tx) error {
		var err error
		acc, err = ingest.Accept(ctx, tx, orgID, src, res.Facts, r.opts.Now(), r.opts.Window)
		if err != nil {
			return err
		}
		var problems []string
		if res.Message != "" {
			problems = append(problems, res.Message)
		}
		if acc.WrongTool > 0 {
			problems = append(problems, fmt.Sprintf("%d records come from another tool than this source's (%s); is the token in the right agent's settings?", acc.WrongTool, src.ToolID))
		}
		if acc.OutOfWindow > 0 {
			problems = append(problems, fmt.Sprintf("%d records have a timestamp outside the accepted window (older than %d days or more than %d hours ahead); check the sender's clock",
				acc.OutOfWindow, int(r.opts.Window.MaxAge.Hours()/24), int(r.opts.Window.MaxAhead.Hours())))
		}
		rejected = res.Rejected + int64(acc.WrongTool+acc.OutOfWindow)
		message = strings.Join(problems, "; ")
		if message != "" {
			return ingest.RecordDelivery(ctx, tx, src.ID, message)
		}
		return ingest.RecordDelivery(ctx, tx, src.ID, "")
	})
	return rejected, message, err
}

// bearer reads "Authorization: Bearer <token>".
func bearer(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	token = strings.TrimSpace(token)
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", false
	}
	return token, true
}

// fail writes an error as a google.rpc.Status-shaped JSON body, which is what OTLP senders log.
func fail(w http.ResponseWriter, status int, message, retryAfter string) {
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"code":%d,"message":%q}`, rpcCode(status), message)
}

// rpcCode maps an HTTP status to the gRPC status code OTLP/HTTP uses in error bodies.
func rpcCode(status int) int {
	switch status {
	case http.StatusBadRequest, http.StatusUnsupportedMediaType:
		return 3 // invalid argument
	case http.StatusUnauthorized:
		return 16 // unauthenticated
	case http.StatusRequestEntityTooLarge:
		return 8 // resource exhausted
	case http.StatusTooManyRequests:
		return 8
	case http.StatusServiceUnavailable:
		return 14 // unavailable
	}
	return 2 // unknown
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// counter counts events per key in one-minute windows.
type counter struct {
	max     int
	now     func() time.Time
	mu      sync.Mutex
	counts  map[string]int
	started time.Time
}

func newCounter(max int, now func() time.Time) *counter {
	return &counter{max: max, now: now, counts: map[string]int{}}
}

func (c *counter) roll() {
	if now := c.now(); now.Sub(c.started) >= time.Minute {
		c.counts = map[string]int{}
		c.started = now
	}
}

func (c *counter) add(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.roll()
	c.counts[key]++
}

func (c *counter) exceeded(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.roll()
	return c.counts[key] > c.max
}
