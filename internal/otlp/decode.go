package otlp

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"mime"
	"strings"

	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// MaxBody caps a request after decompression. An export is a batch of a few seconds of one agent's activity; this is
// generous, and it stops a small compressed body from expanding without limit.
const MaxBody = 16 << 20

// ErrTooLarge means the body is over MaxBody once decompressed.
var ErrTooLarge = errors.New("otlp: request body is too large")

// ErrContentType means the body is neither OTLP protobuf nor OTLP JSON.
var ErrContentType = errors.New("otlp: unsupported content type; send application/x-protobuf or application/json")

// Format is how an export was encoded.
type Format int

// The two encodings of OTLP over HTTP.
const (
	Protobuf Format = iota
	JSON
)

// FormatOf reads the encoding from a Content-Type header.
func FormatOf(contentType string) (Format, error) {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return 0, ErrContentType
	}
	switch mt {
	case "application/x-protobuf", "application/protobuf":
		return Protobuf, nil
	case "application/json":
		return JSON, nil
	}
	return 0, ErrContentType
}

// ReadBody reads a request body, undoing gzip when the sender used it, and never returns more than MaxBody bytes.
func ReadBody(body io.Reader, contentEncoding string) ([]byte, error) {
	r := body
	switch strings.ToLower(strings.TrimSpace(contentEncoding)) {
	case "", "identity":
	case "gzip":
		zr, err := gzip.NewReader(body)
		if err != nil {
			return nil, fmt.Errorf("otlp: bad gzip body: %w", err)
		}
		defer func() { _ = zr.Close() }()
		r = zr
	default:
		return nil, fmt.Errorf("otlp: unsupported content encoding %q", contentEncoding)
	}
	b, err := io.ReadAll(io.LimitReader(r, MaxBody+1))
	if err != nil {
		return nil, fmt.Errorf("otlp: read body: %w", err)
	}
	if len(b) > MaxBody {
		return nil, ErrTooLarge
	}
	return b, nil
}

func unmarshal(f Format, b []byte, m proto.Message) error {
	if f == JSON {
		// Senders can be newer than this code: ignore fields it does not know.
		return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(b, m)
	}
	return proto.Unmarshal(b, m)
}

// DecodeMetrics parses an export of metrics.
func DecodeMetrics(f Format, b []byte) (*colmetrics.ExportMetricsServiceRequest, error) {
	var req colmetrics.ExportMetricsServiceRequest
	if err := unmarshal(f, b, &req); err != nil {
		return nil, fmt.Errorf("otlp: decode metrics: %w", err)
	}
	return &req, nil
}

// DecodeLogs parses an export of log records.
func DecodeLogs(f Format, b []byte) (*collogs.ExportLogsServiceRequest, error) {
	var req collogs.ExportLogsServiceRequest
	if err := unmarshal(f, b, &req); err != nil {
		return nil, fmt.Errorf("otlp: decode logs: %w", err)
	}
	return &req, nil
}

// EncodeResponse marshals a response in the encoding the request used.
func EncodeResponse(f Format, m proto.Message) ([]byte, error) {
	if f == JSON {
		return protojson.Marshal(m)
	}
	return proto.Marshal(m)
}
