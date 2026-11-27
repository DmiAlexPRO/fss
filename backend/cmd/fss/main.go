package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"fss/internal/auth"
	"fss/internal/config"
	"fss/internal/httpapi"
	"fss/migrations"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, logger, os.Args[1:]); err != nil {
		var pgErr *pgconn.PgError
		var connectionError *pgconn.ConnectError
		switch {
		case errors.As(err, &pgErr):
			logger.Error("database operation failed", "sql_state", pgErr.Code)
		case errors.As(err, &connectionError):
			logger.Error("database connection failed")
		default:
			logger.Error("command failed", "error", err.Error())
		}
		os.Exit(1)
	}
}

func run(ctx context.Context, logger *slog.Logger, args []string) error {
	if len(args) == 1 {
		switch args[0] {
		case "serve":
			return serve(ctx, logger)
		case "migrate":
			return migrate(ctx)
		case "healthcheck":
			return checkHealth(ctx)
		case "bootstrap-local":
			return bootstrapLocal(ctx)
		}
	}
	if len(args) == 3 && args[0] == "account" {
		return account(ctx, args[1], args[2])
	}
	return errors.New("usage: fss serve | migrate | healthcheck | bootstrap-local | account create|reset|disable|enable|revoke LOGIN")
}

func migrate(ctx context.Context) error {
	cfg, err := config.Postgres("fss_migrator")
	if err != nil {
		return err
	}
	db := stdlib.OpenDB(*cfg.ConnConfig)
	db.SetMaxOpenConns(2)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return errors.Join(migrations.Up(ctx, db), db.Close())
}

func account(ctx context.Context, action, login string) error {
	login, valid := auth.CanonicalLogin(login)
	if !valid {
		return errors.New("invalid account login")
	}

	var secret []byte
	var blocklist string
	passwordPolicy, err := config.LoadPasswordPolicy()
	if err != nil {
		return err
	}
	switch action {
	case "create", "reset":
		var err error
		blocklist, err = config.PasswordBlocklist()
		if err != nil {
			return err
		}
		secret, err = inputPassword(ctx, os.Stdin, os.Stderr, passwordPolicy.MaxCharacters)
		if err != nil {
			return err
		}
		defer clear(secret)
	case "enable", "disable", "revoke":
	default:
		return errors.New("invalid account action")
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

	return auth.ManageAccount(
		ctx, pool, action, login, httpapi.NewRequestID(),
		secret, blocklist, passwordPolicy,
	)
}
