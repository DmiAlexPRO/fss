package main

import (
	"context"
	"errors"
	"os"
	"time"

	"fss/internal/auth"
	"fss/internal/config"
	"fss/internal/httpapi"

	"github.com/jackc/pgx/v5/pgxpool"
)

func bootstrapLocal(ctx context.Context) error {
	login := os.Getenv("FSS_LOCAL_LOGIN")
	if login == "" {
		login = "local"
	}
	login, valid := auth.CanonicalLogin(login)
	if !valid {
		return errors.New("invalid local account login")
	}

	policy, err := config.LoadPasswordPolicy()
	if err != nil {
		return err
	}
	cfg, err := config.Postgres("fss_operator")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()

	var exists bool
	if err := pool.QueryRow(ctx,
		"SELECT EXISTS (SELECT 1 FROM users WHERE login = $1)", login,
	).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}

	secret, err := readLocalPassword(os.Getenv("FSS_LOCAL_PASSWORD_FILE"), 4*policy.MaxCharacters)
	if err != nil {
		return err
	}
	defer clear(secret)
	blocklist, err := config.PasswordBlocklist()
	if err != nil {
		return err
	}
	return auth.ManageAccount(
		ctx, pool, "bootstrap", login, httpapi.NewRequestID(),
		secret, blocklist, policy,
	)
}
