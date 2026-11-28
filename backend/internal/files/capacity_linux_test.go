//go:build linux

package files

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fss/internal/auth"
	"fss/internal/config"
	"fss/internal/storage"

	"golang.org/x/sys/unix"
)

func TestCapacityIntegration(t *testing.T) {
	kind := os.Getenv("FSS_TEST_CAPACITY_KIND")
	if kind == "" {
		t.Skip("requires a disposable PostgreSQL database and a dedicated capacity test tmpfs")
	}
	root := capacityTestVolume(t, kind)
	certs := os.Getenv("FSS_TEST_DB_CERT_DIR")
	database := os.Getenv("FSS_TEST_DATABASE")
	if certs == "" || !strings.HasPrefix(database, "fss_test_capacity_"+kind+"_") {
		t.Fatal("requires TLS test credentials and a fresh capacity test database")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	_, operator, pool := testFileDatabase(t, ctx, certs, database)
	blocklist := filepath.Join(t.TempDir(), "blocked.txt")
	if err := os.WriteFile(blocklist, []byte("insecure test password\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const login, password = "capacity-owner", "distinct capacity test password 42!"
	if err := auth.ManageAccount(ctx, operator, "create", login, "fixture", []byte(password), blocklist); err != nil {
		t.Fatal(err)
	}
	accounts := auth.New(pool)
	principal, token, err := accounts.Login(ctx, login, password, "", netip.MustParseAddr("127.0.0.1"), storage.RandomKey())
	if err != nil {
		t.Fatal(err)
	}

	store, err := storage.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err = store.Bind(ctx, pool); err != nil {
		t.Fatal(err)
	}

	service, err := New(Options{
		Pool:    pool,
		Auth:    accounts,
		Storage: store,
		Policy:  config.DefaultFilePolicy(),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = service.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	const existing = "published fixture bytes\n"
	key, ownership := storage.RandomKey(), storage.RandomKey()
	if err = store.CreateObject(key, ownership); err != nil {
		t.Fatal(err)
	}
	f, err := store.CreateData(key, ownership)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := f.WriteString(existing)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		t.Fatal(err)
	}

	var id int64
	digest := sha256.Sum256([]byte(existing))
	if err = pool.QueryRow(ctx, `INSERT INTO fss.file_metadata (owner_id,batch_id,original_file_name,stored_file_name,
		ownership_token,state,disk_stage,reserved_bytes,file_size,mime_type,upload_date,sha256,antivirus_status)
		VALUES ($1,$2,'existing.txt',$3,$4,'ready','owned',$5,$5,'text/plain',now(),$6,'not_scanned') RETURNING id`,
		principal.UserID, storage.RandomUUID(), key, ownership, len(existing), digest[:]).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if kind == "inode" {
		consumeCapacityInodes(t, root)
	}

	handler := fileTestHandler(service)
	call := func(method, path, contentType string, body io.Reader, status int) []byte {
		req := fileTestRequest(ctx, principal, token, method, path, contentType, body)
		return fileTestCall(t, handler, req, status).Body.Bytes()
	}

	body := strings.NewReader(`{"fileName":"valid.txt","fileSize":18,"fingerprint":"` + fileTestFingerprint + `"}`)
	response := call(http.MethodPost, "/api/uploads", "application/json", body, http.StatusServiceUnavailable)
	var problem struct{ Code string }
	if err := json.Unmarshal(response, &problem); err != nil || problem.Code != "storage_unavailable" {
		t.Fatalf("upload error: %s (%v)", response, err)
	}

	var list FilePage
	response = call(http.MethodGet, "/api/files", "", nil, http.StatusOK)
	if err := json.Unmarshal(response, &list); err != nil || len(list.Items) != 1 || list.Items[0].ID != id {
		t.Fatalf("rejected upload changed the file list: %s (%v)", response, err)
	}

	checkQuota := func(wantRows, wantBytes int64) {
		t.Helper()
		var rows, nonReady, reserved int64
		err := pool.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE state <> 'ready'),COALESCE(sum(reserved_bytes),0)
			FROM fss.file_metadata WHERE owner_id=$1`, principal.UserID).Scan(&rows, &nonReady, &reserved)
		if err != nil || rows != wantRows || nonReady != 0 || reserved != wantBytes {
			t.Fatalf("file rows=%d, non-ready=%d, reserved bytes=%d: %v", rows, nonReady, reserved, err)
		}
	}
	checkQuota(1, int64(len(existing)))
	download := fmt.Sprintf("/api/files/%d/download", id)
	if got := call(http.MethodGet, download, "", nil, http.StatusOK); string(got) != existing {
		t.Fatalf("downloaded content changed: %q", got)
	}

	deleteBody := strings.NewReader(fmt.Sprintf("[%d]", id))
	response = call(http.MethodDelete, "/api/files", "application/json", deleteBody, http.StatusOK)
	var deletion DeleteResult
	if err := json.Unmarshal(response, &deletion); err != nil ||
		len(deletion.DeletedIDs) != 1 || deletion.DeletedIDs[0] != id || len(deletion.Errors) != 0 {
		t.Fatalf("existing file was not deleted: %s (%v)", response, err)
	}
	call(http.MethodGet, download, "", nil, http.StatusNotFound)
	for range 2 {
		if err = service.cleanup(ctx); err != nil {
			t.Fatal(err)
		}
	}
	checkQuota(0, 0)
	if _, err = os.Stat(filepath.Join(root, key)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted object directory still exists: %v", err)
	}

	call(http.MethodDelete, "/api/session", "", nil, http.StatusNoContent)
	call(http.MethodGet, "/api/session", "", nil, http.StatusNoContent)
}

func capacityTestVolume(t *testing.T, kind string) string {
	t.Helper()
	if kind != "byte" && kind != "inode" {
		t.Fatalf("unsupported capacity test kind: %q", kind)
	}
	mount := filepath.Clean(os.Getenv("FSS_TEST_" + strings.ToUpper(kind) + "_VOLUME"))
	if !filepath.IsAbs(mount) {
		t.Fatal("capacity test volume requires an absolute mount path")
	}

	var fs unix.Statfs_t
	var current, parent unix.Stat_t
	if err := errors.Join(
		unix.Statfs(mount, &fs),
		unix.Stat(mount, &current),
		unix.Stat(filepath.Dir(mount), &parent),
	); err != nil {
		t.Fatal(err)
	}
	if fs.Type != unix.TMPFS_MAGIC || current.Dev == parent.Dev {
		t.Fatal("capacity test requires its own tmpfs mount")
	}
	if kind == "byte" && uint64(fs.Bsize)*fs.Blocks != 256<<10 {
		t.Fatal("byte capacity test requires a 256 KiB tmpfs")
	}
	if kind == "inode" && (uint64(fs.Bsize)*fs.Blocks != 2<<30 || fs.Files != 64) {
		t.Fatal("inode capacity test requires a 2 GiB tmpfs with 64 inodes")
	}

	root, err := os.MkdirTemp(mount, "fss-http-capacity-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	return root
}

func consumeCapacityInodes(t *testing.T, root string) {
	t.Helper()
	filler, err := os.MkdirTemp(filepath.Dir(root), "fss-inode-fill-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(filler); err != nil {
			t.Error(err)
		}
	})

	var fs unix.Statfs_t
	if err := unix.Statfs(filler, &fs); err != nil {
		t.Fatal(err)
	}
	const available = 30
	if fs.Ffree <= available || fs.Ffree > 64 || uint64(fs.Bsize)*fs.Bavail <= (1<<30)+8192 {
		t.Fatal("inode capacity test requires unconsumed inodes and enough free bytes")
	}
	for i := range fs.Ffree - available {
		if err := os.WriteFile(filepath.Join(filler, fmt.Sprint(i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
}
