package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/auth"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
)

// apiError is an error with an HTTP status and a message that is safe to show.
type apiError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

var (
	errForbidden = &apiError{Status: http.StatusForbidden, Code: "forbidden", Message: "You do not have access to this."}
	errNotFound  = &apiError{Status: http.StatusNotFound, Code: "not_found", Message: "That does not exist."}
	errInternal  = &apiError{Status: http.StatusInternalServerError, Code: "internal", Message: "Something went wrong on our side."}
	errSignIn    = &apiError{Status: http.StatusUnauthorized, Code: "unauthenticated", Message: "Sign in to continue."}
)

func badRequest(msg string) *apiError {
	return &apiError{Status: http.StatusBadRequest, Code: "bad_request", Message: msg}
}

// toAPIError maps errors from the stores to responses. Anything unexpected becomes a plain 500 and is logged by the
// caller; its text never reaches the client.
func toAPIError(err error) (*apiError, bool) {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
		return ae, true
	case errors.Is(err, org.ErrNotFound):
		return errNotFound, true
	case errors.Is(err, org.ErrLastOwner):
		return &apiError{Status: http.StatusConflict, Code: "last_owner", Message: "The organization needs at least one active owner."}, true
	case errors.Is(err, org.ErrConflict):
		return &apiError{Status: http.StatusConflict, Code: "conflict", Message: "That already exists, or conflicts with something that does."}, true
	case errors.Is(err, org.ErrInvalid):
		return &apiError{Status: http.StatusUnprocessableEntity, Code: "invalid", Message: "That value is not allowed."}, true
	case errors.Is(err, auth.ErrBadToken):
		return errSignIn, true
	}
	return errInternal, false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, e *apiError) {
	writeJSON(w, e.Status, map[string]any{"error": e})
}

// decode reads a JSON body strictly: unknown fields and trailing data are errors, and the size is capped.
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	if r.Header.Get("Content-Type") != "application/json" {
		return &apiError{Status: http.StatusUnsupportedMediaType, Code: "unsupported_media_type", Message: "Send application/json."}
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return badRequest("The request body is not valid: " + shortJSONError(err))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return badRequest("The request body has more than one value.")
	}
	return nil
}

func shortJSONError(err error) string {
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syn):
		return "malformed JSON"
	case errors.As(err, &typ):
		return "field " + typ.Field + " has the wrong type"
	case errors.Is(err, io.EOF):
		return "empty body"
	}
	return err.Error()
}

// optional distinguishes a field left out of a PATCH from a field set to null.
type optional[T any] struct {
	Set   bool
	Value *T
}

func (o *optional[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		o.Value = nil
		return nil
	}
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	o.Value = &v
	return nil
}
