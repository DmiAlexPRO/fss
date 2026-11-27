package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fss/internal/config"

	"github.com/go-chi/chi/v5"
)

const testOrigin = "https://fss.example.test"

func TestRejectedStreamingRequestFinishesBeforeBody(t *testing.T) {
	api := New(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), testOrigin, config.DefaultFilePolicy(), nil)
	server := httptest.NewUnstartedServer(api)
	closed := make(chan struct{}, 1)
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- struct{}{}
		}
	}
	server.Start()
	defer server.Close()
	body, writer := io.Pipe()
	defer writer.Close()
	stopWriter := time.AfterFunc(5*time.Second, func() { _ = writer.CloseWithError(io.ErrClosedPipe) })
	defer stopWriter.Stop()
	req, err := http.NewRequest(http.MethodPost, server.URL+"/api/session", body)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = 32
	client := server.Client()
	client.Timeout = 3 * time.Second
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := response.Body.Close(); err != nil {
			t.Errorf("close response body: %v", err)
		}
	}()
	if response.StatusCode != http.StatusForbidden || !response.Close {
		t.Fatalf("unexpected early response: %s, close=%t", response.Status, response.Close)
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("connection stayed open waiting for the unfinished request body")
	}
}

func TestJSONRetryDelayMatchesHeader(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	response := httptest.NewRecorder()
	response.Header().Set("Retry-After", "37")
	WriteError(response, request, 429, "rate_limited", "busy")
	var body struct {
		RetryAfterSeconds int `json:"retryAfterSeconds"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body.RetryAfterSeconds != 37 {
		t.Fatalf("missing retry delay: %s", response.Body)
	}
}

func TestPanicDiagnosticsPreserveAbortAndKeepPanicValuesPrivate(t *testing.T) {
	var log bytes.Buffer
	const secret = "private panic content"
	api := New(
		nil, slog.New(slog.NewJSONHandler(&log, nil)), testOrigin, config.DefaultFilePolicy(),
		func(router chi.Router) {
			router.Get("/api/panic", func(http.ResponseWriter, *http.Request) { panic(secret) })
			router.Get("/api/abort", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
			router.Get("/api/partial", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				panic(secret)
			})
		},
	)

	call := func(path string) (rec *httptest.ResponseRecorder, cause any) {
		rec = httptest.NewRecorder()
		defer func() { cause = recover() }()
		api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return
	}

	rec, cause := call("/api/panic")
	wantResponse(t, rec, http.StatusInternalServerError, "internal_error")
	if cause != nil ||
		!strings.Contains(log.String(), "TestPanicDiagnostics") ||
		!strings.Contains(log.String(), rec.Header().Get("X-Request-ID")) ||
		strings.Contains(log.String(), secret) {
		t.Fatalf("unexpected panic diagnostics: %q (recovered %T)", &log, cause)
	}

	log.Reset()
	if _, cause := call("/api/abort"); cause != http.ErrAbortHandler || log.Len() != 0 {
		t.Fatalf("explicit abort changed: recovered %T, log %q", cause, &log)
	}

	if rec, cause := call("/api/partial"); cause != http.ErrAbortHandler ||
		rec.Code != http.StatusOK || rec.Body.Len() != 0 ||
		!strings.Contains(log.String(), "request handler panicked") ||
		strings.Contains(log.String(), secret) {
		t.Fatalf("unexpected partial response or diagnostics: recovered %T, status %d", cause, rec.Code)
	}
}

func TestAuthRequestValidation(t *testing.T) {
	api := New(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), testOrigin, config.DefaultFilePolicy(), nil)
	tests := []struct {
		name, origin, csrf, contentType, body string
		status                                int
		code                                  string
	}{
		{"missing CSRF", testOrigin, "", "application/json", "{}", 403, "csrf_rejected"},
		{"foreign origin", "https://example.test", "1", "application/json", "{}", 403, "csrf_rejected"},
		{"media type", testOrigin, "1", "text/plain", "{}", 415, "unsupported_media_type"},
		{"body limit", testOrigin, "1", "application/json", strings.Repeat(" ", 35713), 413, "limit_exceeded"},
		{
			"trailing value", testOrigin, "1", "application/json",
			`{"login":"alice","password":"x"}{}`, 400, "invalid_request",
		},
		{
			"duplicate field", testOrigin, "1", "application/json",
			`{"login":"alice","login":"bob","password":"x"}`, 400, "invalid_request",
		},
		{
			"unknown field", testOrigin, "1", "application/json",
			`{"Login":"alice","password":"x"}`, 400, "invalid_request",
		},
		{
			"invalid surrogate", testOrigin, "1", "application/json",
			`{"login":"alice","password":"\uD800"}`, 400, "invalid_request",
		},
		{
			"password null", testOrigin, "1", "application/json",
			`{"login":"alice","password":null}`, 400, "invalid_request",
		},
		{
			"login syntax", testOrigin, "1", "application/json",
			`{"login":"\talice","password":"x"}`, 400, "invalid_request",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/api/session", strings.NewReader(test.body))
			request.Header.Set("X-Request-ID", "39aea79d6b1d439eaa4497d17c950eed")
			request.Header.Set("Origin", test.origin)
			request.Header.Set("X-FSS-CSRF", test.csrf)
			request.Header.Set("Content-Type", test.contentType)

			response := httptest.NewRecorder()
			api.ServeHTTP(response, request)

			if response.Code != test.status || !strings.Contains(response.Body.String(), test.code) {
				t.Fatalf("got %d %s", response.Code, response.Body)
			}
			if response.Header().Get("X-Request-ID") != request.Header.Get("X-Request-ID") ||
				response.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("missing common response headers")
			}
		})
	}
}

func TestAuthBodyPreservesValidUnicode(t *testing.T) {
	body := []byte(`{"password":"  \uD83D\uDD11 \\uD800  "}`)
	var password string
	if !validSurrogatePairs(body) ||
		!decodeAuthObject(body, map[string]any{"password": &password}) ||
		password != "  🔑 \\uD800  " {
		t.Fatalf("password was altered: %q", password)
	}
}

func TestRouteErrors(t *testing.T) {
	api := New(
		nil, slog.New(slog.NewTextHandler(io.Discard, nil)), testOrigin, config.DefaultFilePolicy(),
		func(router chi.Router) {
			router.Get("/api/files/{id}/download", func(http.ResponseWriter, *http.Request) {
				t.Fatal("unexpected download dispatch")
			})
		},
	)

	for _, test := range []struct {
		method, path, allow, code string
		status                    int
	}{
		{"GET", "/api/missing", "", "not_found", 404},
		{"HEAD", "/api/files/1/download", "GET", "method_not_allowed", 405},
		{"PUT", "/api/session", "DELETE, GET, POST", "method_not_allowed", 405},
	} {
		response := httptest.NewRecorder()
		api.ServeHTTP(response, httptest.NewRequest(test.method, test.path, nil))
		wantResponse(t, response, test.status, test.code)
		if response.Header().Get("Allow") != test.allow || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected response headers: %v", response.Header())
		}
	}
}
