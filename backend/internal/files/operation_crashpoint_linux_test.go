//go:build linux

package files

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"fss/internal/auth"
	"fss/internal/config"
	"fss/internal/storage"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type crashpointMetadataTracer struct{ prefix, signal string }

type pausePublishedResponse struct {
	http.ResponseWriter
	ctx context.Context
}

func (w pausePublishedResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w pausePublishedResponse) WriteHeader(status int) {
	if status == http.StatusOK {
		if _, err := fmt.Fprintln(os.Stdout, "publication committed"); err != nil {
			panic(err)
		}
		<-w.ctx.Done()
		panic(http.ErrAbortHandler)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (tracer crashpointMetadataTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, tracer.prefix) {
		if _, err := fmt.Fprintln(os.Stdout, tracer.signal); err != nil {
			panic(err)
		}
		<-ctx.Done()
	}
	return ctx
}

func (crashpointMetadataTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestFileCrashpointChild(t *testing.T) {
	mode := os.Getenv("FSS_TEST_CRASHPOINT")
	if mode == "" {
		t.Skip("run by file crashpoint integration")
	}
	if !strings.HasPrefix(os.Getenv("FSS_POSTGRES_DB"), "fss_test_") {
		t.Fatal("crashpoint worker requires isolated test database")
	}
	var root string
	if err := json.NewDecoder(os.Stdin).Decode(&root); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	cfg, err := config.Postgres("fss_app")
	if err != nil {
		t.Fatal(err)
	}
	switch mode {
	case "progress":
		cfg.ConnConfig.Tracer = crashpointMetadataTracer{"UPDATE fss.file_metadata SET received_bytes=", "progress commit reached"}
	case "publish":
		cfg.ConnConfig.Tracer = crashpointMetadataTracer{"UPDATE fss.file_metadata SET state='ready'", "publication reached"}
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	store, err := storage.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Bind(ctx, pool); err != nil {
		t.Fatal(err)
	}

	options := Options{
		Pool:    pool,
		Auth:    auth.New(pool),
		Storage: store,
		Policy:  config.DefaultFilePolicy(),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	service, err := New(options)
	if err != nil {
		t.Fatal(err)
	}

	switch mode {
	case "deleted":
		if err := service.cleanup(ctx); err != nil {
			t.Fatal(err)
		}
	case "stream", "progress", "publish", "published":
		handler := fileTestHandler(service)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if mode == "published" && r.Method == http.MethodPatch {
				w = pausePublishedResponse{ResponseWriter: w, ctx: r.Context()}
			}
			handler.ServeHTTP(w, r)
		}))
		defer server.Close()
		if _, err := fmt.Fprintln(os.Stdout, server.Listener.Addr()); err != nil {
			t.Fatal(err)
		}
		<-ctx.Done()
	default:
		t.Fatalf("unknown crashpoint %q", mode)
	}
}

type fileCrashpointChild struct {
	command *exec.Cmd
	output  *bufio.Reader
	stderr  *bytes.Buffer
	done    chan struct{}
	result  error
}

func startFileCrashpointChild(t *testing.T, ctx context.Context, root, mode string) *fileCrashpointChild {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}

	command := exec.CommandContext(ctx, binary, "-test.run=^TestFileCrashpointChild$")
	command.Env = append(os.Environ(), "FSS_TEST_CRASHPOINT="+mode)
	command.Stdin = bytes.NewReader(input)
	stderr := new(bytes.Buffer)
	command.Stderr = stderr
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}

	child := &fileCrashpointChild{
		command: command,
		output:  bufio.NewReader(stdout),
		stderr:  stderr,
		done:    make(chan struct{}),
	}
	go func() {
		child.result = command.Wait()
		close(child.done)
	}()
	t.Cleanup(func() {
		if err := command.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Error(err)
		}
		<-child.done
	})
	return child
}

func (child *fileCrashpointChild) nextLine(t *testing.T, ctx context.Context) string {
	t.Helper()
	line := make(chan string, 1)
	go func() {
		value, _ := child.output.ReadString('\n')
		line <- strings.TrimSpace(value)
	}()
	select {
	case value := <-line:
		if value == "" {
			t.Fatal("crashpoint child closed its output")
		}
		return value
	case <-ctx.Done():
		t.Fatal("timed out waiting for crashpoint child")
		return ""
	}
}

func (child *fileCrashpointChild) kill(t *testing.T, ctx context.Context) {
	t.Helper()
	err := child.command.Process.Kill()
	<-child.done
	var exit *exec.ExitError
	if err != nil || ctx.Err() != nil ||
		!errors.As(child.result, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected SIGKILL at crashpoint: kill=%v, child=%v, stderr=%s", err, child.result, child.stderr)
	}
}

func openFileCrashpointStore(t *testing.T, ctx context.Context, options Options, root string) *Service {
	t.Helper()

	store, err := storage.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Bind(ctx, options.Pool); err != nil {
		t.Fatal(err)
	}
	options.Storage = store
	service, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func crashpointCreate(t *testing.T, ctx context.Context, addr string, principal auth.Principal, token, name string, size int) Upload {
	t.Helper()
	body, err := json.Marshal(map[string]any{"fileName": name, "fileSize": size, "fingerprint": fileTestFingerprint})
	if err != nil {
		t.Fatal(err)
	}
	req := fileTestRequest(ctx, principal, token, "POST", "http://"+addr+"/api/uploads", "application/json", bytes.NewReader(body))
	req.RequestURI = ""
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	var upload Upload
	if err := json.NewDecoder(response.Body).Decode(&upload); err != nil || response.StatusCode != http.StatusCreated {
		t.Fatalf("create upload through crashpoint child: %d %v", response.StatusCode, err)
	}
	return upload
}

func crashpointAppend(t *testing.T, ctx context.Context, addr string, principal auth.Principal, token string, id int64, content string) net.Conn {
	t.Helper()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := fileTestAppendRequest(ctx, principal, token, id, 0, strings.NewReader(content)).Write(conn); err != nil {
		t.Fatal(err)
	}
	return conn
}

func checkFileCrashpoints(t *testing.T, options Options, root string, principal auth.Principal, token string) {
	t.Helper()
	run := func(name string, operate func(*testing.T, context.Context) ([]string, []int64)) {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			keys, ids := operate(t, ctx)
			service := openFileCrashpointStore(t, ctx, options, root)
			if err := service.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			assertFileTestCleanup(t, ctx, service.Pool, root, principal.UserID, keys)
			handler := fileTestHandler(service)
			rec := fileTestCall(t, handler, fileTestRequest(ctx, principal, token, "GET", "/api/files", "", nil), 200)
			if strings.TrimSpace(rec.Body.String()) != `{"items":[]}` {
				t.Fatalf("unexpected files after restart: %s", rec.Body)
			}
			for _, id := range ids {
				path := fmt.Sprintf("/api/files/%d/download", id)
				fileTestCall(t, handler, fileTestRequest(ctx, principal, token, "GET", path, "", nil), 404)
			}
		})
	}
	resume := func(name, mode string, content string, interrupt func(*testing.T, context.Context, *fileCrashpointChild, string, Upload)) {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			child := startFileCrashpointChild(t, ctx, root, mode)
			addr := child.nextLine(t, ctx)
			upload := crashpointCreate(t, ctx, addr, principal, token, mode+".bin", len(content))
			interrupt(t, ctx, child, addr, upload)
			child.kill(t, ctx)

			service := openFileCrashpointStore(t, ctx, options, root)
			if err := service.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			handler := fileTestHandler(service)
			received := fileTestReceived(t, ctx, service.Pool, root, upload.ID)
			key := fileTestStoredKey(t, ctx, service.Pool, upload.ID)
			path := fmt.Sprintf("/api/files/%d/download", upload.ID)
			fileTestCall(t, handler, fileTestRequest(ctx, principal, token, "GET", path, "", nil), 404)
			done := fileTestAppend(t, ctx, handler, principal, token, upload.ID, received, content[received:], http.StatusOK)
			if done.File == nil {
				t.Fatal("resumed upload was not published")
			}
			download := fileTestCall(t, handler, fileTestRequest(ctx, principal, token, "GET", path, "", nil), 200)
			if download.Body.String() != content {
				t.Fatal("resumed bytes differ after restart")
			}
			deleteBody := strings.NewReader(fmt.Sprintf("[%d]", upload.ID))
			fileTestCall(t, handler, fileTestRequest(ctx, principal, token, "DELETE", "/api/files", "application/json", deleteBody), 200)
			for range 2 {
				if err := service.cleanup(ctx); err != nil {
					t.Fatal(err)
				}
			}
			assertFileTestCleanup(t, ctx, service.Pool, root, principal.UserID, []string{key})
		})
	}
	resume("SIGKILL with a part still streaming", "stream", strings.Repeat("a", 2<<20),
		func(t *testing.T, ctx context.Context, _ *fileCrashpointChild, addr string, upload Upload) {
			conn := startBrokenUpload(t, ctx, addr, principal, token, upload.ID)
			defer func() { _ = conn.Close() }()
			waitForPartialWrite(t, ctx, root, fileTestStoredKey(t, ctx, options.Pool, upload.ID))
		})
	resume("SIGKILL after fsync before progress commit", "progress", "original synced bytes\n",
		func(t *testing.T, ctx context.Context, child *fileCrashpointChild, addr string, upload Upload) {
			crashpointAppend(t, ctx, addr, principal, token, upload.ID, "original synced bytes\n")
			if line := child.nextLine(t, ctx); line != "progress commit reached" {
				t.Fatalf("unexpected progress signal: %q", line)
			}
			key := fileTestStoredKey(t, ctx, options.Pool, upload.ID)
			if data, err := os.ReadFile(filepath.Join(root, key, "data")); err != nil || string(data) != "original synced bytes\n" {
				t.Fatalf("synced bytes differ: %v", err)
			}
		})
	resume("SIGKILL after progress commit before publication", "publish", "complete but unpublished\n",
		func(t *testing.T, ctx context.Context, child *fileCrashpointChild, addr string, upload Upload) {
			crashpointAppend(t, ctx, addr, principal, token, upload.ID, "complete but unpublished\n")
			if line := child.nextLine(t, ctx); line != "publication reached" {
				t.Fatalf("unexpected publication signal: %q", line)
			}
			var received int64
			if err := options.Pool.QueryRow(ctx, "SELECT received_bytes FROM fss.file_metadata WHERE id=$1 AND state='pending'",
				upload.ID).Scan(&received); err != nil || received != int64(len("complete but unpublished\n")) {
				t.Fatalf("expected committed progress before publication: %d %v", received, err)
			}
		})
	run("SIGKILL after unlink before quota release", func(t *testing.T, ctx context.Context) ([]string, []int64) {
		service := openFileCrashpointStore(t, ctx, options, root)
		handler := fileTestHandler(service)
		const content = "removed by the production cleanup path\n"
		meta := fileTestUpload(t, ctx, handler, principal, token, content)
		deleteBody := strings.NewReader(fmt.Sprintf("[%d]", meta.ID))
		deleteReq := fileTestRequest(ctx, principal, token, "DELETE", "/api/files", "application/json", deleteBody)
		fileTestCall(t, handler, deleteReq, 200)
		if err := service.Storage.Close(); err != nil {
			t.Fatal(err)
		}

		tx, err := options.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		var obj object
		var holderPID int32
		var reserved int64
		err = tx.QueryRow(ctx, `SELECT stored_file_name,ownership_token,reserved_bytes,pg_backend_pid()
			FROM fss.file_metadata WHERE id=$1 AND state='deleting' AND disk_stage='owned' FOR UPDATE`,
			meta.ID).Scan(&obj.Key, &obj.Token, &reserved, &holderPID)
		if err != nil || reserved != int64(len(content)) {
			t.Fatalf("expected logical deletion with full reservation: %d, %v", reserved, err)
		}

		child := startFileCrashpointChild(t, ctx, root, "deleted")
		fileTestWait(t, ctx, "cleanup blocked on quota release", func() (bool, error) {
			var blocked bool
			err := options.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity
				WHERE datname=current_database() AND $1::integer=ANY(pg_blocking_pids(pid)))`, holderPID).Scan(&blocked)
			return blocked, err
		})
		if _, err := os.Stat(filepath.Join(root, obj.Key, "data")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("actual data unlink did not happen: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, obj.Key, ".owner-"+obj.Token)); err != nil {
			t.Fatalf("ownership marker removed before quota release: %v", err)
		}
		child.kill(t, ctx)
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		return []string{obj.Key}, []int64{meta.ID}
	})
	t.Run("cleanup finishes when an earlier quota release commits", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		old := openFileCrashpointStore(t, ctx, options, root)
		handler := fileTestHandler(old)
		meta := fileTestUpload(t, ctx, handler, principal, token, "bytes removed before quota release\n")
		deleteBody := strings.NewReader(fmt.Sprintf("[%d]", meta.ID))
		fileTestCall(t, handler, fileTestRequest(ctx, principal, token, "DELETE", "/api/files", "application/json", deleteBody), 200)

		var key, ownership string
		if err := options.Pool.QueryRow(ctx, `SELECT stored_file_name,ownership_token FROM fss.file_metadata
			WHERE id=$1 AND state='deleting' AND disk_stage='owned'`, meta.ID).Scan(&key, &ownership); err != nil {
			t.Fatal(err)
		}
		if err := old.Storage.RemoveData(key, ownership, false); err != nil {
			t.Fatal(err)
		}
		if err := old.Storage.Close(); err != nil {
			t.Fatal(err)
		}
		tx, err := options.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		var holderPID int32
		if err := tx.QueryRow(ctx, `UPDATE fss.file_metadata SET disk_stage='bytes_removed',reserved_bytes=0
			WHERE id=$1 AND state='deleting' AND disk_stage='owned' RETURNING pg_backend_pid()`, meta.ID).Scan(&holderPID); err != nil {
			t.Fatal(err)
		}

		restarted := openFileCrashpointStore(t, ctx, options, root)
		done := make(chan struct{})
		var cleanupErr error
		go func() {
			defer close(done)
			cleanupErr = restarted.cleanup(ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()
		fileTestWait(t, ctx, "new cleanup waiting for earlier quota release", func() (bool, error) {
			var blocked bool
			err := options.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity
				WHERE datname=current_database() AND $1::integer=ANY(pg_blocking_pids(pid))
				AND query LIKE 'UPDATE fss.file_metadata SET disk_stage=%')`, holderPID).Scan(&blocked)
			return blocked, err
		})
		if _, err := os.Lstat(filepath.Join(root, key, ".owner-"+ownership)); err != nil {
			t.Fatalf("ownership marker removed before quota release: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		<-done
		if cleanupErr != nil {
			t.Fatal(cleanupErr)
		}
		assertFileTestCleanup(t, ctx, restarted.Pool, root, principal.UserID, []string{key})
	})
	t.Run("SIGKILL after publication before HTTP response", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		child := startFileCrashpointChild(t, ctx, root, "published")
		addr := child.nextLine(t, ctx)

		const content = "published bytes survive a lost HTTP response\n"
		upload := crashpointCreate(t, ctx, addr, principal, token, "published.txt", len(content))
		crashpointAppend(t, ctx, addr, principal, token, upload.ID, content)
		if line := child.nextLine(t, ctx); line != "publication committed" {
			t.Fatalf("unexpected publication signal: %q", line)
		}
		child.kill(t, ctx)
		service := openFileCrashpointStore(t, ctx, options, root)
		if err := service.Recover(ctx); err != nil {
			t.Fatal(err)
		}
		defer service.Close()

		var id, size, reserved int64
		var key string
		err := options.Pool.QueryRow(ctx, `SELECT id,stored_file_name,file_size,reserved_bytes FROM fss.file_metadata
			WHERE owner_id=$1 AND state='ready'`, principal.UserID).Scan(&id, &key, &size, &reserved)
		if err != nil || id != upload.ID || size != int64(len(content)) || reserved != size {
			t.Fatalf("published metadata changed after restart: %v", err)
		}
		handler := fileTestHandler(service)
		status := fileTestCall(t, handler, fileTestRequest(ctx, principal, token, "GET", fmt.Sprintf("/api/uploads/%d", id), "", nil), 200)
		var state Upload
		if err := json.Unmarshal(status.Body.Bytes(), &state); err != nil || state.File == nil || state.ReceivedBytes != size {
			t.Fatalf("lost response must be recoverable through the upload state: %s (%v)", status.Body, err)
		}
		path := fmt.Sprintf("/api/files/%d/download", id)
		response := fileTestCall(t, handler, fileTestRequest(ctx, principal, token, "GET", path, "", nil), 200)
		if response.Body.String() != content {
			t.Fatal("published bytes changed after restart")
		}
		deleteBody := strings.NewReader(fmt.Sprintf("[%d]", id))
		deleteReq := fileTestRequest(ctx, principal, token, "DELETE", "/api/files", "application/json", deleteBody)
		fileTestCall(t, handler, deleteReq, 200)
		if err := service.cleanup(ctx); err != nil {
			t.Fatal(err)
		}
		assertFileTestCleanup(t, ctx, service.Pool, root, principal.UserID, []string{key})
	})
}
