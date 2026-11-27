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
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fss/internal/auth"
	"fss/internal/config"
	"fss/internal/httpapi"
	"fss/internal/storage"
	"fss/internal/testfault"
	"fss/migrations"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "prepare-recovery-fixtures" {
		if err := prepareRecoveryFixtures(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(2)
	}
	os.Exit(m.Run())
}

func testPool(t *testing.T, role, dir string) *pgxpool.Pool {
	t.Helper()
	t.Setenv("FSS_POSTGRES_USER", role)
	t.Setenv("FSS_POSTGRES_HOST", "db")
	t.Setenv("FSS_POSTGRES_PORT", "5432")
	t.Setenv("FSS_POSTGRES_CA_FILE", filepath.Join(dir, "ca.crt"))
	t.Setenv("FSS_POSTGRES_CERT_FILE", filepath.Join(dir, "client.crt"))
	t.Setenv("FSS_POSTGRES_KEY_FILE", filepath.Join(dir, "client.key"))
	cfg, err := config.Postgres(role)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func testFileDatabase(t *testing.T, ctx context.Context, certs, database string) (migrator, operator, app *pgxpool.Pool) {
	t.Helper()
	t.Setenv("FSS_POSTGRES_DB", database)
	migrator = testPool(t, "fss_migrator", filepath.Join(certs, "migrator"))
	db := stdlib.OpenDB(*migrator.Config().ConnConfig)
	defer func() { _ = db.Close() }()
	if err := migrations.Up(ctx, db); err != nil {
		t.Fatal(err)
	}
	operator = testPool(t, "fss_operator", filepath.Join(certs, "operator"))
	app = testPool(t, "fss_app", filepath.Join(certs, "app-db"))
	return migrator, operator, app
}

type fileBodyReaderFunc func([]byte) (int, error)

func (read fileBodyReaderFunc) Read(p []byte) (int, error) { return read(p) }

func TestFileLifecycleIntegration(t *testing.T) {
	certs := os.Getenv("FSS_TEST_DB_CERT_DIR")
	database := os.Getenv("FSS_TEST_DATABASE")
	if certs == "" || database == "" {
		t.Skip("requires fresh isolated Linux PostgreSQL with TLS test certificates")
	}
	if !strings.HasPrefix(database, "fss_test_") {
		t.Fatal("test database must start with fss_test_")
	}

	ctx := context.Background()
	migrationPool, operator, pool := testFileDatabase(t, ctx, certs, database)
	blocklist := filepath.Join(t.TempDir(), "blocked.txt")
	if err := os.WriteFile(blocklist, []byte("insecure password for tests\n"), 0600); err != nil {
		t.Fatal(err)
	}

	accounts := auth.New(pool)
	secret := []byte("distinct integration password 42!")
	type identity struct {
		p     auth.Principal
		token string
	}
	create := func(name string) identity {
		t.Helper()
		if err := auth.ManageAccount(ctx, operator, "create", name, "fixture", secret, blocklist); err != nil {
			t.Fatal(err)
		}
		p, token, err := accounts.Login(ctx, name, string(secret), "", netip.MustParseAddr("127.0.0.1"), storage.RandomKey())
		if err != nil {
			t.Fatal(err)
		}
		return identity{p, token}
	}

	alice, bob := create("filealice"), create("filebob")
	root := t.TempDir()
	store, err := storage.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if store != nil {
			if err := store.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	if err = store.Bind(ctx, pool); err != nil {
		t.Fatal(err)
	}

	policy := config.DefaultFilePolicy()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	service, err := New(Options{
		Pool:    pool,
		Auth:    accounts,
		Storage: store,
		Policy:  policy,
		Logger:  logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = service.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	handler := httpapi.New(accounts, logger, "https://files.test", policy, service.Register)
	request := func(who identity, method, path, typ string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Origin", "https://files.test")
		req.Header.Set("X-FSS-CSRF", "1")
		req.Header.Set("X-FSS-Session", who.p.SessionID)
		req.Header.Set("X-FSS-Client-IP", "127.0.0.1")
		req.AddCookie(&http.Cookie{Name: "__Host-fss_session", Value: who.token})
		if typ != "" {
			req.Header.Set("Content-Type", typ)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	upload := func(who identity, names []string, contents []string) *httptest.ResponseRecorder {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		for i, name := range names {
			header := textproto.MIMEHeader{}
			header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="files"; filename="%s"`, name))
			header.Set("Content-Type", "image/jpeg")
			part, e := writer.CreatePart(header)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = io.WriteString(part, contents[i]); e != nil {
				t.Fatal(e)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return request(who, "POST", "/api/files", writer.FormDataContentType(), body.Bytes())
	}
	expect := func(response *httptest.ResponseRecorder, status int) {
		t.Helper()
		if response.Code != status {
			t.Fatalf("status=%d expected=%d body=%s", response.Code, status, response.Body.String())
		}
	}
	checkRejected := func(response *httptest.ResponseRecorder, who identity, reason string, hasBatch, hasFile bool) {
		t.Helper()
		var count int
		var gotBatch, gotFile bool
		err := pool.QueryRow(ctx, `SELECT count(*), COALESCE(bool_or(batch_id IS NOT NULL),false),
			COALESCE(bool_or(file_id IS NOT NULL),false) FROM fss.audit_events
			WHERE request_id=$1 AND user_id=$2 AND operation='upload' AND result='rejected' AND details->>'reason'=$3`,
			response.Header().Get("X-Request-ID"), who.p.UserID, reason).Scan(&count, &gotBatch, &gotFile)
		if err != nil || count != 1 || gotBatch != hasBatch || gotFile != hasFile {
			t.Fatalf("audit for %s: rows=%d, batch=%t, file=%t, err=%v", reason, count, gotBatch, gotFile, err)
		}
	}

	decode := func(response *httptest.ResponseRecorder) []FileMeta {
		t.Helper()
		var files []FileMeta
		if err := json.Unmarshal(response.Body.Bytes(), &files); err != nil {
			t.Fatal(err)
		}
		return files
	}

	wantUsage := func(who identity, bytes, files int64) {
		t.Helper()
		response := request(who, "GET", "/api/storage", "", nil)
		expect(response, 200)
		want := storageUsage{bytes, files, service.Policy.QuotaBytes, service.Policy.QuotaFiles}
		var usage storageUsage
		if err := json.Unmarshal(response.Body.Bytes(), &usage); err != nil ||
			usage != want || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("storage usage got %+v, want %+v: %v", usage, want, err)
		}
	}

	wantUsage(alice, 0, 0)
	sessionResponse := request(alice, "GET", "/api/session", "", nil)
	expect(sessionResponse, 200)
	var session struct {
		FilePolicy config.FilePolicy `json:"filePolicy"`
	}
	if err := json.Unmarshal(sessionResponse.Body.Bytes(), &session); err != nil || session.FilePolicy.AntivirusMode != "disabled" {
		t.Fatalf("session file policy: %s (%v)", sessionResponse.Body, err)
	}
	noCookie := httptest.NewRecorder()
	handler.ServeHTTP(noCookie, httptest.NewRequest("GET", "/api/storage", nil))
	expect(noCookie, 401)
	missingSession := alice
	missingSession.p.SessionID = ""
	expect(request(missingSession, "GET", "/api/storage", "", nil), 400)

	first := upload(alice, []string{"one.txt", "one.txt"}, []string{"first", "second"})
	expect(first, 201)
	files := decode(first)
	if len(files) != 2 || files[0].AntivirusStatus != "not_scanned" || files[1].AntivirusStatus != "not_scanned" ||
		files[0].ID >= files[1].ID {
		t.Fatal("invalid publication result")
	}
	var publishedAudit int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM fss.audit_events
		WHERE request_id=$1 AND user_id=$2 AND operation='upload' AND result='published'
		AND details->>'antivirusMode'='disabled' AND details->>'antivirusStatus'='not_scanned'`,
		first.Header().Get("X-Request-ID"), alice.p.UserID).Scan(&publishedAudit); err != nil || publishedAudit != len(files) {
		t.Fatalf("published upload audit count=%d: %v", publishedAudit, err)
	}
	lastSeen := func() time.Time {
		t.Helper()
		var seen time.Time
		if err := pool.QueryRow(ctx, "SELECT last_seen_at FROM fss.sessions WHERE id=$1", alice.p.SessionID).Scan(&seen); err != nil {
			t.Fatal(err)
		}
		return seen
	}
	beforeUsage := lastSeen()
	wantUsage(alice, 11, 2)
	wantUsage(bob, 0, 0)
	if !lastSeen().Equal(beforeUsage) {
		t.Fatal("storage usage changed session activity")
	}

	longName := strings.Repeat("ю", 150)
	expect(upload(alice, []string{longName}, []string{"test"}), 400)
	service.Policy.MaxFilenameBytes = 300
	longUpload := upload(alice, []string{longName}, []string{"test"})
	service.Policy.MaxFilenameBytes = policy.MaxFilenameBytes
	expect(longUpload, 201)
	longFile := decode(longUpload)[0]
	if longFile.FileName != longName {
		t.Fatal("long filename changed during storage")
	}
	expect(request(alice, "DELETE", "/api/files", "application/json", []byte(fmt.Sprintf("[%d]", longFile.ID))), 200)
	if err = service.cleanup(ctx); err != nil {
		t.Fatal(err)
	}

	fixtures := []struct{ name, content, mimeType string }{
		{"payload", "\xff\x00\xfe", "application/octet-stream"},
		{"unknown.fssdata", "\x00unrecognized", "application/octet-stream"},
		{"broken.png", "\x89PNG\r\n\x1a\ntruncated", "image/png"},
		{"opaque.zip", "PK\x03\x04\x14\x00\x01\x00opaque", "application/zip"},
		{"страница.html", "<!DOCTYPE html><title>Example</title>", "text/html; charset=utf-8"},
		{"picture.svg", `<svg xmlns="http://www.w3.org/2000/svg"/>`, "text/plain; charset=utf-8"},
		{"empty", "", "application/octet-stream"},
	}
	var names, contents []string
	for _, fixture := range fixtures {
		names = append(names, fixture.name)
		contents = append(contents, fixture.content)
	}
	formats := upload(alice, names, contents)
	expect(formats, 201)
	metadata := decode(formats)
	if len(metadata) != len(names) {
		t.Fatalf("published %d of %d files", len(metadata), len(names))
	}
	var formatIDs []int64
	for i, meta := range metadata {
		fixture := fixtures[i]
		if meta.FileName != fixture.name ||
			meta.FileSize != int64(len(fixture.content)) ||
			meta.MIMEType != fixture.mimeType ||
			meta.AntivirusStatus != "not_scanned" {
			t.Fatalf("unexpected metadata for %s: %+v", fixture.name, meta)
		}
		down := request(alice, "GET", fmt.Sprintf("/api/files/%d/download", meta.ID), "", nil)
		expect(down, 200)
		if down.Body.String() != fixture.content {
			t.Errorf("download bytes changed for %s", fixture.name)
		}

		headers := down.Result().Header
		disposition, params, err := mime.ParseMediaType(headers.Get("Content-Disposition"))
		if err != nil || disposition != "attachment" || params["filename"] != fixture.name ||
			headers.Get("Content-Type") != "application/octet-stream" ||
			headers.Get("X-Content-Type-Options") != "nosniff" ||
			headers.Get("Cache-Control") != "no-store" {
			t.Errorf("unexpected download headers for %s: %v", fixture.name, headers)
		}
		formatIDs = append(formatIDs, meta.ID)
	}

	rawIDs, _ := json.Marshal(formatIDs)
	expect(request(alice, "DELETE", "/api/files", "application/json", rawIDs), 200)
	if err = service.cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	expect(request(bob, "GET", fmt.Sprintf("/api/files/%d/download", files[0].ID), "", nil), 404)
	own := request(alice, "GET", fmt.Sprintf("/api/files/%d/download", files[0].ID), "", nil)
	expect(own, 200)
	if own.Body.String() != "first" {
		t.Fatal("bytes changed")
	}

	for _, tc := range []testfault.CommitCase{
		{Name: "download admission committed without reply", Committed: true},
		{Name: "download admission rolled back without reply"},
	} {
		t.Run(tc.Name, func(t *testing.T) {
			opts := service.Options
			faulted, fault := testfault.FaultedPool(
				t, pool, tc,
				"INSERT INTO fss.audit_events(request_id,user_id,operation,result,batch_id,file_id)",
				"",
			)
			opts.Pool, opts.Auth = faulted, auth.New(faulted)
			interrupted, err := New(opts)
			if err != nil {
				t.Fatal(err)
			}
			id := files[0].ID
			req := fileTestRequest(t.Context(), alice.p, alice.token, "GET", fmt.Sprintf("/api/files/%d/download", id), "", nil)
			rec := fileTestCall(t, fileTestHandler(interrupted), req, http.StatusServiceUnavailable)
			fault.Check(t)
			testfault.WaitForTransaction(t, pool, alice.p.UserID)
			want := []string{"aborted"}
			if tc.Committed {
				want = []string{"started", "aborted"}
			}
			var got []string
			err = pool.QueryRow(ctx, `SELECT array_agg(result ORDER BY id) FROM fss.audit_events
				WHERE request_id=$1 AND user_id=$2 AND file_id=$3 AND operation='download'`,
				rec.Header().Get("X-Request-ID"), alice.p.UserID, id).Scan(&got)
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("download audit: got %v, want %v, err=%v", got, want, err)
			}
		})
	}

	before, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	unsupported := request(alice, "POST", "/api/files", "application/octet-stream", nil)
	expect(unsupported, 415)
	checkRejected(unsupported, alice, "unsupported_media_type", false, false)
	invalidName := upload(alice, []string{"okay.txt", "../../../escape.txt"}, []string{"not published", "bad"})
	expect(invalidName, 400)
	checkRejected(invalidName, alice, "invalid_filename", true, false)
	for _, malformed := range []string{"garbage", "--bad\r\ninvalid part header\r\n\r\nbody\r\n--bad--\r\n"} {
		expect(request(alice, "POST", "/api/files", "multipart/form-data; boundary=bad", []byte(malformed)), 400)
	}
	const incomplete = "--bad\r\nContent-Disposition: form-data; name=\"files\"; filename=\"interrupted.txt\"\r\n\r\nbody"
	interrupted := request(alice, "POST", "/api/files", "multipart/form-data; boundary=bad", []byte(incomplete))
	expect(interrupted, 400)
	checkRejected(interrupted, alice, "invalid_request", true, true)

	service.Policy.MaxFileBytes = 8
	oversize := upload(alice, []string{"okay", "too-large"}, []string{"first", "123456789"})
	service.Policy.MaxFileBytes = policy.MaxFileBytes
	expect(oversize, 413)
	checkRejected(oversize, alice, "limit_exceeded", true, true)
	listed := request(alice, "GET", "/api/files", "", nil)
	expect(listed, 200)
	if len(decode(listed)) != 2 {
		t.Fatal("partial batch published")
	}
	var count int
	if err = pool.QueryRow(ctx, "SELECT count(*) FROM fss.file_metadata WHERE state<>'ready'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("unpublished rows: %d %v", count, err)
	}
	after, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("failed batch changed object count from %d to %d", len(before), len(after))
	}

	stale := bob
	stale.p.SessionID = alice.p.SessionID
	expect(request(stale, "GET", "/api/files", "", nil), 409)
	expect(request(stale, "GET", "/api/storage", "", nil), 409)

	other := upload(bob, []string{"other.txt"}, []string{"other"})
	expect(other, 201)
	otherID := decode(other)[0].ID
	deletion := func() *httptest.ResponseRecorder {
		service.cleanupMu.Lock()
		defer service.cleanupMu.Unlock()
		body := []byte(fmt.Sprintf("[%d,%d]", files[0].ID, otherID))
		response := request(alice, "DELETE", "/api/files", "application/json", body)
		wantUsage(alice, 11, 2)
		wantUsage(bob, 5, 1)
		return response
	}()
	expect(deletion, 200)
	var result DeleteResult
	if err := json.Unmarshal(deletion.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.DeletedIDs) != 1 || len(result.Errors) != 1 {
		t.Fatal("mixed deletion wrong")
	}
	expect(request(bob, "GET", fmt.Sprintf("/api/files/%d/download", otherID), "", nil), 200)
	expect(request(alice, "GET", fmt.Sprintf("/api/files/%d/download", files[0].ID), "", nil), 404)

	for range 2 {
		if err = service.cleanup(ctx); err != nil {
			t.Fatal(err)
		}
	}
	wantUsage(alice, 6, 1)

	if _, err := pool.Exec(ctx, "UPDATE fss.file_metadata SET antivirus_status='clean' WHERE id=$1", files[1].ID); err != nil {
		t.Fatal(err)
	}
	listed = request(alice, "GET", "/api/files", "", nil)
	expect(listed, 200)
	legacy := decode(listed)
	if len(legacy) != 1 || legacy[0].ID != files[1].ID || legacy[0].AntivirusStatus != "clean" {
		t.Fatalf("historical clean file: %+v", legacy)
	}
	legacyPath := fmt.Sprintf("/api/files/%d/download", files[1].ID)
	download := request(alice, "GET", legacyPath, "", nil)
	expect(download, 200)
	if download.Body.String() != "second" {
		t.Fatalf("historical clean file bytes: %q", download.Body.String())
	}
	expect(request(bob, "GET", legacyPath, "", nil), 404)

	for _, quota := range []struct {
		name, content string
		bytes         int64
		files         int
	}{
		{"bytes", "12345678", 10, policy.QuotaFiles},
		{"count", "", policy.QuotaBytes, 1},
	} {
		t.Run("parallel quota "+quota.name, func(t *testing.T) {
			first := create("quota-" + quota.name)
			p, token, err := accounts.Login(ctx, first.p.Login, string(secret), "", netip.MustParseAddr("127.0.0.1"), storage.RandomKey())
			if err != nil {
				t.Fatal(err)
			}
			service.Policy.QuotaBytes, service.Policy.QuotaFiles = quota.bytes, quota.files
			var wg sync.WaitGroup
			responses := make(chan int, 2)
			for _, who := range []identity{first, {p, token}} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					responses <- upload(who, []string{"quota.txt"}, []string{quota.content}).Code
				}()
			}
			wg.Wait()
			close(responses)
			successes, rejected := 0, 0
			for code := range responses {
				switch code {
				case 201:
					successes++
				case 409:
					rejected++
				default:
					t.Fatalf("quota status %d", code)
				}
			}
			if successes != 1 || rejected != 1 {
				t.Fatalf("quota: %d/%d", successes, rejected)
			}
			var audited int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM fss.audit_events
				WHERE user_id=$1 AND operation='upload' AND result='rejected' AND details->>'reason'='quota_exceeded'
				AND request_id<>'' AND batch_id IS NOT NULL AND (file_id IS NOT NULL)=$2`,
				first.p.UserID, quota.name == "bytes").Scan(&audited); err != nil || audited != 1 {
				t.Fatalf("quota rejection audit count=%d: %v", audited, err)
			}
		})
	}
	service.Policy.QuotaBytes = policy.QuotaBytes
	service.Policy.QuotaFiles = policy.QuotaFiles

	revoked := create("revokedupload")
	body, typ := fileTestMultipart(t, true, "not published")
	revokeAtEnd := fileBodyReaderFunc(func([]byte) (int, error) {
		var received bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM fss.file_metadata
			WHERE owner_id=$1 AND state='pending' AND antivirus_status='not_scanned')`, revoked.p.UserID).Scan(&received); err != nil || !received {
			t.Fatalf("expected finalized content before publication: received=%t, err=%v", received, err)
		}
		if err := auth.ManageAccount(ctx, operator, "disable", revoked.p.Login, "disable-fixture", nil, ""); err != nil {
			t.Fatal(err)
		}
		return 0, io.EOF
	})
	revokedRequest := fileTestRequest(ctx, revoked.p, revoked.token, "POST", "/api/files", typ, io.MultiReader(body, revokeAtEnd))
	fileTestCall(t, handler, revokedRequest, 401)

	pendingBatch, pendingRequest := storage.RandomUUID(), storage.RandomKey()
	obj, err := service.reserveObject(ctx, alice.p, pendingBatch, "pending.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err = store.CreateObject(obj.Key, obj.Token); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, "UPDATE fss.file_metadata SET disk_stage='owned',operation_request_id=$2 WHERE id=$1", obj.ID, pendingRequest); err != nil {
		t.Fatal(err)
	}
	f, err := store.CreateData(obj.Key, obj.Token)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("pending")
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		t.Fatal(err)
	}
	if err = service.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Read(obj.Key, obj.Token); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending bytes survived: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM fss.audit_events WHERE request_id=$1 AND user_id=$2 AND batch_id=$3
		AND operation='upload' AND result='interrupted'`, pendingRequest, alice.p.UserID, pendingBatch).
		Scan(&count); err != nil || count != 1 {
		t.Fatalf("interrupted upload audit rows=%d: %v", count, err)
	}
	expect(request(alice, "GET", fmt.Sprintf("/api/files/%d/download", files[1].ID), "", nil), 200)

	fenceOwner := create("fence-" + storage.RandomKey())
	t.Run("publication waits for original transaction", func(t *testing.T) {
		checkPublicationFence(t, service, fenceOwner.p)
	})
	crashOwner := create("crash-" + storage.RandomKey())
	service.Close()
	t.Run("cleanup audit survives restart", func(t *testing.T) {
		who := create("audit-cleanup-" + storage.RandomKey())
		response := upload(who, []string{"cleanup.txt"}, []string{"contents"})
		expect(response, 201)
		id := decode(response)[0].ID
		var key, batch string
		if err := pool.QueryRow(ctx, `SELECT stored_file_name,batch_id FROM fss.file_metadata WHERE id=$1`, id).
			Scan(&key, &batch); err != nil {
			t.Fatal(err)
		}
		extra := filepath.Join(root, key, "unexpected")
		if err := os.WriteFile(extra, []byte("preserve"), 0600); err != nil {
			t.Fatal(err)
		}
		deleted := request(who, "DELETE", "/api/files", "application/json", fmt.Appendf(nil, "[%d]", id))
		expect(deleted, 200)
		restart := func() {
			t.Helper()
			restarted, err := New(service.Options)
			if err != nil {
				t.Fatal(err)
			}
			if err := restarted.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			restarted.Close()
		}
		restart()
		restart()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM fss.audit_events WHERE request_id=$1 AND user_id=$2
			AND batch_id=$3 AND file_id=$4 AND operation='file_cleanup' AND result='failed'
			AND details->>'stage'='owned' AND details->>'reason'='ownership verification failed'`,
			deleted.Header().Get("X-Request-ID"), who.p.UserID, batch, id).Scan(&count); err != nil || count != 1 {
			t.Fatalf("correlated cleanup failure rows=%d: %v", count, err)
		}
		if err := os.Remove(extra); err != nil {
			t.Fatal(err)
		}
		restart()
		if _, err := os.Stat(filepath.Join(root, key)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cleanup did not resume after resolving the failure: %v", err)
		}
	})
	t.Run("active streams and cleanup progress", func(t *testing.T) {
		owner := create("stress-" + storage.RandomKey())
		checkFileStress(t, service, root, owner.p, owner.token)
	})

	commitOwner := create("commit-" + storage.RandomKey())
	t.Run("COMMIT connection loss", func(t *testing.T) {
		checkUploadCommitLoss(t, service.Options, root, commitOwner.p, commitOwner.token, otherID)
	})
	t.Run("batch deletion order and audit", func(t *testing.T) {
		owner := create("delete-" + storage.RandomKey())
		response := upload(owner, []string{"first", "second"}, []string{"1", "2"})
		expect(response, 201)
		items := decode(response)
		ids := []int64{items[1].ID, items[0].ID}
		body := fmt.Sprintf("[%d,%d,%d]", ids[0], otherID, ids[1])
		response = request(owner, "DELETE", "/api/files", "application/json", []byte(body))
		expect(response, 200)
		var result DeleteResult
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || !slices.Equal(result.DeletedIDs, ids) ||
			!slices.Equal(result.Errors, []DeleteError{{ID: otherID, Code: "not_found"}}) {
			t.Fatalf("unexpected delete response: %s (%v)", response.Body, err)
		}
		var auditedIDs []int64
		if err := pool.QueryRow(ctx, `SELECT array_agg(file_id ORDER BY file_id DESC) FROM fss.audit_events
			WHERE user_id=$1 AND operation='delete' AND result='hidden'`,
			owner.p.UserID,
		).Scan(&auditedIDs); err != nil || !slices.Equal(auditedIDs, ids) {
			t.Fatalf("expected one audit row per committed deletion: %v (%v)", auditedIDs, err)
		}
		expect(request(bob, "GET", fmt.Sprintf("/api/files/%d/download", otherID), "", nil), 200)
	})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = nil
	t.Run("reopen after SIGKILL", func(t *testing.T) {
		checkCrashRecovery(t, service.Options, root, crashOwner.token, crashOwner.p.UserID)
	})

	crashpointOwner := create("crashpoint-" + storage.RandomKey())
	t.Run("restart during real file operations", func(t *testing.T) {
		checkFileCrashpoints(t, service.Options, root, crashpointOwner.p, crashpointOwner.token)
	})
	t.Run("recovery indexes on 100000 ready files", func(t *testing.T) {
		checkRecoveryPlans(t, migrationPool, alice.p.UserID)
	})
}

func checkRecoveryPlans(t *testing.T, pool *pgxpool.Pool, owner int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if _, err := tx.Exec(ctx, `INSERT INTO fss.file_metadata
		(owner_id,batch_id,original_file_name,stored_file_name,ownership_token,state,disk_stage,file_size,mime_type,upload_date,sha256,antivirus_status)
		SELECT $1,gen_random_uuid(),'plan fixture',replace(gen_random_uuid()::text,'-',''),repeat('1',32),state,'owned',0,
		'application/octet-stream',now(),decode(repeat('00',32),'hex'),'not_scanned'
		FROM (SELECT 'ready' AS state FROM generate_series(1,100000) UNION ALL VALUES ('pending'),('deleting')) AS fixture`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "ANALYZE fss.file_metadata"); err != nil {
		t.Fatal(err)
	}
	for _, read := range []struct {
		query, index string
		args         []any
	}{
		{pendingBatches, "file_metadata_pending_batches_idx", nil},
		{cleanupBatch, "file_metadata_deleting_ids_idx", []any{int64(0), int64(9007199254740991)}},
		{"SELECT COALESCE(max(id),0) FROM fss.file_metadata WHERE state='deleting'", "file_metadata_deleting_ids_idx", nil},
	} {
		rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) "+read.query, read.args...)
		if err != nil {
			t.Fatal(err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		plan := strings.Join(lines, "\n")
		t.Log(plan)
		if err != nil || !strings.Contains(plan, read.index) || strings.Contains(plan, "Seq Scan") {
			t.Fatalf("expected recovery index %s: %v", read.index, err)
		}
	}
}
