//go:build linux

package files

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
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

	"github.com/jackc/pgx/v5/pgxpool"
)

const recoveryBytes = "durable fixture bytes\n"

var recoveryStages = []string{
	"reserved", "marked", "unmarked", "foreign", "expired", "owned", "partial",
	"progressed", "ready", "deleting", "bytes_removed", "marker_removed",
}

var resumableStages = map[string]bool{"owned": true, "partial": true, "progressed": true}

type recoveryRequest struct{ Root, SessionToken string }

func prepareRecoveryFixtures() error {
	var input recoveryRequest
	if err := json.NewDecoder(os.Stdin).Decode(&input); err != nil {
		return err
	}
	if !strings.HasPrefix(os.Getenv("FSS_POSTGRES_DB"), "fss_test_") {
		return errors.New("recovery fixtures require isolated test database")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cfg, err := config.Postgres("fss_app")
	if err != nil {
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()

	store, err := storage.Open(input.Root)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	if err := store.Bind(ctx, pool); err != nil {
		return err
	}

	accounts := auth.New(pool)
	principal, err := accounts.Authenticate(ctx, input.SessionToken)
	if err != nil {
		return err
	}
	service, err := New(Options{
		Pool:    pool,
		Auth:    accounts,
		Storage: store,
		Policy:  config.DefaultFilePolicy(),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		return err
	}

	fixtures := map[string]object{}

	for _, stage := range recoveryStages {
		fixture, err := createRecoveryFixture(ctx, service, principal, input.Root, stage)
		if err != nil {
			return fmt.Errorf("prepare %s: %w", stage, err)
		}
		fixtures[stage] = fixture
	}
	if err := json.NewEncoder(os.Stdout).Encode(fixtures); err != nil {
		return err
	}
	return syscall.Kill(os.Getpid(), syscall.SIGKILL)
}

func createRecoveryFixture(ctx context.Context, service *Service, principal auth.Principal, root, stage string) (object, error) {
	size := int64(len(recoveryBytes))
	upload, err := service.reserveUpload(ctx, principal, storage.RandomUUID(), uploadRequest{
		FileName: stage + ".txt", FileSize: &size, Fingerprint: fileTestFingerprint,
	})
	fixture := upload.object
	if err != nil {
		return fixture, err
	}
	switch stage {
	case "reserved":
		return fixture, nil
	case "marked":
		return fixture, service.Storage.CreateObject(fixture.Key, fixture.Token)
	case "unmarked":
		return fixture, os.Mkdir(filepath.Join(root, fixture.Key), 0700)
	case "foreign":
		otherToken := storage.RandomKey()
		if err := service.Storage.CreateObject(fixture.Key, otherToken); err != nil {
			return fixture, err
		}
		return fixture, os.WriteFile(filepath.Join(root, fixture.Key, "data"), []byte("foreign canary"), 0600)
	}
	if err := service.prepareObject(ctx, principal, fixture); err != nil {
		return fixture, err
	}
	fixture.Stage = "owned"
	switch stage {
	case "owned":
		return fixture, nil
	case "expired":
		_, err := service.Pool.Exec(ctx,
			"UPDATE fss.file_metadata SET upload_expires_at=statement_timestamp()-interval '1 second' WHERE id=$1", fixture.ID)
		return fixture, err
	}

	f, err := service.Storage.OpenData(fixture.Key, fixture.Token)
	if err != nil {
		return fixture, err
	}
	content := recoveryBytes
	if stage == "partial" {
		content = recoveryBytes[:len(recoveryBytes)/2]
	}
	_, err = io.WriteString(f, content)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil || stage == "partial" {
		return fixture, err
	}
	h, err := restoreHash(upload.HashState)
	if err != nil {
		return fixture, err
	}
	h.Write([]byte(recoveryBytes))
	if err := service.commitProgress(ctx, &upload, size, h); err != nil || stage == "progressed" {
		return fixture, err
	}
	if _, err := service.publishUpload(ctx, principal, upload); err != nil || stage == "ready" {
		return fixture, err
	}
	if _, err := service.Pool.Exec(ctx,
		"UPDATE fss.file_metadata SET state='deleting' WHERE id=$1", fixture.ID,
	); err != nil || stage == "deleting" {
		return fixture, err
	}
	if err := service.Storage.RemoveData(fixture.Key, fixture.Token, false); err != nil {
		return fixture, err
	}
	if _, err = service.Pool.Exec(ctx,
		"UPDATE fss.file_metadata SET disk_stage='bytes_removed',reserved_bytes=0 WHERE id=$1", fixture.ID,
	); err != nil || stage == "bytes_removed" {
		return fixture, err
	}
	if err := os.Remove(filepath.Join(root, fixture.Key, ".owner-"+fixture.Token)); err != nil {
		return fixture, err
	}
	dir, err := os.Open(filepath.Join(root, fixture.Key))
	if err != nil {
		return fixture, err
	}
	return fixture, errors.Join(dir.Sync(), dir.Close())
}

func checkCrashRecovery(t *testing.T, options Options, root, sessionToken string, owner int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(recoveryRequest{Root: root, SessionToken: sessionToken})
	if err != nil {
		t.Fatal(err)
	}

	command := exec.CommandContext(ctx, binary, "prepare-recovery-fixtures")
	command.Stdin = bytes.NewReader(input)
	out, err := command.Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL || ctx.Err() != nil {
		if exit != nil {
			t.Fatalf("expected completed fixtures and SIGKILL: %v (%s)", err, exit.Stderr)
		}
		t.Fatalf("expected completed fixtures and SIGKILL: %v", err)
	}
	var fixtures map[string]object
	if err := json.Unmarshal(out, &fixtures); err != nil || len(fixtures) != len(recoveryStages) {
		t.Fatalf("incomplete crash manifest: %v", err)
	}

	store, err := storage.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Bind(ctx, options.Pool); err != nil {
		t.Fatal(err)
	}
	options.Storage = store
	service, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if err := service.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var count, reserved int64
	if err := options.Pool.QueryRow(ctx, `SELECT count(*),COALESCE(sum(reserved_bytes),0)
		FROM fss.file_metadata WHERE owner_id=$1`, owner).Scan(&count, &reserved); err != nil {
		t.Fatal(err)
	}
	survivors := int64(1 + len(resumableStages))
	if count != survivors || reserved != survivors*int64(len(recoveryBytes)) {
		t.Fatalf("abandoned rows or quota survived: count=%d reserve=%d", count, reserved)
	}

	for _, stage := range recoveryStages {
		fixture, exists := fixtures[stage]
		if !exists || fixture.Owner != owner {
			t.Fatalf("missing fixture for %s", stage)
		}
		dir := filepath.Join(root, fixture.Key)
		switch stage {
		case "ready":
			var state string
			err := options.Pool.QueryRow(ctx, "SELECT state FROM fss.file_metadata WHERE id=$1", fixture.ID).Scan(&state)
			if err != nil || state != "ready" {
				t.Fatalf("published row was lost: %v", err)
			}
			file, err := store.Read(fixture.Key, fixture.Token)
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(file)
			if err = errors.Join(err, file.Close()); err != nil || string(data) != recoveryBytes {
				t.Fatalf("published bytes changed: %v", err)
			}
		case "owned", "partial", "progressed":
			if _, err := os.Lstat(filepath.Join(dir, "data")); err != nil {
				t.Fatalf("resumable %s upload lost its bytes: %v", stage, err)
			}
		case "unmarked":
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Fatalf("unmarked directory changed: %v", err)
			}
		case "foreign":
			if data, err := os.ReadFile(filepath.Join(dir, "data")); err != nil || string(data) != "foreign canary" {
				t.Fatalf("foreign data changed: %v", err)
			}
		default:
			if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s bytes or marker survived: %v", stage, err)
			}
		}
	}

	principal, err := service.Auth.Authenticate(ctx, sessionToken)
	if err != nil {
		t.Fatal(err)
	}
	handler := fileTestHandler(service)
	for stage := range resumableStages {
		fixture := fixtures[stage]
		received := fileTestReceived(t, ctx, options.Pool, root, fixture.ID)
		finished := fileTestAppend(t, ctx, handler, principal, sessionToken, fixture.ID, received, recoveryBytes[received:], 200)
		if finished.File == nil {
			t.Fatalf("%s upload was not published after resumption", stage)
		}
		path := fmt.Sprintf("/api/files/%d/download", fixture.ID)
		download := fileTestCall(t, handler, fileTestRequest(ctx, principal, sessionToken, "GET", path, "", nil), 200)
		if download.Body.String() != recoveryBytes {
			t.Fatalf("%s upload bytes differ after resumption", stage)
		}
	}
}

func checkPublicationFence(t *testing.T, service *Service, principal auth.Principal) {
	t.Helper()
	for _, commit := range []bool{true, false} {
		name := "rollback"
		if commit {
			name = "commit"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			tx, err := service.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			var holderPID int32
			err = tx.QueryRow(ctx, "SELECT pg_backend_pid() FROM fss.users WHERE id=$1 FOR UPDATE", principal.UserID).
				Scan(&holderPID)
			if err != nil {
				t.Fatal(err)
			}

			batch := storage.RandomUUID()
			if err := audit(ctx, tx, principal, "fence-fixture", "upload", "published", batch, nil); err != nil {
				t.Fatal(err)
			}

			type result struct {
				published bool
				err       error
			}
			outcome := make(chan result, 1)
			go func() {
				published, err := service.publicationOutcome(principal.UserID, batch)
				outcome <- result{published, err}
			}()

			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for {
				var blocked bool
				err := service.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity
					WHERE datname=current_database() AND $1::integer=ANY(pg_blocking_pids(pid)))`, holderPID).Scan(&blocked)
				if err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case got := <-outcome:
					t.Fatalf("publication checked without waiting on original transaction: %+v", got)
				case <-ticker.C:
				case <-ctx.Done():
					t.Fatal("publication fence did not start waiting")
				}
			}
			if commit {
				err = tx.Commit(ctx)
			} else {
				err = tx.Rollback(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-outcome:
				if got.err != nil || got.published != commit {
					t.Fatalf("publication after %s: %+v", name, got)
				}
			case <-ctx.Done():
				t.Fatal("publication fence did not resume")
			}
		})
	}
}
