package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fss/internal/auth"
	"fss/internal/config"
	"fss/migrations"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

func TestSessionsOnPostgres(t *testing.T) {
	certificates := os.Getenv("FSS_TEST_DB_CERT_DIR")
	database := os.Getenv("FSS_TEST_DATABASE")
	if certificates == "" || database == "" {
		t.Skip("requires a disposable PostgreSQL instance with certificate roles")
	}
	if !strings.HasPrefix(database, "fss_test_") {
		t.Fatal("integration database must start with fss_test_")
	}
	t.Setenv("FSS_POSTGRES_DB", database)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	variants := map[string]string{
		"fss_app":      "app-db",
		"fss_migrator": "migrator",
		"fss_operator": "operator",
	}
	dbConfig := func(role string) *pgxpool.Config {
		t.Helper()
		for env, filename := range map[string]string{
			"FSS_POSTGRES_CERT_FILE": "client.crt",
			"FSS_POSTGRES_KEY_FILE":  "client.key",
			"FSS_POSTGRES_CA_FILE":   "ca.crt",
		} {
			t.Setenv(env, filepath.Join(certificates, variants[role], filename))
		}
		t.Setenv("FSS_POSTGRES_USER", role)
		cfg, err := config.Postgres(role)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	migrator := stdlib.OpenDB(*dbConfig("fss_migrator").ConnConfig)
	defer func() { _ = migrator.Close() }()
	migrator.SetMaxOpenConns(2)
	guard := stdlib.OpenDB(*dbConfig("fss_migrator").ConnConfig)
	defer func() { _ = guard.Close() }()
	guardConn, err := guard.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = guardConn.Close() }()
	const lockID int64 = 0x4653534d49475231
	if _, err := guardConn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", lockID); err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	migrateErrors := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			migrateErrors <- migrations.Up(ctx, migrator)
		}()
	}
	close(start)
	select {
	case err := <-migrateErrors:
		t.Fatalf("concurrent migration bypassed advisory lock: %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	if _, err := guardConn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", lockID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-migrateErrors; err != nil {
			t.Fatalf("concurrent migration: %v", err)
		}
	}

	openPool := func(role string) *pgxpool.Pool {
		t.Helper()
		pool, err := pgxpool.NewWithConfig(ctx, dbConfig(role))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	app, operator := openPool("fss_app"), openPool("fss_operator")
	for _, denial := range []struct {
		pool  *pgxpool.Pool
		query string
	}{
		{app, "CREATE TABLE fss.fss_ci_probe (id int)"},
		{app, "UPDATE users SET password_hash = '' WHERE false"},
		{operator, "SELECT password_hash FROM users"},
		{operator, "SELECT token_hash FROM sessions"},
		{operator, "SELECT * FROM file_metadata"},
	} {
		_, err := denial.pool.Exec(ctx, denial.query)
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "42501" {
			t.Fatalf("role unexpectedly allowed query %q or returned wrong error: %v", denial.query, err)
		}
	}

	const secret = "Тестовый пароль для изолированной БД 🔑"
	const newSecret = "Другой пароль для изолированной БД 🔑"
	list := filepath.Join(t.TempDir(), "blocked.txt")
	if err := os.WriteFile(list, []byte("generic test blocklist entry\n"), 0600); err != nil {
		t.Fatal(err)
	}
	login := "a-" + NewRequestID()
	other := "b-" + NewRequestID()
	for _, name := range []string{login, other} {
		if err := auth.ManageAccount(ctx, operator, "create", name, NewRequestID(), []byte(secret), list); err != nil {
			t.Fatal(err)
		}
	}

	service := auth.New(app)
	api := New(service, slog.New(slog.NewTextHandler(io.Discard, nil)), testOrigin, config.DefaultFilePolicy(), nil)
	request := func(method, route string, cookie *http.Cookie, id string, body any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		r := httptest.NewRequest(method, route, strings.NewReader(string(b))).WithContext(ctx)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", testOrigin)
		r.Header.Set("X-FSS-CSRF", "1")
		r.Header.Set("X-FSS-Client-IP", "192.0.2.1")
		r.Header.Set("X-FSS-Session", id)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		api.ServeHTTP(response, r)
		return response
	}
	loginRequest := func(name, password string, previous *http.Cookie) *httptest.ResponseRecorder {
		return request("POST", "/api/session", previous, "", map[string]string{"login": name, "password": password})
	}
	type loggedIn struct {
		ID     string
		Cookie *http.Cookie
	}
	readLogin := func(r *httptest.ResponseRecorder) loggedIn {
		t.Helper()
		wantResponse(t, r, 200, "")
		var body session
		cookies := r.Result().Cookies()
		if err := json.Unmarshal(r.Body.Bytes(), &body); err != nil || !auth.ValidSessionID(body.SessionID) || len(cookies) != 1 {
			t.Fatalf("invalid login response or absent cookie: %s", r.Body)
		}
		cookie := cookies[0]
		if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Domain != "" {
			t.Fatal("invalid cookie attributes")
		}
		return loggedIn{ID: body.SessionID, Cookie: cookie}
	}

	current := readLogin(loginRequest(" "+strings.ToUpper(login)+" ", secret, nil))
	otherSession := readLogin(loginRequest(other, secret, nil))
	query := "/api/sessions/query"
	passwordBody := map[string]string{"password": secret}
	wantResponse(t, request("POST", query, current.Cookie, otherSession.ID, passwordBody), 409, "session_changed")
	wantResponse(t, request("POST", query, current.Cookie, "", passwordBody), 400, "invalid_request")
	wantResponse(t, request("POST", query, current.Cookie, current.ID, map[string]string{"password": "wrong"}),
		401, "reauthentication_failed",
	)

	seen := func() time.Time {
		t.Helper()
		var timestamp time.Time
		if err := app.QueryRow(ctx, "SELECT last_seen_at FROM sessions WHERE id = $1", current.ID).Scan(&timestamp); err != nil {
			t.Fatal(err)
		}
		return timestamp
	}
	baseline := seen()
	wantResponse(t, request("GET", "/api/session", current.Cookie, "", nil), 200, "")
	wantResponse(t, request("POST", query, current.Cookie, current.ID, passwordBody), 200, "lastSeenAt")
	if seen() != baseline {
		t.Fatal("session endpoint or reauthentication changed inactivity")
	}
	p, err := service.Authenticate(ctx, current.Cookie.Value)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := app.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.AuthorizeTx(ctx, tx, p, true); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil || !seen().After(baseline) {
		t.Fatalf("file authorization failed to update inactivity: %v", err)
	}

	target := readLogin(loginRequest(login, secret, nil))
	selected := map[string]any{
		"password":   secret,
		"scope":      "selected",
		"sessionIds": []string{otherSession.ID, target.ID},
	}
	wantResponse(t, request("DELETE", "/api/sessions", current.Cookie, current.ID, selected), 200, "not_found")
	wantResponse(t, request("GET", "/api/session", target.Cookie, "", nil), 401, "authentication_required")
	wantResponse(t, request("GET", "/api/session", otherSession.Cookie, "", nil), 200, "")

	newSession := readLogin(loginRequest(login, secret, current.Cookie))
	wantResponse(t, request("GET", "/api/session", current.Cookie, "", nil), 401, "authentication_required")
	logout := request("DELETE", "/api/session", newSession.Cookie, newSession.ID, nil)
	wantResponse(t, logout, 204, "")
	if cookies := logout.Result().Cookies(); len(cookies) != 1 || cookies[0].MaxAge >= 0 || !cookies[0].Secure {
		t.Fatal("logout didn't expire the cookie")
	}

	var parallel sync.WaitGroup
	responses := make(chan *httptest.ResponseRecorder, 7)
	for range cap(responses) {
		parallel.Go(func() {
			for {
				response := loginRequest(login, secret, nil)
				if response.Code != 429 || ctx.Err() != nil {
					responses <- response
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
	parallel.Wait()
	close(responses)
	var issued []loggedIn
	for response := range responses {
		issued = append(issued, readLogin(response))
	}
	var active int
	if err := app.QueryRow(ctx,
		"SELECT count(*) FROM sessions WHERE user_id=$1 AND revoked_at IS NULL", p.UserID,
	).Scan(&active); err != nil || active != 5 {
		t.Fatalf("concurrent login session cap: %d, %v", active, err)
	}

	if err := auth.ManageAccount(ctx, operator, "reset", login, NewRequestID(), []byte(newSecret), list); err != nil {
		t.Fatal(err)
	}
	for _, past := range issued {
		wantResponse(t, request("GET", "/api/session", past.Cookie, "", nil), 401, "authentication_required")
	}
	wantResponse(t, loginRequest(login, secret, nil), 401, "invalid_credentials")
	activeAfterReset := readLogin(loginRequest(login, newSecret, nil))
	if err := auth.ManageAccount(ctx, operator, "disable", login, NewRequestID(), nil, ""); err != nil {
		t.Fatal(err)
	}
	wantResponse(t, request("GET", "/api/session", activeAfterReset.Cookie, "", nil), 401, "authentication_required")
	wantResponse(t, loginRequest(login, newSecret, nil), 401, "invalid_credentials")

	unknown := "c-" + NewRequestID()
	for range 10 {
		wantResponse(t, loginRequest(unknown, "invalid password", nil), 401, "invalid_credentials")
	}
	api = New(auth.New(app), slog.New(slog.NewTextHandler(io.Discard, nil)), testOrigin, config.DefaultFilePolicy(), nil)
	limited := loginRequest(unknown, "invalid password", nil)
	wantResponse(t, limited, 429, "rate_limited")
	if limited.Header().Get("Retry-After") == "" {
		t.Fatal("missing retry delay after persistent password limit")
	}

	t.Run("database session expiry", func(t *testing.T) {
		checkSessionExpiry(t, app, operator, openPool("fss_migrator"), list, secret)
	})
	t.Run("runtime auth limits and bootstrap", func(t *testing.T) {
		checkRuntimeAuthLimits(t, app, operator, openPool("fss_migrator"), list, secret, newSecret)
	})
	t.Run("idle deadlines survive policy changes", func(t *testing.T) {
		checkSessionIdlePolicyChanges(t, app, operator, openPool("fss_migrator"), list, secret)
	})
	t.Run("COMMIT connection loss", func(t *testing.T) {
		checkAuthCommitLoss(t, app, operator, list, secret)
	})
	for _, action := range []string{"reset", "disable"} {
		t.Run("login intersects account "+action, func(t *testing.T) {
			checkLoginAccountChange(t, app, operator, action, list, secret, newSecret)
		})
	}
}

type loginFence struct{ reached, release chan struct{} }

func (f loginFence) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if data.SQL == "SELECT id FROM users WHERE id = ANY($1) ORDER BY id FOR UPDATE" {
		close(f.reached)
		select {
		case <-f.release:
		case <-ctx.Done():
		}
	}
	return ctx
}

func (loginFence) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func checkLoginAccountChange(t *testing.T, app, operator *pgxpool.Pool, action, blocklist, secret, newSecret string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	login := "race-" + NewRequestID()
	if err := auth.ManageAccount(ctx, operator, "create", login, NewRequestID(), []byte(secret), blocklist); err != nil {
		t.Fatal(err)
	}

	fence := loginFence{make(chan struct{}), make(chan struct{})}
	cfg := app.Config()
	cfg.ConnConfig.Tracer = fence
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	done := make(chan error, 1)
	go func() {
		_, _, err := auth.New(pool).Login(ctx, login, secret, "", netip.MustParseAddr("192.0.2.4"), NewRequestID())
		done <- err
	}()
	select {
	case <-fence.reached:
	case err := <-done:
		t.Fatalf("login ended before locking the user: %v", err)
	case <-ctx.Done():
		t.Fatal("login did not reach the user lock")
	}

	if err := auth.ManageAccount(ctx, operator, action, login, NewRequestID(), []byte(newSecret), blocklist); err != nil {
		t.Fatal(err)
	}
	close(fence.release)
	if err := <-done; !errors.Is(err, auth.ErrInvalidLogin) {
		t.Fatalf("stale login returned %v", err)
	}
	var sessions int
	if err := app.QueryRow(ctx,
		"SELECT count(*) FROM sessions JOIN users ON users.id=sessions.user_id WHERE login=$1", login,
	).Scan(&sessions); err != nil || sessions != 0 {
		t.Fatalf("stale login created %d sessions: %v", sessions, err)
	}
}

func wantResponse(t *testing.T, response *httptest.ResponseRecorder, status int, contains string) {
	t.Helper()
	if response.Code != status || !strings.Contains(response.Body.String(), contains) {
		t.Fatalf("want HTTP %d %q, got HTTP %d: %s", status, contains, response.Code, response.Body)
	}
}
