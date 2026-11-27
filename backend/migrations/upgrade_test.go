package migrations

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fss/internal/auth"
	"fss/internal/config"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

func TestUpgradeInvalidatesLegacySession(t *testing.T) {
	certificates := os.Getenv("FSS_TEST_DB_CERT_DIR")
	database := os.Getenv("FSS_TEST_DATABASE")
	if certificates == "" || database == "" {
		t.Skip("requires a disposable PostgreSQL instance with certificate roles")
	}
	if !strings.HasPrefix(database, "fss_test_") {
		t.Fatal("integration database must start with fss_test_")
	}
	t.Setenv("FSS_POSTGRES_DB", database)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	dbConfig := func(role, variant string) *pgxpool.Config {
		t.Helper()
		t.Setenv("FSS_POSTGRES_USER", role)
		t.Setenv("FSS_POSTGRES_CERT_FILE", filepath.Join(certificates, variant, "client.crt"))
		t.Setenv("FSS_POSTGRES_KEY_FILE", filepath.Join(certificates, variant, "client.key"))
		t.Setenv("FSS_POSTGRES_CA_FILE", filepath.Join(certificates, variant, "ca.crt"))
		cfg, err := config.Postgres(role)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	openPool := func(role, variant string) *pgxpool.Pool {
		t.Helper()
		pool, err := pgxpool.NewWithConfig(ctx, dbConfig(role, variant))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}

	migrator := stdlib.OpenDB(*dbConfig("fss_migrator", "migrator").ConnConfig)
	defer func() { _ = migrator.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, migrator, files, goose.WithTableName("fss.goose_db_version"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 3); err != nil {
		t.Fatalf("prepare version 3 schema: %v", err)
	}

	operator := openPool("fss_operator", "operator")
	app := openPool("fss_app", "app-db")
	const login = "legacy-user"
	const password = "Disposable fixture account password"
	blocklist := filepath.Join(t.TempDir(), "blocklist.txt")
	if err := os.WriteFile(blocklist, []byte("generic test blocklist entry\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := auth.ManageAccount(ctx, operator, "create", login, "legacy-account", []byte(password), blocklist); err != nil {
		t.Fatal(err)
	}
	var tokenBytes [32]byte
	rand.Read(tokenBytes[:])
	legacyToken := base64.RawURLEncoding.EncodeToString(tokenBytes[:])
	tokenHash := sha256.Sum256(tokenBytes[:])
	var userID int64
	err = app.QueryRow(ctx, `INSERT INTO sessions (id, user_id, token_hash, credential_version, created_at, last_seen_at, expires_at)
		SELECT '1bd853ab-bb20-4ccd-b9c4-6f34021c1360', id, $1, credential_version,
			statement_timestamp() - interval '1 minute', statement_timestamp(), statement_timestamp() + interval '1 hour'
		FROM users WHERE login = $2 RETURNING user_id`, tokenHash[:], login).Scan(&userID)
	if err != nil {
		t.Fatalf("seed active legacy session: %v", err)
	}

	if err := Up(ctx, migrator); err != nil {
		t.Fatalf("upgrade through production migrator: %v", err)
	}
	accounts := auth.New(app)
	if _, err := accounts.Authenticate(ctx, legacyToken); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatalf("legacy session after migration: got %v, want unauthorized", err)
	}
	if err := accounts.ApplySessionIdlePolicy(ctx); err != nil {
		t.Fatalf("apply startup idle policy: %v", err)
	}
	if _, err := accounts.Authenticate(ctx, legacyToken); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatalf("legacy session after applying idle policy: got %v, want unauthorized", err)
	}
	principal, token, err := accounts.Login(ctx, login, password, "", netip.MustParseAddr("192.0.2.1"), "login-after-upgrade")
	if err != nil {
		t.Fatalf("login after upgrade: %v", err)
	}
	if principal.UserID != userID {
		t.Fatalf("login after upgrade: got user %d, want user %d", principal.UserID, userID)
	}
	if _, err := accounts.Authenticate(ctx, token); err != nil {
		t.Fatalf("authenticate new session after upgrade: %v", err)
	}
}
