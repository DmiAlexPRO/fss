//go:build linux

package files

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"fss/internal/auth"
	"fss/internal/httpapi"
	"fss/internal/storage"
	"fss/internal/testfault"
)

func checkUploadCommitLoss(t *testing.T, options Options, root string, principal auth.Principal, token string, foreignID int64) {
	healthy, err := New(options)
	if err != nil {
		t.Fatal(err)
	}

	const origin = "https://files.test"
	healthyAPI := httpapi.New(healthy.Auth, healthy.Logger, origin, healthy.Policy, healthy.Register)
	var publishedIDs []int64
	for _, scenario := range testfault.CommitCases() {
		t.Run(scenario.Name, func(t *testing.T) {
			ctx := t.Context()
			requestID := storage.RandomKey()
			faulted, fault := testfault.FaultedPool(t, options.Pool, scenario,
				"UPDATE fss.file_metadata SET state='ready',upload_date=",
				"SELECT id FROM fss.users WHERE id=$1 FOR UPDATE")
			faultedOptions := options
			faultedOptions.Pool = faulted
			faultedOptions.Auth = auth.New(faulted)
			service, err := New(faultedOptions)
			if err != nil {
				t.Fatal(err)
			}
			api := httpapi.New(service.Auth, service.Logger, origin, service.Policy, service.Register)
			send := func(handler http.Handler, req *http.Request) *httptest.ResponseRecorder {
				req.Header.Set("X-Request-ID", requestID)
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, req)
				return response
			}
			list := func() []FileMeta {
				t.Helper()
				response := send(healthyAPI, fileTestRequest(ctx, principal, token, http.MethodGet, "/api/files", "", nil))
				var metadata []FileMeta
				if err := json.Unmarshal(response.Body.Bytes(), &metadata); response.Code != http.StatusOK || err != nil {
					t.Fatalf("list: HTTP %d %s", response.Code, response.Body)
				}
				return metadata
			}

			previousFiles := len(list())
			content := requestID + " complete file\n"
			upload := fileTestCreate(t, ctx, healthyAPI, principal, token, requestID+".txt", len(content))
			response := send(api, fileTestAppendRequest(ctx, principal, token, upload.ID, 0, strings.NewReader(content)))
			fault.Check(t)
			testfault.WaitForTransaction(t, options.Pool, principal.UserID)
			if scenario.Committed && !scenario.ConfirmationLost {
				var result Upload
				if err := json.Unmarshal(response.Body.Bytes(), &result); response.Code != http.StatusOK || err != nil ||
					result.File == nil || result.File.ID != upload.ID || result.File.AntivirusStatus != "not_scanned" {
					t.Fatalf("confirmed publication: HTTP %d %s", response.Code, response.Body)
				}
			} else {
				wantCode := "service_unavailable"
				if scenario.ConfirmationLost {
					wantCode = "operation_outcome_unknown"
				}
				var body map[string]string
				if err := json.Unmarshal(response.Body.Bytes(), &body); response.Code != http.StatusServiceUnavailable ||
					err != nil || body["code"] != wantCode || body["requestId"] != requestID || body["message"] == "" {
					t.Fatalf("expected HTTP 503 %s, got %d: %s", wantCode, response.Code, response.Body)
				}
				var audited int
				result, reason := "rejected", "service_unavailable"
				if scenario.ConfirmationLost {
					result, reason = "outcome_unknown", "operation_outcome_unknown"
				}
				if err := options.Pool.QueryRow(ctx, `SELECT count(*) FROM fss.audit_events
					WHERE request_id=$1 AND user_id=$2 AND operation='upload' AND result=$3 AND details->>'reason'=$4
					AND batch_id IS NOT NULL AND file_id=$5`, requestID, principal.UserID, result, reason, upload.ID).Scan(&audited); err != nil || audited != 1 {
					t.Fatalf("audit rows for %s=%d: %v", result, audited, err)
				}
			}
			if len(response.Result().Cookies()) != 0 {
				t.Fatal("upload changed the session cookie")
			}

			var state string
			var received int64
			if err := options.Pool.QueryRow(ctx, "SELECT state,received_bytes FROM fss.file_metadata WHERE id=$1", upload.ID).
				Scan(&state, &received); err != nil || received != int64(len(content)) {
				t.Fatalf("accepted bytes were not kept: state=%s received=%d err=%v", state, received, err)
			}
			wantState, wantListed := "pending", previousFiles
			if scenario.Committed {
				wantState, wantListed = "ready", previousFiles+1
			}
			if state != wantState || len(list()) != wantListed {
				t.Fatalf("state=%s listed=%d, want %s and %d", state, len(list()), wantState, wantListed)
			}

			status := send(healthyAPI, fileTestRequest(ctx, principal, token, http.MethodGet, fmt.Sprintf("/api/uploads/%d", upload.ID), "", nil))
			var current Upload
			if err := json.Unmarshal(status.Body.Bytes(), &current); status.Code != http.StatusOK || err != nil ||
				current.ReceivedBytes != int64(len(content)) || (current.File != nil) != scenario.Committed {
				t.Fatalf("upload state after lost commit: HTTP %d %s", status.Code, status.Body)
			}
			if !scenario.Committed {
				if err := healthy.reconcile(ctx); err != nil {
					t.Fatal(err)
				}
				retried := fileTestAppend(t, ctx, healthyAPI, principal, token, upload.ID, int64(len(content)), "", http.StatusOK)
				if retried.File == nil {
					t.Fatal("retrying publication did not publish the complete upload")
				}
			}
			download := send(healthyAPI, fileTestRequest(ctx, principal, token, http.MethodGet, fmt.Sprintf("/api/files/%d/download", upload.ID), "", nil))
			if download.Code != http.StatusOK || download.Body.String() != content {
				t.Fatalf("published bytes differ: HTTP %d", download.Code)
			}
			var published int
			if err := options.Pool.QueryRow(ctx, `SELECT count(*) FROM fss.audit_events
				WHERE user_id=$1 AND operation='upload' AND result='published' AND file_id=$2`,
				principal.UserID, upload.ID).Scan(&published); err != nil || published != 1 {
				t.Fatalf("published audit rows=%d: %v", published, err)
			}
			publishedIDs = append(publishedIDs, upload.ID)
		})
	}

	if len(publishedIDs) < 2 {
		t.Fatal("requires two published files for mixed-owner deletion")
	}
	t.Run("delete committed", func(t *testing.T) {
		checkDeleteCommitLoss(t, healthy, healthyAPI, origin, principal, token, publishedIDs[0], foreignID, true)
	})
	t.Run("delete rolled back", func(t *testing.T) {
		checkDeleteCommitLoss(t, healthy, healthyAPI, origin, principal, token, publishedIDs[1], foreignID, false)
	})
}

func checkDeleteCommitLoss(t *testing.T, healthy *Service, healthyAPI http.Handler, origin string,
	principal auth.Principal, token string, ownID, foreignID int64, committed bool,
) {
	ctx := t.Context()
	requestID := storage.RandomKey()
	faulted, fault := testfault.FaultedPool(t, healthy.Pool, testfault.CommitCase{Committed: committed},
		"UPDATE fss.file_metadata SET state='deleting'", "")
	options := healthy.Options
	options.Pool, options.Auth = faulted, auth.New(faulted)
	service, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	send := func(api http.Handler, method, path string, body io.Reader) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, body).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		req.Header.Set("X-FSS-CSRF", "1")
		req.Header.Set("X-FSS-Session", principal.SessionID)
		req.Header.Set("X-Request-ID", requestID)
		req.AddCookie(&http.Cookie{Name: "__Host-fss_session", Value: token})
		response := httptest.NewRecorder()
		api.ServeHTTP(response, req)
		return response
	}
	type fixture struct {
		key, ownership, state string
		reserved              int64
	}
	read := func(id int64) fixture {
		t.Helper()
		var file fixture
		err := healthy.Pool.QueryRow(ctx, `SELECT stored_file_name, ownership_token, state, reserved_bytes
			FROM fss.file_metadata WHERE id=$1`, id).Scan(&file.key, &file.ownership, &file.state, &file.reserved)
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	checkBytes := func(file fixture, want bool) {
		t.Helper()
		handle, err := healthy.Storage.Read(file.key, file.ownership)
		if handle != nil {
			defer func() { _ = handle.Close() }()
		}
		if !want {
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("deleted bytes remain: %v", err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, handle)
		if err != nil || n != file.reserved {
			t.Fatalf("retained bytes: got %d, want %d, err=%v", n, file.reserved, err)
		}
	}

	own, foreign := read(ownID), read(foreignID)
	if own.state != "ready" || foreign.state != "ready" {
		t.Fatal("mixed deletion requires two visible files")
	}
	response := send(httpapi.New(service.Auth, service.Logger, origin, service.Policy, service.Register),
		http.MethodDelete, "/api/files", bytes.NewBufferString(fmt.Sprintf("[%d,%d]", ownID, foreignID)))
	fault.Check(t)
	testfault.WaitForTransaction(t, healthy.Pool, principal.UserID)
	var body map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &body); response.Code != http.StatusServiceUnavailable ||
		err != nil || body["code"] != "operation_outcome_unknown" || body["requestId"] != requestID ||
		body["message"] == "" || len(response.Result().Cookies()) != 0 {
		t.Fatalf("mixed deletion should request reconciliation: HTTP %d %s", response.Code, response.Body)
	}

	wantState, wantStatus, wantAudit := "ready", http.StatusOK, 0
	if committed {
		wantState, wantStatus, wantAudit = "deleting", http.StatusNotFound, 1
	}
	var audited, foreignAudits int
	err = healthy.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE file_id=$3), count(*) FILTER (WHERE file_id<>$3)
		FROM fss.audit_events WHERE request_id=$1 AND user_id=$2 AND operation='delete' AND result='hidden'`,
		requestID, principal.UserID, ownID).Scan(&audited, &foreignAudits)
	if err != nil || audited != wantAudit || foreignAudits != 0 ||
		read(ownID).state != wantState || read(foreignID) != foreign {
		t.Fatalf("mixed deletion persistence: audit rows=%d other rows=%d err=%v", audited, foreignAudits, err)
	}

	list := send(healthyAPI, http.MethodGet, "/api/files", nil)
	var metadata []FileMeta
	if err := json.Unmarshal(list.Body.Bytes(), &metadata); list.Code != http.StatusOK || err != nil {
		t.Fatalf("list reconciliation: HTTP %d %s", list.Code, list.Body)
	}
	ownListed := false
	for _, file := range metadata {
		ownListed = ownListed || file.ID == ownID
		if file.ID == foreignID {
			t.Fatal("list revealed the foreign file")
		}
	}

	downloadPath := fmt.Sprintf("/api/files/%d/download", ownID)
	if download := send(healthyAPI, http.MethodGet, downloadPath, nil); download.Code != wantStatus || ownListed == committed {
		t.Fatalf("unexpected file visibility after mixed deletion: listed=%t download HTTP %d", ownListed, download.Code)
	}
	checkBytes(own, true)

	for range 2 {
		if err := healthy.cleanup(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var remaining int
	err = healthy.Pool.QueryRow(ctx, "SELECT count(*) FROM fss.file_metadata WHERE id=$1", ownID).Scan(&remaining)
	if err != nil || remaining != 1-wantAudit || read(foreignID) != foreign {
		t.Fatalf("mixed deletion cleanup: rows=%d err=%v", remaining, err)
	}
	checkBytes(own, !committed)
	checkBytes(foreign, true)
}
