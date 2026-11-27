package files

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUploadPreparationHasKnownOutcome(t *testing.T) {
	s := &Service{Options: Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}}
	r := httptest.NewRequest(http.MethodPost, "/api/files", nil)
	w := httptest.NewRecorder()

	s.uploadReadError(w, r, fmt.Errorf("reserve: %w", errUnknown))
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if w.Code != 503 || body.Code != "service_unavailable" {
		t.Fatalf("preparation cannot publish: %d %s", w.Code, w.Body.String())
	}
}

func TestMalformedMultipartPreservesBodyLimit(t *testing.T) {
	s := &Service{Options: Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}}
	r := httptest.NewRequest(http.MethodPost, "/api/files", nil)
	w := httptest.NewRecorder()

	s.multipartReadError(w, r, fmt.Errorf("multipart: %w", &http.MaxBytesError{Limit: 100}))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("body limit classified as syntax failure: %d", w.Code)
	}
}
