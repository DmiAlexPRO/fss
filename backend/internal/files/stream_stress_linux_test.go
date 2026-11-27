//go:build linux

package files

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fss/internal/auth"
	"fss/internal/httpapi"
	"fss/internal/storage"

	"github.com/jackc/pgx/v5/pgxpool"
)

const fileTestOrigin = "https://files.test"

func fileTestHandler(service *Service) http.Handler {
	return httpapi.New(service.Auth, service.Logger, fileTestOrigin, service.Policy, service.Register)
}

func fileTestRequest(ctx context.Context, principal auth.Principal, token, method, path, contentType string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, path, body).WithContext(ctx)
	req.Header.Set("Origin", fileTestOrigin)
	req.Header.Set("X-FSS-CSRF", "1")
	req.Header.Set("X-FSS-Session", principal.SessionID)
	req.Header.Set("X-FSS-Client-IP", "127.0.0.1")
	req.Header.Set("Content-Type", contentType)
	req.AddCookie(&http.Cookie{Name: "__Host-fss_session", Value: token})
	return req
}

func fileTestCall(t *testing.T, handler http.Handler, req *http.Request, status int) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != status {
		t.Fatalf("%s %s: status=%d, want %d: %s", req.Method, req.URL.Path, rec.Code, status, rec.Body)
	}
	return rec
}

func fileTestMultipart(t *testing.T, complete bool, parts ...string) (*bytes.Buffer, string) {
	t.Helper()
	body := new(bytes.Buffer)
	writer := multipart.NewWriter(body)
	for i, content := range parts {
		part, err := writer.CreateFormFile("files", fmt.Sprintf("test-%d.txt", i))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(part, content); err != nil {
			t.Fatal(err)
		}
	}
	if complete {
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return body, writer.FormDataContentType()
}

func fileTestUpload(t *testing.T, ctx context.Context, handler http.Handler, principal auth.Principal, token, content string) FileMeta {
	t.Helper()
	body, typ := fileTestMultipart(t, true, content)
	rec := fileTestCall(t, handler, fileTestRequest(ctx, principal, token, "POST", "/api/files", typ, body), 201)
	var metas []FileMeta
	if err := json.Unmarshal(rec.Body.Bytes(), &metas); err != nil || len(metas) != 1 {
		t.Fatalf("upload response: %v (%s)", err, rec.Body)
	}
	return metas[0]
}

func fileTestWait(t *testing.T, ctx context.Context, description string, condition func() (bool, error)) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		ok, err := condition()
		if err != nil {
			t.Fatalf("%s: %v", description, err)
		}
		if ok {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", description, ctx.Err())
		}
	}
}

func startBrokenUpload(t *testing.T, ctx context.Context, addr string, principal auth.Principal, token string) net.Conn {
	t.Helper()
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}

	body, typ := fileTestMultipart(t, false, "complete but unpublished\n", strings.Repeat("a", (1<<20)+(16<<10)))
	_, err = fmt.Fprintf(
		conn,
		"POST /api/files HTTP/1.1\r\n"+
			"Host: %s\r\n"+
			"Origin: %s\r\n"+
			"X-FSS-CSRF: 1\r\n"+
			"X-FSS-Session: %s\r\n"+
			"X-FSS-Client-IP: 127.0.0.1\r\n"+
			"Cookie: __Host-fss_session=%s\r\n"+
			"Content-Type: %s\r\n"+
			"Content-Length: %d\r\n"+
			"\r\n",
		addr, fileTestOrigin, principal.SessionID, token, typ, body.Len()+4096,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := body.WriteTo(conn); err != nil {
		t.Fatal(err)
	}
	return conn
}

func waitForPartialWrite(t *testing.T, ctx context.Context, pool *pgxpool.Pool, root string, owner int64) (keys []string, ids []int64) {
	t.Helper()
	fileTestWait(t, ctx, "two pending objects and an actual partial write", func() (bool, error) {
		rows, err := pool.Query(ctx, `SELECT stored_file_name,id,reserved_bytes,file_size IS NOT NULL
			FROM fss.file_metadata WHERE owner_id=$1 AND state='pending' AND disk_stage='owned' ORDER BY id`, owner)
		if err != nil {
			return false, err
		}
		defer rows.Close()
		keys, ids = nil, nil
		for rows.Next() {
			var key string
			var id, reserved int64
			var complete bool
			if err := rows.Scan(&key, &id, &reserved, &complete); err != nil {
				return false, err
			}
			if len(keys) == 0 && !complete || len(keys) == 1 && (complete || reserved != 1<<20) {
				return false, nil
			}
			stat, err := os.Stat(filepath.Join(root, key, "data"))
			if errors.Is(err, os.ErrNotExist) || err == nil && stat.Size() != reserved {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			keys, ids = append(keys, key), append(ids, id)
		}
		return len(keys) == 2, rows.Err()
	})
	return keys, ids
}

func assertFileTestCleanup(t *testing.T, ctx context.Context, pool *pgxpool.Pool, root string, owner int64, keys []string) {
	t.Helper()
	var count, reserved int64
	if err := pool.QueryRow(ctx,
		"SELECT count(*), COALESCE(sum(reserved_bytes),0) FROM fss.file_metadata WHERE owner_id=$1",
		owner,
	).Scan(&count, &reserved); err != nil {
		t.Fatal(err)
	}
	if count != 0 || reserved != 0 {
		t.Fatalf("metadata or quota survived cleanup: rows=%d, reserved=%d", count, reserved)
	}

	for _, key := range keys {
		if _, err := os.Lstat(filepath.Join(root, key)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("object %s survived cleanup: %v", key, err)
		}
	}
}

type blockedDownload struct {
	http.ResponseWriter
	started  chan int
	release  chan struct{}
	ctx      context.Context
	once     sync.Once
	flushErr error
}

func (w *blockedDownload) Flush() { _ = w.FlushError() }

func (w *blockedDownload) FlushError() error {
	if w.flushErr != nil {
		return w.flushErr
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *blockedDownload) Write(data []byte) (int, error) {
	w.once.Do(func() { w.started <- len(data) })
	select {
	case <-w.release:
		return w.ResponseWriter.Write(data)
	case <-w.ctx.Done():
		return 0, w.ctx.Err()
	}
}

func checkFileStress(t *testing.T, base *Service, root string, principal auth.Principal, token string) {
	service, err := New(base.Options)
	if err != nil {
		t.Fatal(err)
	}
	handler := fileTestHandler(service)

	t.Run("client disconnect after a partial write", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		done := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method == "POST" {
				defer close(done)
			}
			handler.ServeHTTP(w, req)
		}))
		defer server.Close()
		conn := startBrokenUpload(t, ctx, server.Listener.Addr().String(), principal, token)
		defer func() { _ = conn.Close() }()
		keys, ids := waitForPartialWrite(t, ctx, service.Pool, root, principal.UserID)
		for _, id := range ids {
			path := fmt.Sprintf("/api/files/%d/download", id)
			fileTestCall(t, handler, fileTestRequest(ctx, principal, token, "GET", path, "", nil), 404)
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("upload handler did not finish after client disconnect")
		}
		assertFileTestCleanup(t, ctx, service.Pool, root, principal.UserID, keys)
	})
	for _, scenario := range []struct {
		name          string
		cancelRequest bool
		flushErr      error
		wantResult    string
	}{
		{name: "open download holds quota until physical deletion", wantResult: "completed"},
		{
			name:          "cancelled download holds quota until the handler exits",
			cancelRequest: true,
			wantResult:    "aborted",
		},
		{
			name:       "download fails flushing buffered response",
			flushErr:   io.ErrClosedPipe,
			wantResult: "aborted",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			content := strings.Repeat("opened before deletion\n", 4096)
			meta := fileTestUpload(t, ctx, handler, principal, token, content)
			var key string
			if err := service.Pool.QueryRow(ctx,
				"SELECT stored_file_name FROM fss.file_metadata WHERE id=$1", meta.ID,
			).Scan(&key); err != nil {
				t.Fatal(err)
			}

			path := fmt.Sprintf("/api/files/%d/download", meta.ID)
			downloadCtx, cancelDownload := context.WithCancel(ctx)
			defer cancelDownload()
			req := fileTestRequest(downloadCtx, principal, token, "GET", path, "", nil)
			rec := httptest.NewRecorder()
			started, release := make(chan int, 1), make(chan struct{})
			done := make(chan struct{})
			var outcome any
			go func() {
				defer func() {
					outcome = recover()
					close(done)
				}()
				handler.ServeHTTP(&blockedDownload{
					ResponseWriter: rec,
					started:        started,
					release:        release,
					ctx:            ctx,
					flushErr:       scenario.flushErr,
				}, req)
			}()
			unblock := sync.OnceFunc(func() { close(release) })
			defer func() {
				unblock()
				<-done
			}()
			select {
			case firstChunk := <-started:
				if firstChunk <= 0 || firstChunk >= len(content) {
					t.Fatal("download must stream multiple chunks from its open descriptor")
				}
			case <-done:
				t.Fatalf("download ended before first write: %d", rec.Code)
			case <-ctx.Done():
				t.Fatal("download did not reach the first write")
			}

			deleteBody := strings.NewReader(fmt.Sprintf("[%d]", meta.ID))
			deleteReq := fileTestRequest(ctx, principal, token, "DELETE", "/api/files", "application/json", deleteBody)
			fileTestCall(t, handler, deleteReq, 200)
			if scenario.cancelRequest {
				cancelDownload()
				timer := time.NewTimer(150 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-done:
					t.Fatalf("download exited while the writer was blocked: %v", outcome)
				case <-ctx.Done():
					t.Fatal("timed out while waiting for cancellation")
				}
			}

			cleanup := func() {
				t.Helper()
				for range 2 {
					if err := service.cleanup(ctx); err != nil {
						t.Fatal(err)
					}
				}
			}
			wantUsage := func(bytes, files int64) {
				t.Helper()
				response := fileTestCall(t, handler, fileTestRequest(ctx, principal, token, "GET", "/api/storage", "", nil), 200)
				var usage storageUsage
				if err := json.Unmarshal(response.Body.Bytes(), &usage); err != nil ||
					usage.UsedBytes != bytes || usage.UsedFiles != files {
					t.Fatalf("storage usage = %s, want %d bytes and %d files: %v", response.Body, bytes, files, err)
				}
			}
			cleanup()
			wantUsage(int64(len(content)), 1)
			if info, err := os.Stat(filepath.Join(root, key, "data")); err != nil || info.Size() != int64(len(content)) {
				t.Fatalf("bytes were removed during active download: %v", err)
			}
			fileTestCall(t, handler, fileTestRequest(ctx, principal, token, "GET", path, "", nil), 404)
			unblock()
			<-done
			if scenario.cancelRequest {
				if outcome != http.ErrAbortHandler || rec.Code != http.StatusOK ||
					rec.Body.Len() == 0 || rec.Body.Len() >= len(content) {
					t.Fatalf("cancelled download: status=%d, bytes=%d, outcome=%v", rec.Code, rec.Body.Len(), outcome)
				}
			} else {
				var wantPanic any
				if scenario.flushErr != nil {
					wantPanic = http.ErrAbortHandler
				}
				if outcome != wantPanic || rec.Code != http.StatusOK || rec.Body.String() != content {
					t.Fatalf("download: status=%d, bytes=%d, outcome=%v", rec.Code, rec.Body.Len(), outcome)
				}
			}

			var results []string
			err := service.Pool.QueryRow(ctx, `SELECT array_agg(result ORDER BY id) FROM fss.audit_events
				WHERE request_id=$1 AND user_id=$2 AND file_id=$3 AND operation='download'`,
				rec.Header().Get("X-Request-ID"), principal.UserID, meta.ID).Scan(&results)
			if err != nil || !slices.Equal(results, []string{"started", scenario.wantResult}) {
				t.Fatalf("download audit: results=%v, want started then %s, err=%v", results, scenario.wantResult, err)
			}
			cleanup()
			wantUsage(0, 0)
			assertFileTestCleanup(t, ctx, service.Pool, root, principal.UserID, []string{key})
		})
	}
	t.Run("cleanup works past a full page with an older failure", func(t *testing.T) {
		checkCleanupProgress(t, service, root, principal)
	})
}

func checkCleanupProgress(t *testing.T, base *Service, root string, principal auth.Principal) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	service, err := New(base.Options)
	if err != nil {
		t.Fatal(err)
	}

	blocker, err := service.reserveObject(ctx, principal, storage.RandomUUID(), "blocked.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Storage.CreateObject(blocker.Key, blocker.Token); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(root, blocker.Key, "unexpected")
	if err := os.WriteFile(extra, []byte("preserved"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Pool.Exec(ctx,
		"UPDATE fss.file_metadata SET state='deleting',disk_stage='owned',reserved_bytes=1 WHERE id=$1",
		blocker.ID,
	); err != nil {
		t.Fatal(err)
	}

	enqueue := func() {
		t.Helper()
		if _, err := service.Pool.Exec(ctx, `INSERT INTO fss.file_metadata
		(owner_id,batch_id,original_file_name,stored_file_name,ownership_token,state,disk_stage)
		SELECT $1,$2,'queued.txt',replace(gen_random_uuid()::text,'-',''),replace(gen_random_uuid()::text,'-',''),'deleting','reserved'
		FROM generate_series(1,101)`, principal.UserID, storage.RandomUUID()); err != nil {
			t.Fatal(err)
		}
	}
	enqueue()
	checkCount := func(want int) {
		t.Helper()
		var count int
		if err := service.Pool.QueryRow(ctx,
			"SELECT count(*) FROM fss.file_metadata WHERE owner_id=$1 AND state='deleting'",
			principal.UserID,
		).Scan(&count); err != nil || count != want {
			t.Fatalf("queued rows=%d, want %d: %v", count, want, err)
		}
	}
	if err := service.cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	checkCount(3)
	enqueue()
	if err := service.cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	checkCount(102)
	if data, err := os.ReadFile(extra); err != nil || string(data) != "preserved" {
		t.Fatalf("ambiguous object changed: %v", err)
	}
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}

	if err := service.cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	checkCount(2)
	var reserved int64
	if err := service.Pool.QueryRow(ctx, "SELECT "+quotaBytes+quotaRows, principal.UserID).Scan(&reserved); err != nil || reserved != 0 {
		t.Fatalf("quota still reserved: %d, %v", reserved, err)
	}
	for range 2 {
		if err := service.cleanup(ctx); err != nil {
			t.Fatal(err)
		}
	}
	assertFileTestCleanup(t, ctx, service.Pool, root, principal.UserID, []string{blocker.Key})
}
