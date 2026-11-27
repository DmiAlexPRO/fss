package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"testing"

	"fss/internal/auth"
	"fss/internal/config"
	"fss/internal/testfault"

	"github.com/jackc/pgx/v5/pgxpool"
)

func checkAuthCommitLoss(t *testing.T, app, operator *pgxpool.Pool, blocklist, secret string) {
	base := auth.New(app)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	policy := config.DefaultFilePolicy()
	healthy := New(base, logger, testOrigin, policy, nil)

	operations := []struct {
		name, method, path, audit, mutation string
	}{
		{"login", http.MethodPost, "/api/session", "login", "INSERT INTO sessions"},
		{
			"logout", http.MethodDelete, "/api/session", "logout",
			"UPDATE sessions SET revoked_at = clock_timestamp() WHERE id = $1",
		},
		{
			"selected", http.MethodDelete, "/api/sessions", "sessions_revoke",
			"UPDATE sessions SET revoked_at = clock_timestamp() WHERE id = $1",
		},
		{
			"all", http.MethodDelete, "/api/sessions", "sessions_revoke",
			"UPDATE sessions SET revoked_at = clock_timestamp() WHERE id = $1",
		},
	}
	for _, operation := range operations {
		for _, scenario := range testfault.CommitCases() {
			t.Run(operation.name+"/"+scenario.Name, func(t *testing.T) {
				ctx := t.Context()
				login := "commit-" + NewRequestID()
				if err := auth.ManageAccount(ctx, operator, "create", login, NewRequestID(), []byte(secret), blocklist); err != nil {
					t.Fatal(err)
				}
				logIn := func() (auth.Principal, string) {
					t.Helper()
					principal, token, err := base.Login(ctx, login, secret, "", netip.MustParseAddr("192.0.2.2"), NewRequestID())
					if err != nil {
						t.Fatal(err)
					}
					return principal, token
				}
				current, token := logIn()

				var sibling auth.Principal
				var payload map[string]any
				switch operation.name {
				case "login":
					payload = map[string]any{"login": login, "password": secret}
				case "selected", "all":
					sibling, _ = logIn()
					payload = map[string]any{"scope": operation.name, "password": secret}
					if operation.name == "selected" {
						payload["sessionIds"] = []string{current.SessionID, "00000000-0000-4000-8000-000000000001"}
					}
				}
				body, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}

				faulted, fault := testfault.FaultedPool(
					t, app, scenario, operation.mutation, "SELECT id FROM users WHERE id = $1 FOR UPDATE",
				)
				requestID := NewRequestID()
				send := func(api http.Handler, method, path, cookie string, body []byte) *httptest.ResponseRecorder {
					request := httptest.NewRequest(method, path, bytes.NewReader(body)).WithContext(ctx)
					request.Header.Set("Content-Type", "application/json")
					request.Header.Set("Origin", testOrigin)
					request.Header.Set("X-FSS-CSRF", "1")
					request.Header.Set("X-FSS-Session", current.SessionID)
					request.Header.Set("X-FSS-Client-IP", "192.0.2.3")
					request.Header.Set("X-Request-ID", requestID)
					request.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
					response := httptest.NewRecorder()
					api.ServeHTTP(response, request)
					return response
				}
				response := send(
					New(auth.New(faulted), logger, testOrigin, policy, nil),
					operation.method, operation.path, token, body,
				)
				fault.Check(t)
				testfault.WaitForTransaction(t, app, current.UserID)

				cookies := response.Result().Cookies()
				auditedID := current.SessionID
				if operation.name == "login" {
					auditedID = ""
				}
				if scenario.Committed && !scenario.ConfirmationLost {
					if len(cookies) != 1 {
						t.Fatal("confirmed session mutation did not return a session cookie")
					}
					cookie := cookies[0]
					if cookie.Name != cookieName || !cookie.Secure || !cookie.HttpOnly ||
						cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Domain != "" {
						t.Fatal("session cookie attributes are invalid")
					}
					switch operation.name {
					case "login":
						wantResponse(t, response, http.StatusOK, "")
						var created session
						if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil ||
							!auth.ValidSessionID(created.SessionID) || created.SessionID == current.SessionID ||
							created.Login != login || cookie.Value == "" || cookie.Value == token || cookie.MaxAge <= 0 {
							t.Fatal("login did not issue a replacement session")
						}
						auditedID = created.SessionID
						wantResponse(t, send(healthy, http.MethodGet, "/api/session", cookie.Value, nil), http.StatusOK, auditedID)
					case "logout":
						wantResponse(t, response, http.StatusNoContent, "")
						if response.Body.Len() != 0 || cookie.Value != "" || cookie.MaxAge >= 0 {
							t.Fatal("logout did not return an empty body and expire its cookie")
						}
					default:
						wantResponse(t, response, http.StatusOK, "")
						var result auth.RevocationResult
						wantCount := 1
						if operation.name == "all" {
							wantCount = 2
						}
						if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil ||
							!result.CurrentSessionRevoked || cookie.Value != "" || cookie.MaxAge >= 0 ||
							len(result.RevokedIDs) != wantCount || !slices.Contains(result.RevokedIDs, current.SessionID) {
							t.Fatal("revocation did not confirm all expected sessions and expire the current cookie")
						}
						if operation.name == "selected" && (len(result.Errors) != 1 || result.Errors[0].Code != "not_found") {
							t.Fatal("selected revocation did not report the missing session")
						}
						if operation.name == "all" && (len(result.Errors) != 0 || !slices.Contains(result.RevokedIDs, sibling.SessionID)) {
							t.Fatal("revocation of all sessions did not report the sibling session")
						}
					}
				} else {
					code := "service_unavailable"
					if scenario.ConfirmationLost {
						code = "operation_outcome_unknown"
					}
					wantResponse(t, response, http.StatusServiceUnavailable, code)
					var body map[string]string
					if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body["code"] != code ||
						body["requestId"] != requestID || body["message"] == "" || len(cookies) != 0 {
						t.Fatal("unconfirmed or rolled-back session mutation changed its cookie or returned the wrong error")
					}
				}

				var revoked bool
				var audited int
				err = app.QueryRow(ctx, `SELECT revoked_at IS NOT NULL, (SELECT count(*) FROM audit_events
					WHERE request_id = $2 AND user_id = $3 AND operation = $4 AND result = 'success'
					AND ($5 = '' OR details ->> 'sessionId' = $5)) FROM sessions WHERE id = $1`,
					current.SessionID, requestID, current.UserID, operation.audit, auditedID).Scan(&revoked, &audited)
				wantAudit := 0
				if scenario.Committed {
					wantAudit = 1
				}
				if err != nil || revoked != scenario.Committed || audited != wantAudit {
					t.Fatalf("session mutation persistence: current revoked=%t, audit rows=%d, err=%v", revoked, audited, err)
				}
				if operation.name == "login" {
					var replacements int
					err := app.QueryRow(ctx, `SELECT count(*) FROM sessions AS s JOIN audit_events AS a
						ON a.details ->> 'sessionId' = s.id::text
						WHERE a.request_id = $1 AND a.operation = 'login' AND s.user_id = $2
						AND s.id <> $3 AND s.revoked_at IS NULL`, requestID, current.UserID, current.SessionID).Scan(&replacements)
					if err != nil || replacements != wantAudit {
						t.Fatalf("active replacement sessions=%d, want=%d, err=%v", replacements, wantAudit, err)
					}
				}
				if sibling.SessionID != "" {
					err := app.QueryRow(ctx, "SELECT revoked_at IS NOT NULL FROM sessions WHERE id=$1", sibling.SessionID).Scan(&revoked)
					if err != nil || revoked != (scenario.Committed && operation.name == "all") {
						t.Fatalf("unexpected sibling session outcome: revoked=%t err=%v", revoked, err)
					}
				}

				if scenario.Committed {
					wantResponse(t, send(healthy, http.MethodGet, "/api/session", token, nil),
						http.StatusUnauthorized, "authentication_required",
					)
				} else {
					wantResponse(t, send(healthy, http.MethodGet, "/api/session", token, nil), http.StatusOK, current.SessionID)
				}
			})
		}
	}
}
