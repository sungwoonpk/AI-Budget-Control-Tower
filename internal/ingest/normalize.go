// Package ingest turns facts from a source into usage records: it keeps what is received, normalizes it, resolves
// whose it is, prices it where the tool did not, and keeps the rollups current.
package ingest

import (
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/otlp"
)

// Usage sources of an organization's tool: which signal counts for tokens and cost.
const (
	FromEvents  = "events"
	FromMetrics = "metrics"
)

// Record is one fact reduced to the measures the product keeps. A measure the fact did not report is zero.
type Record struct {
	ID string
	At time.Time

	Tool     string
	Model    string // normalized
	RawModel string // as the vendor wrote it

	Input, Output, CacheRead, CacheWrite, Reasoning int64
	Requests, Errors, RetriesExhausted, Sessions    int
	LinesAdded, LinesRemoved                        int64
	Commits, PullRequests                           int
	EditsAccepted, EditsRejected                    int
	ActiveMillis                                    int64

	// CostMicros is a cost the tool reported itself (an estimate by the tool, not a bill). Nil when it reported none.
	CostMicros *int64
	// Priceable says the record has tokens and no reported cost, and no other record of the same usage carries one, so
	// the price table should supply it.
	Priceable bool

	SessionHash string

	// Who it is about, strongest handle first when resolving.
	Email, AccountUUID, Device string
}

// Tokens is the sum of all token kinds.
func (r Record) Tokens() int64 { return r.Input + r.Output + r.CacheRead + r.CacheWrite + r.Reasoning }

var (
	dateSuffix    = regexp.MustCompile(`-\d{8}$`)
	bracketSuffix = regexp.MustCompile(`\[[^\]]*\]$`)
)

// NormalizeModel gives one name to the spellings of a model: lower case, without a provider prefix, a context-size
// marker such as "[1m]" or a trailing date stamp. A name it does not recognize is only lower-cased and trimmed.
func NormalizeModel(raw string) string {
	m := strings.ToLower(strings.TrimSpace(raw))
	m = bracketSuffix.ReplaceAllString(m, "")
	for _, p := range []string{"anthropic/", "google/", "models/"} {
		m = strings.TrimPrefix(m, p)
	}
	return dateSuffix.ReplaceAllString(m, "")
}

// Wanted reports whether a fact could become a usage record at all, so that facts nobody reads are not stored.
func Wanted(f otlp.Fact, usageSource string) bool {
	_, ok := normalize(f, usageSource)
	return ok
}

// Normalize maps a fact to a record. ok is false for a fact that carries no measure the product keeps, or whose
// signal the organization chose not to count (metrics when it counts events, and the reverse).
func Normalize(f otlp.Fact, usageSource string) (Record, bool) {
	r, ok := normalize(f, usageSource)
	if !ok {
		return Record{}, false
	}
	r.ID = f.RecordID
	r.At = f.At
	r.Tool = f.Tool
	r.SessionHash = f.SessionHash
	r.Email, r.AccountUUID, r.Device = f.Email, f.AccountUUID, f.Device
	return r, true
}

func normalize(f otlp.Fact, usageSource string) (Record, bool) {
	switch f.Tool {
	case otlp.ToolClaudeCode:
		return claudeCode(f, usageSource)
	case otlp.ToolGeminiCLI:
		return geminiCLI(f, usageSource)
	}
	return Record{}, false
}

func claudeCode(f otlp.Fact, usageSource string) (Record, bool) {
	a := f.Attrs
	var r Record
	if f.Kind == otlp.KindEvent {
		switch f.Name {
		case "api_request":
			if usageSource != FromEvents {
				return Record{}, false
			}
			r.setModel(str(a, "model"))
			r.Requests = 1
			r.Input, r.Output = integer(a, "input_tokens"), integer(a, "output_tokens")
			r.CacheRead, r.CacheWrite = integer(a, "cache_read_tokens"), integer(a, "cache_creation_tokens")
			// cost_usd is the precise figure; cost_usd_micros is the same number cut off at the micro.
			if c, ok := number(a, "cost_usd"); ok {
				r.setCost(c)
			} else if c, ok := number(a, "cost_usd_micros"); ok {
				m := int64(c)
				r.CostMicros = &m
			}
			r.Priceable = r.CostMicros == nil
		case "api_error":
			r.setModel(str(a, "model"))
			r.Errors = 1
		case "api_retries_exhausted":
			r.setModel(str(a, "model"))
			r.RetriesExhausted = 1
		default:
			return Record{}, false
		}
		return r, true
	}

	v := whole(f.Value)
	switch f.Name {
	case "token.usage":
		if usageSource != FromMetrics {
			return Record{}, false
		}
		r.setModel(str(a, "model"))
		switch str(a, "type") {
		case "input":
			r.Input = v
		case "output":
			r.Output = v
		case "cacheRead":
			r.CacheRead = v
		case "cacheCreation":
			r.CacheWrite = v
		default:
			return Record{}, false
		}
		// The cost.usage metric carries the cost of this usage; pricing the tokens as well would count it twice.
	case "cost.usage":
		if usageSource != FromMetrics {
			return Record{}, false
		}
		r.setModel(str(a, "model"))
		r.setCost(f.Value)
	case "session.count":
		r.Sessions = int(v)
	case "lines_of_code.count":
		switch str(a, "type") {
		case "added":
			r.LinesAdded = v
		case "removed":
			r.LinesRemoved = v
		default:
			return Record{}, false
		}
		r.setModel(str(a, "model"))
	case "commit.count":
		r.Commits = int(v)
	case "pull_request.count":
		r.PullRequests = int(v)
	case "code_edit_tool.decision":
		switch str(a, "decision") {
		case "accept":
			r.EditsAccepted = int(v)
		case "reject":
			r.EditsRejected = int(v)
		default:
			return Record{}, false
		}
	case "active_time.total":
		// Both kinds (time the person was active, time the CLI worked for them) are time spent with the tool. The
		// metric is in seconds; milliseconds keep the small increments from rounding away.
		r.ActiveMillis = whole(f.Value * 1000)
	default:
		return Record{}, false
	}
	return r, true
}

// geminiCLI is built from the documentation and has not been checked against a real capture.
func geminiCLI(f otlp.Fact, usageSource string) (Record, bool) {
	a := f.Attrs
	var r Record
	if f.Kind == otlp.KindEvent {
		switch f.Name {
		case "api_response":
			if usageSource != FromEvents {
				return Record{}, false
			}
			r.setModel(str(a, "model"))
			r.Requests = 1
			r.Input, r.Output = integer(a, "input_token_count"), integer(a, "output_token_count")
			r.CacheRead, r.Reasoning = integer(a, "cached_content_token_count"), integer(a, "thoughts_token_count")
			r.Priceable = true
		case "api_error":
			r.setModel(str(a, "model_name"))
			r.Errors = 1
		default:
			return Record{}, false
		}
		return r, true
	}

	v := whole(f.Value)
	switch f.Name {
	case "token.usage":
		if usageSource != FromMetrics {
			return Record{}, false
		}
		r.setModel(str(a, "model"))
		switch str(a, "type") {
		case "input":
			r.Input = v
		case "output":
			r.Output = v
		case "thought":
			r.Reasoning = v
		case "cache":
			r.CacheRead = v
		default: // "tool" tokens have no price line of their own
			return Record{}, false
		}
		r.Priceable = true
	case "api.request.count":
		if usageSource != FromMetrics {
			return Record{}, false
		}
		r.setModel(str(a, "model"))
		r.Requests = int(v)
	case "session.count":
		r.Sessions = int(v)
	case "lines.changed":
		switch str(a, "type") {
		case "added":
			r.LinesAdded = v
		case "removed":
			r.LinesRemoved = v
		default:
			return Record{}, false
		}
	default:
		return Record{}, false
	}
	return r, true
}

func (r *Record) setModel(raw string) {
	r.RawModel = raw
	r.Model = NormalizeModel(raw)
}

func (r *Record) setCost(usd float64) {
	m := int64(math.Round(usd * 1e6))
	r.CostMicros = &m
}

func str(a map[string]any, k string) string {
	s, _ := a[k].(string)
	return s
}

// number reads an int64 or float64 attribute.
func number(a map[string]any, k string) (float64, bool) {
	switch v := a[k].(type) {
	case int64:
		return float64(v), true
	case float64:
		return v, true
	}
	return 0, false
}

// integer reads a count; a missing, negative or non-numeric value is zero.
func integer(a map[string]any, k string) int64 {
	n, ok := number(a, k)
	if !ok || n < 0 {
		return 0
	}
	return int64(n)
}

// whole turns a metric increment into a count, never below zero.
func whole(v float64) int64 {
	if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return int64(math.Round(v))
}
