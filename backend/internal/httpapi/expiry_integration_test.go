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
	"strings"
	"testing"
	"time"

	"fss/internal/auth"
	"fss/internal/config"

	"github.com/jackc/pgx/v5/pgxpool"
)

func checkRuntimeAuthLimits(t *testing.T, app, operator, migrator *pgxpool.Pool, list, password, replacement string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	limits := config.DefaultAuthLimits()
	limits.SessionLifetime = 10 * time.Minute
	limits.SessionIdle = 2 * time.Minute
	limits.MaxSessions = 1
	limits.LoginAttemptsPerLogin = 1
	limits.LoginAttemptsPerIP = 3
	limits.LoginWindow = time.Minute

	name := "runtime-" + NewRequestID()
	if err := auth.ManageAccount(ctx, operator, "bootstrap", name, NewRequestID(), []byte(password), list); err != nil {
		t.Fatal(err)
	}
	api := New(
		auth.New(app, limits), slog.New(slog.NewTextHandler(io.Discard, nil)),
		testOrigin, config.DefaultFilePolicy(), nil,
	)
	login := func(name, password, remote string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/session",
			strings.NewReader(`{"login":"`+name+`","password":"`+password+`"}`),
		).WithContext(ctx)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", testOrigin)
		r.Header.Set("X-FSS-CSRF", "1")
		r.Header.Set("X-FSS-Client-IP", remote)
		response := httptest.NewRecorder()
		api.ServeHTTP(response, r)
		return response
	}

	first := login(name, password, "192.0.2.60")
	wantResponse(t, first, 200, "")
	firstCookie := first.Result().Cookies()[0]
	if err := auth.ManageAccount(ctx, operator, "bootstrap", name, NewRequestID(), []byte(replacement), list); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.New(app, limits).Authenticate(ctx, firstCookie.Value); err != nil {
		t.Fatalf("repeated bootstrap affected the existing session: %v", err)
	}

	second := login(name, password, "192.0.2.60")
	wantResponse(t, second, 200, "")
	cookie := second.Result().Cookies()[0]
	if cookie.MaxAge != 600 {
		t.Fatalf("cookie MaxAge=%d, want 600", cookie.MaxAge)
	}
	accounts := auth.New(app, limits)
	if _, err := accounts.Authenticate(ctx, firstCookie.Value); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatalf("configured session limit did not evict previous session: %v", err)
	}
	p, err := accounts.Authenticate(ctx, cookie.Value)
	if err != nil {
		t.Fatal(err)
	}
	var created, expires time.Time
	if err := app.QueryRow(ctx,
		"SELECT created_at,expires_at FROM fss.sessions WHERE id=$1", p.SessionID,
	).Scan(&created, &expires); err != nil || expires.Sub(created) != 10*time.Minute {
		t.Fatalf("stored absolute lifetime=%v: %v", expires.Sub(created), err)
	}

	if _, err = migrator.Exec(ctx,
		`UPDATE fss.sessions SET created_at=statement_timestamp()-interval '3 minutes',
			last_seen_at=statement_timestamp()-interval '121 seconds', idle_expires_at=statement_timestamp()-interval '1 second' WHERE id=$1`,
		p.SessionID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := accounts.Authenticate(ctx, cookie.Value); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatalf("configured idle limit did not expire session: %v", err)
	}
	var audits int
	if err := app.QueryRow(ctx,
		"SELECT count(*) FROM fss.audit_events WHERE user_id=$1 AND operation='account_bootstrap'", p.UserID,
	).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("bootstrap audits=%d: %v", audits, err)
	}

	missing := "missing-" + NewRequestID()
	wantResponse(t, login(missing, "wrong", "192.0.2.61"), 401, "invalid_credentials")
	wantResponse(t, login(missing, "wrong", "192.0.2.62"), 429, "rate_limited")
	for range 3 {
		wantResponse(t, login("missing-"+NewRequestID(), "wrong", "192.0.2.63"), 401, "invalid_credentials")
	}
	wantResponse(t, login("missing-"+NewRequestID(), "wrong", "192.0.2.63"), 429, "rate_limited")
	var started, windowExpires time.Time
	if err := app.QueryRow(ctx,
		"SELECT started_at,expires_at FROM fss.login_attempts WHERE scope=1 AND key=$1", "192.0.2.63",
	).Scan(&started, &windowExpires); err != nil || windowExpires.Sub(started) != time.Minute {
		t.Fatalf("stored attempt window=%v: %v", windowExpires.Sub(started), err)
	}

	t.Run("selected revocation after cap is lowered", func(t *testing.T) {
		name := "revocation-" + NewRequestID()
		if err := auth.ManageAccount(ctx, operator, "create", name, NewRequestID(), []byte(password), list); err != nil {
			t.Fatal(err)
		}
		oldLimits := limits
		oldLimits.MaxSessions = 3
		oldAccounts := auth.New(app, oldLimits)
		ip := netip.MustParseAddr("192.0.2.64")
		var ids, tokens []string
		for range 3 {
			session, token, err := oldAccounts.Login(ctx, name, password, "", ip, NewRequestID())
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, session.SessionID)
			tokens = append(tokens, token)
		}

		body, err := json.Marshal(map[string]any{
			"password":   password,
			"scope":      "selected",
			"sessionIds": ids[:2],
		})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodDelete, "/api/sessions", strings.NewReader(string(body))).WithContext(ctx)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", testOrigin)
		r.Header.Set("X-FSS-CSRF", "1")
		r.Header.Set("X-FSS-Session", ids[2])
		r.Header.Set("X-FSS-Client-IP", ip.String())
		r.AddCookie(&http.Cookie{Name: cookieName, Value: tokens[2]})
		response := httptest.NewRecorder()
		api.ServeHTTP(response, r)

		wantResponse(t, response, 200, "")
		var revoked auth.RevocationResult
		if err := json.Unmarshal(response.Body.Bytes(), &revoked); err != nil ||
			len(revoked.RevokedIDs) != 2 || revoked.CurrentSessionRevoked {
			t.Fatalf("selected revocation response = %s: %v", response.Body, err)
		}
		for _, token := range tokens[:2] {
			if _, err := accounts.Authenticate(ctx, token); !errors.Is(err, auth.ErrUnauthorized) {
				t.Fatalf("selected session still valid: %v", err)
			}
		}
		if _, err := accounts.Authenticate(ctx, tokens[2]); err != nil {
			t.Fatalf("current session was affected: %v", err)
		}
	})
}

func checkSessionExpiry(t *testing.T, app, operator, migrator *pgxpool.Pool, list, password string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	name := "expiry-" + NewRequestID()
	if err := auth.ManageAccount(ctx, operator, "create", name, NewRequestID(), []byte(password), list); err != nil {
		t.Fatal(err)
	}
	accounts := auth.New(app)
	api := New(accounts, slog.New(slog.NewTextHandler(io.Discard, nil)), testOrigin, config.DefaultFilePolicy(), nil)
	for _, mode := range []string{"idle", "absolute", "active"} {
		t.Run(mode, func(t *testing.T) {
			principal, token, err := accounts.Login(ctx, name, password, "", netip.MustParseAddr("192.0.2.44"), NewRequestID())
			if err != nil {
				t.Fatal(err)
			}

			idle, expires := "29 minutes", "1 hour"
			if mode == "idle" {
				idle = "31 minutes"
			}
			if mode == "absolute" {
				expires = "-1 second"
			}
			_, err = migrator.Exec(ctx, `UPDATE fss.sessions SET created_at=statement_timestamp()-interval '2 hours',
				last_seen_at=statement_timestamp()-$2::interval, expires_at=statement_timestamp()+$3::interval,
				idle_expires_at=statement_timestamp()+LEAST(interval '30 minutes'-$2::interval, $3::interval) WHERE id=$1`,
				principal.SessionID, idle, expires,
			)
			if err != nil {
				t.Fatal(err)
			}
			var beforeSeen, beforeExpires time.Time
			if err = app.QueryRow(ctx,
				"SELECT last_seen_at,expires_at FROM fss.sessions WHERE id=$1", principal.SessionID,
			).Scan(&beforeSeen, &beforeExpires); err != nil {
				t.Fatal(err)
			}

			request := httptest.NewRequest("GET", "/api/session", nil).WithContext(ctx)
			request.AddCookie(&http.Cookie{Name: "__Host-fss_session", Value: token})
			response := httptest.NewRecorder()
			api.ServeHTTP(response, request)
			want := 204
			if mode == "active" {
				want = 200
			}
			wantResponse(t, response, want, "")
			if len(response.Result().Cookies()) != 0 {
				t.Fatal("session read altered cookie")
			}
			var afterRead time.Time
			if err = app.QueryRow(ctx,
				"SELECT last_seen_at FROM fss.sessions WHERE id=$1", principal.SessionID,
			).Scan(&afterRead); err != nil || !afterRead.Equal(beforeSeen) {
				t.Fatalf("session polling changed activity: %v", err)
			}

			tx, err := app.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			err = accounts.AuthorizeTx(ctx, tx, principal, true)
			if mode != "active" {
				_ = tx.Rollback(ctx)
				if !errors.Is(err, auth.ErrUnauthorized) {
					t.Fatalf("touch revived expired session: %v", err)
				}
				return
			}
			if err != nil {
				_ = tx.Rollback(ctx)
				t.Fatal(err)
			}
			if err = tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			var afterSeen, afterExpires, afterIdle time.Time
			if err = app.QueryRow(ctx,
				"SELECT last_seen_at,expires_at,idle_expires_at FROM fss.sessions WHERE id=$1", principal.SessionID,
			).Scan(&afterSeen, &afterExpires, &afterIdle); err != nil ||
				!afterSeen.After(beforeSeen) || !afterExpires.Equal(beforeExpires) || afterIdle.Sub(afterSeen) != 30*time.Minute {
				t.Fatalf("admission did not preserve absolute expiry: %v", err)
			}
		})
	}
	t.Run("source limit spans accounts and service instances", func(t *testing.T) {
		ip := netip.MustParseAddr("192.0.2.45")
		_, err := migrator.Exec(ctx, `INSERT INTO fss.login_attempts(scope,key,started_at,expires_at,attempts)
			VALUES(1,$1,clock_timestamp(),clock_timestamp()+interval '15 minutes',49)`, ip.String())
		if err != nil {
			t.Fatal(err)
		}
		first, second := "absent-"+NewRequestID(), "absent-"+NewRequestID()
		if _, _, err := accounts.Login(ctx, first, "invalid password", "", ip, NewRequestID()); !errors.Is(err, auth.ErrInvalidLogin) {
			t.Fatalf("last allowed source attempt: %v", err)
		}
		var limited auth.RateLimited
		if _, _, err := auth.New(app).Login(ctx, second, "invalid password", "", ip, NewRequestID()); !errors.As(err, &limited) ||
			limited.RetryAfter < 1 || limited.RetryAfter > 900 {
			t.Fatalf("source limit lost across accounts or service instances: %v", err)
		}
		var secondAccountReserved bool
		if err := app.QueryRow(ctx,
			"SELECT EXISTS(SELECT FROM fss.login_attempts WHERE scope=2 AND key=$1)", second,
		).Scan(&secondAccountReserved); err != nil || secondAccountReserved {
			t.Fatalf("source rejection reached account reservation: %v", err)
		}
		if _, err := migrator.Exec(ctx,
			"UPDATE fss.login_attempts SET expires_at=clock_timestamp()-interval '1 second' WHERE scope=1 AND key=$1",
			ip.String(),
		); err != nil {
			t.Fatal(err)
		}
		if _, _, err := accounts.Login(ctx, second, "invalid password", "", ip, NewRequestID()); !errors.Is(err, auth.ErrInvalidLogin) {
			t.Fatalf("expired source bucket did not reopen: %v", err)
		}
	})
}

func checkSessionIdlePolicyChanges(t *testing.T, app, operator, migrator *pgxpool.Pool, list, password string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	name := "idle-policy-" + NewRequestID()
	ip := netip.MustParseAddr("192.0.2.65")
	if err := auth.ManageAccount(ctx, operator, "create", name, NewRequestID(), []byte(password), list); err != nil {
		t.Fatal(err)
	}
	limits := config.DefaultAuthLimits()
	limits.SessionIdle = 5 * time.Minute
	start := func() *auth.Service {
		t.Helper()
		accounts := auth.New(app, limits)
		if err := accounts.ApplySessionIdlePolicy(ctx); err != nil {
			t.Fatal(err)
		}
		return accounts
	}
	login := func(accounts *auth.Service) (auth.Principal, string) {
		t.Helper()
		p, token, err := accounts.Login(ctx, name, password, "", ip, NewRequestID())
		if err != nil {
			t.Fatal(err)
		}
		return p, token
	}

	accounts := start()
	expired, expiredToken := login(accounts)
	shortened, shortenedToken := login(accounts)
	active, activeToken := login(accounts)
	for _, item := range []struct{ id, age string }{
		{expired.SessionID, "6 minutes"},
		{shortened.SessionID, "3 minutes"},
		{active.SessionID, "1 minute"},
	} {
		_, err := migrator.Exec(ctx, `UPDATE fss.sessions SET created_at=statement_timestamp()-interval '10 minutes',
			last_seen_at=statement_timestamp()-$2::interval,
			idle_expires_at=statement_timestamp()-$2::interval+interval '5 minutes' WHERE id=$1`, item.id, item.age)
		if err != nil {
			t.Fatal(err)
		}
	}

	limits.SessionIdle = 2 * time.Minute
	start()
	limits.SessionIdle = 8 * time.Minute
	accounts = start()
	assertExpired := func(accounts *auth.Service, token string) {
		t.Helper()
		if _, err := accounts.Authenticate(ctx, token); !errors.Is(err, auth.ErrUnauthorized) {
			t.Fatalf("expired session was accepted: %v", err)
		}
	}
	assertExpired(accounts, expiredToken)
	assertExpired(accounts, shortenedToken)
	for _, touch := range []bool{false, true} {
		tx, err := app.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		err = accounts.AuthorizeTx(ctx, tx, shortened, touch)
		_ = tx.Rollback(ctx)
		if !errors.Is(err, auth.ErrUnauthorized) {
			t.Fatalf("transaction accepted expired session with touch=%t: %v", touch, err)
		}
	}
	if _, err := accounts.Authenticate(ctx, activeToken); err != nil {
		t.Fatalf("active session was dropped: %v", err)
	}
	var idleSeconds float64
	if err := app.QueryRow(ctx, `SELECT extract(epoch FROM idle_expires_at-last_seen_at) FROM fss.sessions WHERE id=$1`,
		active.SessionID).Scan(&idleSeconds); err != nil || idleSeconds != 480 {
		t.Fatalf("active session deadline did not adopt longer timeout: %v seconds, %v", idleSeconds, err)
	}

	sessions, err := accounts.QuerySessions(ctx, active, password, ip)
	if err != nil || len(sessions) != 1 || sessions[0].ID != active.SessionID || !sessions[0].Current {
		t.Fatalf("unexpected active sessions: %v, %v", sessions, err)
	}
	limits.MaxSessions = 2
	accounts = start()
	other, otherToken := login(accounts)
	current, currentToken := login(accounts)
	assertExpired(accounts, activeToken)
	for _, p := range []auth.Principal{expired, shortened} {
		var revoked bool
		if err := app.QueryRow(ctx, `SELECT revoked_at IS NOT NULL FROM fss.sessions WHERE id=$1`, p.SessionID).
			Scan(&revoked); err != nil || revoked {
			t.Fatalf("eviction included an expired session: %v", err)
		}
	}
	result, err := accounts.RevokeSessions(ctx, current, password, ip, NewRequestID(), nil)
	if err != nil || len(result.RevokedIDs) != 2 || !result.CurrentSessionRevoked ||
		(result.RevokedIDs[0] != other.SessionID && result.RevokedIDs[1] != other.SessionID) {
		t.Fatalf("unexpected all revocation result: %v, %v", result, err)
	}
	limits.SessionIdle = 15 * time.Minute
	accounts = start()
	for _, token := range []string{expiredToken, shortenedToken, activeToken, otherToken, currentToken} {
		assertExpired(accounts, token)
	}
	if err := accounts.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	var expiredRows int
	if err := app.QueryRow(ctx, `SELECT count(*) FROM fss.sessions WHERE id IN ($1, $2)`, expired.SessionID, shortened.SessionID).
		Scan(&expiredRows); err != nil || expiredRows != 0 {
		t.Fatalf("cleanup retained %d expired sessions: %v", expiredRows, err)
	}
}
