package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAPanicBecomesAPlainServerError(t *testing.T) {
	s, err := New(Options{BaseURL: "http://localhost:8080"})
	if err != nil {
		t.Fatal(err)
	}
	h := s.recoverPanics(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("secret detail") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "secret detail") || !strings.Contains(rec.Body.String(), `"internal"`) {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}
