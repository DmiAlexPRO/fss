package auth

import (
	"bytes"
	"context"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
)

type SessionSummary struct {
	ID         string    `json:"id"`
	Current    bool      `json:"current"`
	CreatedAt  time.Time `json:"createdAt"`
	LastSeenAt time.Time `json:"lastSeenAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

type SessionNotFound struct {
	ID   string `json:"id"`
	Code string `json:"code"`
}

type RevocationResult struct {
	RevokedIDs            []string          `json:"revokedIds"`
	Errors                []SessionNotFound `json:"errors"`
	CurrentSessionRevoked bool              `json:"currentSessionRevoked"`
}

func (s *Service) withReauthentication(
	ctx context.Context, p Principal, secret string, ip netip.Addr,
	operation func(pgx.Tx, []SessionSummary) error,
) error {
	c, correct, err := s.checkPassword(ctx, p.Login, secret, ip)
	if err != nil {
		return err
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if _, err := tx.Exec(ctx, "SELECT id FROM users WHERE id = $1 FOR UPDATE", p.UserID); err != nil {
		return err
	}

	rows, err := tx.Query(ctx, `SELECT id, token_hash, created_at, last_seen_at, expires_at
		FROM sessions WHERE user_id = $1 AND credential_version = $2
			AND `+activeSession+`statement_timestamp()
			AND EXISTS (SELECT FROM users WHERE id = $1 AND enabled AND credential_version = $2)
		ORDER BY sessions.id FOR UPDATE`, p.UserID, p.CredentialVersion)
	if err != nil {
		return err
	}

	sessions := make([]SessionSummary, 0, s.limits.MaxSessions)
	foundCurrent := false
	for rows.Next() {
		var summary SessionSummary
		var hash []byte
		if err := rows.Scan(&summary.ID, &hash, &summary.CreatedAt, &summary.LastSeenAt, &summary.ExpiresAt); err != nil {
			rows.Close()
			return err
		}
		summary.Current = summary.ID == p.SessionID && bytes.Equal(hash, p.TokenHash)
		foundCurrent = foundCurrent || summary.Current
		summary.CreatedAt = summary.CreatedAt.UTC()
		summary.LastSeenAt = summary.LastSeenAt.UTC()
		summary.ExpiresAt = summary.ExpiresAt.UTC()
		sessions = append(sessions, summary)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	if !foundCurrent || c.userID != p.UserID || c.version != p.CredentialVersion || !c.enabled {
		return ErrUnauthorized
	}
	if !correct {
		return ErrReauthentication
	}
	return operation(tx, sessions)
}

func (s *Service) QuerySessions(ctx context.Context, p Principal, secret string, ip netip.Addr) ([]SessionSummary, error) {
	var sessions []SessionSummary
	err := s.withReauthentication(ctx, p, secret, ip, func(_ pgx.Tx, active []SessionSummary) error {
		sessions = active
		return nil
	})
	return sessions, err
}

func (s *Service) RevokeSessions(
	ctx context.Context, p Principal, secret string, ip netip.Addr,
	requestID string, selected []string,
) (RevocationResult, error) {
	result := RevocationResult{
		RevokedIDs: []string{},
		Errors:     []SessionNotFound{},
	}
	err := s.withReauthentication(ctx, p, secret, ip, func(tx pgx.Tx, active []SessionSummary) error {
		activeIDs := make(map[string]bool, len(active))
		for _, session := range active {
			activeIDs[session.ID] = true
			if selected == nil {
				result.RevokedIDs = append(result.RevokedIDs, session.ID)
			}
		}
		for _, id := range selected {
			if activeIDs[id] {
				result.RevokedIDs = append(result.RevokedIDs, id)
			} else {
				result.Errors = append(result.Errors, SessionNotFound{ID: id, Code: "not_found"})
			}
		}

		for _, id := range result.RevokedIDs {
			if _, err := tx.Exec(ctx, "UPDATE sessions SET revoked_at = clock_timestamp() WHERE id = $1", id); err != nil {
				return err
			}
			if err := audit(ctx, tx, requestID, p.UserID, "session_revocation", id); err != nil {
				return err
			}
			result.CurrentSessionRevoked = result.CurrentSessionRevoked || id == p.SessionID
		}

		if err := audit(ctx, tx, requestID, p.UserID, "sessions_revoke", p.SessionID); err != nil {
			return err
		}
		return s.commitSessionMutation(ctx, tx, p.UserID, requestID, "sessions_revoke", p.SessionID)
	})
	return result, err
}
