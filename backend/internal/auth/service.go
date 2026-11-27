package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"fss/internal/config"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	activeSession = "revoked_at IS NULL AND idle_expires_at > "

	dummyPassword = passwordPrefix + "AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
)

var (
	ErrUnauthorized     = errors.New("invalid or expired session")
	ErrInvalidLogin     = errors.New("invalid login or password")
	ErrReauthentication = errors.New("invalid current password")
	ErrOutcomeUnknown   = errors.New("unconfirmed transaction outcome")
	errCommitLost       = errors.New("transaction did not commit")
)

type RateLimited struct{ RetryAfter int }

func (RateLimited) Error() string { return "password attempt budget exceeded" }

type Principal struct {
	UserID            int64
	SessionID         string
	TokenHash         []byte
	CredentialVersion int64
	Login             string
}

type Service struct {
	db     *pgxpool.Pool
	slots  chan struct{}
	limits config.AuthLimits
}

func New(db *pgxpool.Pool, options ...config.AuthLimits) *Service {
	limits := config.DefaultAuthLimits()
	if len(options) > 0 {
		limits = options[0]
	}
	return &Service{db: db, slots: make(chan struct{}, limits.PasswordHashSlots), limits: limits}
}

func (s *Service) Limits() config.AuthLimits { return s.limits }

func (s *Service) idleSeconds() int { return int(s.limits.SessionIdle / time.Second) }

func (s *Service) ApplySessionIdlePolicy(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `UPDATE sessions
		SET idle_expires_at = LEAST(expires_at, last_seen_at + make_interval(secs => $1::int))
		WHERE `+activeSession+`statement_timestamp()
			AND idle_expires_at <> LEAST(expires_at, last_seen_at + make_interval(secs => $1::int))`, s.idleSeconds())
	return err
}

func tokenHash(token string) []byte {
	if len(token) != 43 {
		return nil
	}
	value, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(value) != 32 {
		return nil
	}
	sum := sha256.Sum256(value)
	return sum[:]
}

func (s *Service) Authenticate(ctx context.Context, rawToken string) (Principal, error) {
	hash := tokenHash(rawToken)
	if hash == nil {
		return Principal{}, ErrUnauthorized
	}
	p := Principal{TokenHash: hash}
	err := s.db.QueryRow(ctx, `
		SELECT sessions.user_id, sessions.id, sessions.credential_version, users.login
		FROM sessions JOIN users ON users.id = sessions.user_id
		WHERE token_hash = $1 AND enabled AND users.credential_version = sessions.credential_version
			AND `+activeSession+`statement_timestamp()`, hash).
		Scan(&p.UserID, &p.SessionID, &p.CredentialVersion, &p.Login)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrUnauthorized
	}
	return p, err
}

func (s *Service) AuthorizeTx(ctx context.Context, tx pgx.Tx, p Principal, touch bool) error {
	if _, err := tx.Exec(ctx, "SELECT id FROM users WHERE id = $1 FOR UPDATE", p.UserID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "SELECT id FROM sessions WHERE id = $1 FOR UPDATE", p.SessionID); err != nil {
		return err
	}

	condition := ` WHERE id = $1 AND user_id = $2 AND token_hash = $3 AND credential_version = $4
		AND ` + activeSession + `statement_timestamp()
		AND EXISTS (SELECT FROM users WHERE users.id = sessions.user_id AND enabled AND users.credential_version = $4)`
	query := "SELECT id FROM sessions" + condition
	args := []any{p.SessionID, p.UserID, p.TokenHash, p.CredentialVersion}
	if touch {
		query = `UPDATE sessions SET last_seen_at = GREATEST(last_seen_at, statement_timestamp()),
			idle_expires_at = LEAST(expires_at, GREATEST(last_seen_at, statement_timestamp()) + make_interval(secs => $5::int))` + condition + " RETURNING id"
		args = append(args, s.idleSeconds())
	}
	var id string
	err := tx.QueryRow(ctx, query, args...).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnauthorized
	}
	return err
}

func rollback(tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = tx.Rollback(ctx)
}

func commitMutation(ctx context.Context, tx pgx.Tx) error {
	err := tx.Commit(ctx)
	if err != nil && !errors.Is(err, pgx.ErrTxCommitRollback) {
		return fmt.Errorf("%w: %v", ErrOutcomeUnknown, err)
	}
	return err
}

func (s *Service) commitSessionMutation(
	ctx context.Context, tx pgx.Tx, userID int64, requestID, operation, sessionID string,
) error {
	err := commitMutation(ctx, tx)
	if !errors.Is(err, ErrOutcomeUnknown) {
		return err
	}

	confirmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	check, confirmErr := s.db.Begin(confirmCtx)
	if confirmErr != nil {
		return err
	}
	defer rollback(check)
	if _, confirmErr := check.Exec(confirmCtx, "SELECT id FROM users WHERE id = $1 FOR UPDATE", userID); confirmErr != nil {
		return err
	}

	var committed bool
	confirmErr = check.QueryRow(confirmCtx, `SELECT EXISTS (SELECT FROM audit_events
		WHERE request_id = $1 AND user_id = $2 AND operation = $3 AND details ->> 'sessionId' = $4)`,
		requestID, userID, operation, sessionID).Scan(&committed)
	if confirmErr != nil {
		return err
	}
	if !committed {
		return errCommitLost
	}
	return nil
}

func audit(ctx context.Context, tx pgx.Tx, requestID string, userID int64, event string, id string) error {
	_, err := tx.Exec(ctx, `INSERT INTO audit_events(request_id,user_id,operation,result,details)
		VALUES ($1,$2,$3,'success',jsonb_strip_nulls(jsonb_build_object('sessionId',NULLIF($4::text,''))))`,
		requestID, userID, event, id)
	return err
}

type credential struct {
	userID  int64
	version int64
	hash    string
	enabled bool
}

func (s *Service) checkPassword(ctx context.Context, login, secret string, ip netip.Addr) (credential, bool, error) {
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return credential{}, false, RateLimited{RetryAfter: 1}
	}

	attempts, err := s.reserveAttempts(ctx, login, ip)
	if err != nil {
		return credential{}, false, err
	}

	var c credential
	err = s.db.QueryRow(ctx, `SELECT id, credential_version, password_hash, enabled FROM users WHERE login = $1`, login).
		Scan(&c.userID, &c.version, &c.hash, &c.enabled)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return c, false, err
	}
	if !c.enabled {
		c.hash = dummyPassword
	}

	ok, err := verifyPassword([]byte(secret), c.hash)
	if err != nil {
		return c, false, err
	}
	if err := ctx.Err(); err != nil {
		return c, false, err
	}
	if !ok || !c.enabled {
		return c, false, nil
	}
	return c, true, s.releaseSuccessfulAttempt(ctx, attempts)
}

func (s *Service) Login(ctx context.Context, login, secret, oldToken string, ip netip.Addr, requestID string) (Principal, string, error) {
	c, ok, err := s.checkPassword(ctx, login, secret, ip)
	if err != nil {
		return Principal{}, "", err
	}
	if !ok {
		return Principal{}, "", ErrInvalidLogin
	}

	old, err := s.Authenticate(ctx, oldToken)
	if err != nil && !errors.Is(err, ErrUnauthorized) {
		return Principal{}, "", err
	}

	var random [32]byte
	rand.Read(random[:])
	token := base64.RawURLEncoding.EncodeToString(random[:])
	p := Principal{
		UserID:            c.userID,
		SessionID:         newSessionID(),
		TokenHash:         tokenHash(token),
		CredentialVersion: c.version,
		Login:             login,
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Principal{}, "", err
	}
	defer rollback(tx)

	users := []int64{p.UserID}
	if old.UserID != 0 && old.UserID != p.UserID {
		users = append(users, old.UserID)
		slices.Sort(users)
	}
	if _, err := tx.Exec(ctx, "SELECT id FROM users WHERE id = ANY($1) ORDER BY id FOR UPDATE", users); err != nil {
		return Principal{}, "", err
	}
	var valid bool
	err = tx.QueryRow(ctx,
		"SELECT enabled AND credential_version = $2 FROM users WHERE id = $1", p.UserID, c.version,
	).Scan(&valid)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !valid {
		return Principal{}, "", ErrInvalidLogin
	}
	if err != nil {
		return Principal{}, "", err
	}

	var now time.Time
	if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return Principal{}, "", err
	}
	if err := s.replaceSession(ctx, tx, p, old, now, requestID); err != nil {
		return Principal{}, "", err
	}
	if err := s.commitSessionMutation(ctx, tx, p.UserID, requestID, "login", p.SessionID); err != nil {
		return Principal{}, "", err
	}
	return p, token, nil
}

func (s *Service) replaceSession(ctx context.Context, tx pgx.Tx, p, old Principal, now time.Time, requestID string) error {
	rows, err := tx.Query(ctx, `WITH evicted AS (
			SELECT id FROM sessions WHERE user_id = $1 AND id IS DISTINCT FROM $3
				AND credential_version = $5 AND `+activeSession+`$2
			ORDER BY created_at DESC, id DESC OFFSET $6
		)
		SELECT sessions.id, user_id FROM sessions
		WHERE id IN (SELECT id FROM evicted) OR
			(id = $3 AND token_hash = $4 AND `+activeSession+`$2
				AND EXISTS (SELECT FROM users WHERE users.id = sessions.user_id AND enabled
					AND users.credential_version = sessions.credential_version))
		ORDER BY sessions.id FOR UPDATE`,
		p.UserID, now, nullableID(old.SessionID), old.TokenHash,
		p.CredentialVersion, s.limits.MaxSessions-1,
	)
	if err != nil {
		return err
	}
	type affectedSession struct {
		ID     string
		UserID int64
	}
	affected, err := pgx.CollectRows(rows, pgx.RowToStructByPos[affectedSession])
	if err != nil {
		return err
	}

	for _, session := range affected {
		operation := "session_eviction"
		if session.ID == old.SessionID {
			operation = "session_replacement"
		}
		if _, err := tx.Exec(ctx, "UPDATE sessions SET revoked_at = $2 WHERE id = $1", session.ID, now); err != nil {
			return err
		}
		if err := audit(ctx, tx, requestID, session.UserID, operation, session.ID); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(ctx, `INSERT INTO sessions
		(id,user_id,token_hash,credential_version,created_at,last_seen_at,expires_at,idle_expires_at)
		VALUES ($1,$2,$3,$4,$5,$5,$6,LEAST($6::timestamptz, $5::timestamptz + make_interval(secs => $7::int)))`,
		p.SessionID, p.UserID, p.TokenHash, p.CredentialVersion,
		now, now.Add(s.limits.SessionLifetime), s.idleSeconds(),
	); err != nil {
		return err
	}
	return audit(ctx, tx, requestID, p.UserID, "login", p.SessionID)
}

func nullableID(id string) *string {
	if id == "" {
		return nil
	}
	return &id
}

func (s *Service) Logout(ctx context.Context, p Principal, requestID string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)

	if err := s.AuthorizeTx(ctx, tx, p, false); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE sessions SET revoked_at = clock_timestamp() WHERE id = $1", p.SessionID); err != nil {
		return err
	}
	if err := audit(ctx, tx, requestID, p.UserID, "logout", p.SessionID); err != nil {
		return err
	}
	return s.commitSessionMutation(ctx, tx, p.UserID, requestID, "logout", p.SessionID)
}
