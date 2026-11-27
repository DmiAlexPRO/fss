package migrations

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"embed"
	"errors"
	"fmt"
	"time"

	"github.com/pressly/goose/v3"
)

//go:embed *.sql
var files embed.FS

const migrationLockID int64 = 0x4653534d49475231

func Up(ctx context.Context, db *sql.DB) (err error) {
	if db.Stats().MaxOpenConnections == 1 {
		return errors.New("migration pool must allow at least two connections")
	}
	conn, err := migrationLock(ctx, db)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, releaseMigrationLock(conn)) }()

	provider, err := goose.NewProvider(
		goose.DialectPostgres, db, files,
		goose.WithTableName("fss.goose_db_version"),
	)
	if err != nil {
		return err
	}
	_, err = provider.Up(ctx)
	return err
}

func migrationLock(ctx context.Context, db *sql.DB) (*sql.Conn, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		conn, err := db.Conn(ctx)
		if err != nil {
			return nil, err
		}
		var locked bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", migrationLockID).Scan(&locked); err != nil {
			discardConnection(conn)
			return nil, fmt.Errorf("take migration lock: %w", err)
		}
		if locked {
			return conn, nil
		}
		_ = conn.Close()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func releaseMigrationLock(conn *sql.Conn) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var unlocked bool
	err := conn.QueryRowContext(ctx, "SELECT pg_advisory_unlock($1)", migrationLockID).Scan(&unlocked)
	if err != nil || !unlocked {
		discardConnection(conn)
		if err != nil {
			return fmt.Errorf("release migration lock: %w", err)
		}
		return errors.New("migration advisory lock was already released")
	}
	return conn.Close()
}

func discardConnection(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}
