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

type crashpointMetadataTracer struct{}

type pauseCreatedResponse struct {
	http.ResponseWriter
	ctx context.Context
}

func (w pauseCreatedResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w pauseCreatedResponse) WriteHeader(status int) {
	if status == http.StatusCreated {
		if _, err := fmt.Fprintln(os.Stdout, "publication committed"); err != nil {
			panic(err)
		}
		<-w.ctx.Done()
		panic(http.ErrAbortHandler)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (crashpointMetadataTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "UPDATE fss.file_metadata SET file_size=") {
		if _, err := fmt.Fprintln(os.Stdout, "metadata finalization reached"); err != nil {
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
	if mode == "synced" {
		cfg.ConnConfig.Tracer = crashpointMetadataTracer{}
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
	case "stream", "synced", "published":
		handler := fileTestHandler(service)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if mode == "published" {
				w = pauseCreatedResponse{ResponseWriter: w, ctx: r.Context()}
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
			if strings.TrimSpace(rec.Body.String()) != "[]" {
				t.Fatalf("unexpected files after restart: %s", rec.Body)
			}
			for _, id := range ids {
				path := fmt.Sprintf("/api/files/%d/download", id)
				fileTestCall(t, handler, fileTestRequest(ctx, principal, token, "GET", path, "", nil), 404)
			}
		})
	}
	run("SIGKILL with multipart still streaming", func(t *testing.T, ctx context.Context) ([]string, []int64) {
		child := startFileCrashpointChild(t, ctx, root, "stream")
		addr := child.nextLine(t, ctx)
		conn := startBrokenUpload(t, ctx, addr, principal, token)
		defer func() { _ = conn.Close() }()

		keys, ids := waitForPartialWrite(t, ctx, options.Pool, root, principal.UserID)
		child.kill(t, ctx)
		return keys, ids
	})
	run("SIGKILL after fsync before metadata finalization", func(t *testing.T, ctx context.Context) ([]string, []int64) {
		child := startFileCrashpointChild(t, ctx, root, "synced")
		addr := child.nextLine(t, ctx)
		dialer := net.Dialer{}
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		deadline, _ := ctx.Deadline()
		if err := conn.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}

		const content = "original synced bytes\n"
		body, typ := fileTestMultipart(t, true, content)
		req := fileTestRequest(ctx, principal, token, "POST", "/api/files", typ, body)
		if err := req.Write(conn); err != nil {
			t.Fatal(err)
		}
		if line := child.nextLine(t, ctx); line != "metadata finalization reached" {
			t.Fatalf("unexpected finalization signal: %q", line)
		}

		var key string
		var id, reserved int64
		err = options.Pool.QueryRow(ctx, `SELECT stored_file_name,id,reserved_bytes FROM fss.file_metadata
			WHERE owner_id=$1 AND state='pending' AND disk_stage='owned' AND file_size IS NULL`,
			principal.UserID,
		).Scan(&key, &id, &reserved)
		if err != nil || reserved != int64(len(content)) {
			t.Fatalf("expected reservation before finalization: %d, %v", reserved, err)
		}
		if data, err := os.ReadFile(filepath.Join(root, key, "data")); err != nil || string(data) != content {
			t.Fatalf("synced original bytes differ: %v", err)
		}
		child.kill(t, ctx)
		return []string{key}, []int64{id}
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
		var dialer net.Dialer
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		deadline, _ := ctx.Deadline()
		if err = conn.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}

		const content = "published bytes survive a lost HTTP response\n"
		body, typ := fileTestMultipart(t, true, content)
		req := fileTestRequest(ctx, principal, token, "POST", "/api/files", typ, body)
		if err := req.Write(conn); err != nil {
			t.Fatal(err)
		}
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
		err = options.Pool.QueryRow(ctx, `SELECT id,stored_file_name,file_size,reserved_bytes FROM fss.file_metadata
			WHERE owner_id=$1 AND state='ready'`, principal.UserID).Scan(&id, &key, &size, &reserved)
		if err != nil || size != int64(len(content)) || reserved != size {
			t.Fatalf("published metadata changed after restart: %v", err)
		}
		handler := fileTestHandler(service)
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
