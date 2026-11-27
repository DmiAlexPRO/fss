package files

import (
	"os"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestCleanupCauseOmitsPathsAndDatabaseDetails(t *testing.T) {
	pathErr := &os.PathError{Op: "remove", Path: "private/object/token", Err: syscall.Errno(13)}
	if got := cleanupCause(pathErr); got != "filesystem errno 13" {
		t.Fatalf("filesystem diagnostic = %q", got)
	}

	sqlErr := &pgconn.PgError{Code: "40001", Message: "private statement details"}
	if got := cleanupCause(sqlErr); got != "postgres 40001" {
		t.Fatalf("database diagnostic = %q", got)
	}
}
