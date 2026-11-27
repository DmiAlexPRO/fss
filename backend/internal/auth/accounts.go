package auth

import (
	"context"
	"errors"
	"fmt"

	"fss/internal/config"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func ManageAccount(
	ctx context.Context, db *pgxpool.Pool, action, login, requestID string,
	secret []byte, blocklist string, policies ...config.PasswordPolicy,
) error {
	login, valid := CanonicalLogin(login)
	if !valid {
		return errors.New("invalid account login")
	}

	var hash string
	switch action {
	case "bootstrap", "create", "reset":
		if err := validateNewPassword(secret, login, blocklist, policies...); err != nil {
			return err
		}
		hash = hashPassword(secret)
	case "enable", "disable", "revoke":
	default:
		return errors.New("invalid account action")
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("open account transaction: %w", err)
	}
	defer rollback(tx)

	var id int64
	switch action {
	case "bootstrap":
		err = tx.QueryRow(ctx,
			"INSERT INTO users (login,password_hash) VALUES ($1,$2) ON CONFLICT (login) DO NOTHING RETURNING id",
			login, hash,
		).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
	case "create":
		err = tx.QueryRow(ctx,
			"INSERT INTO users (login,password_hash) VALUES ($1,$2) RETURNING id",
			login, hash,
		).Scan(&id)
	default:
		err = tx.QueryRow(ctx, "SELECT id FROM users WHERE login = $1 FOR UPDATE", login).Scan(&id)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("account does not exist")
	}
	if err != nil {
		return fmt.Errorf("lookup or create account: %w", err)
	}

	switch action {
	case "reset":
		_, err = tx.Exec(ctx,
			"UPDATE users SET password_hash = $2, credential_version = credential_version + 1 WHERE id = $1",
			id, hash,
		)
	case "enable", "disable":
		_, err = tx.Exec(ctx, `UPDATE users SET enabled = $2, credential_version = credential_version + 1
			WHERE id = $1 AND enabled IS DISTINCT FROM $2`, id, action == "enable")
	}
	if err != nil {
		return fmt.Errorf("update account: %w", err)
	}

	if action == "reset" || action == "disable" || action == "revoke" {
		if _, err := tx.Exec(ctx,
			"SELECT id FROM sessions WHERE user_id = $1 AND revoked_at IS NULL ORDER BY id FOR UPDATE",
			id,
		); err != nil {
			return fmt.Errorf("lock account sessions: %w", err)
		}
		if _, err := tx.Exec(ctx,
			"UPDATE sessions SET revoked_at = clock_timestamp() WHERE user_id = $1 AND revoked_at IS NULL",
			id,
		); err != nil {
			return fmt.Errorf("revoke account sessions: %w", err)
		}
	}

	if err := audit(ctx, tx, requestID, id, "account_"+action, ""); err != nil {
		return fmt.Errorf("audit account action: %w", err)
	}
	return commitMutation(ctx, tx)
}
