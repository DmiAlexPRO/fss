package testfault

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
)

type CommitCase struct {
	Name             string
	Committed        bool
	ConfirmationLost bool
}

func CommitCases() []CommitCase {
	return []CommitCase{
		{Name: "committed", Committed: true},
		{Name: "rolled back"},
		{Name: "committed and confirmation lost", Committed: true, ConfirmationLost: true},
		{Name: "rolled back and confirmation lost", ConfirmationLost: true},
	}
}

type CommitFault struct {
	scenario          CommitCase
	mutation          []byte
	fence             []byte
	cutConnection     atomic.Pointer[commitConn]
	wireFaultObserved atomic.Bool
	fenceOnNewSocket  atomic.Bool
	fenceCut          atomic.Bool
}

func FaultedPool(
	t *testing.T, base *pgxpool.Pool, scenario CommitCase,
	mutation, fence string,
) (*pgxpool.Pool, *CommitFault) {
	t.Helper()
	cfg := base.Config()
	cfg.MaxConns = 1
	fault := &CommitFault{scenario: scenario, mutation: []byte(mutation), fence: []byte(fence)}
	cfg.ConnConfig.AfterNetConnect = func(_ context.Context, _ *pgconn.Config, conn net.Conn) (net.Conn, error) {
		return &commitConn{Conn: conn.(*tls.Conn), fault: fault}, nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, fault
}

func (f *CommitFault) Check(t *testing.T) {
	t.Helper()
	if !f.wireFaultObserved.Load() {
		t.Fatal("did not observe the expected COMMIT wire fault")
	}
	if f.fenceOnNewSocket.Load() != (len(f.fence) != 0) || f.fenceCut.Load() != f.scenario.ConfirmationLost {
		t.Fatal("did not observe the expected write to the confirmation fence on a new TLS socket")
	}
}

func WaitForTransaction(t *testing.T, pool *pgxpool.Pool, owner int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, "SELECT id FROM fss.users WHERE id=$1 FOR UPDATE", owner); err != nil {
		t.Fatalf("wait for disconnected transaction: %v", err)
	}
}

type commitConn struct {
	*tls.Conn
	fault         *CommitFault
	mutationSeen  bool
	discardCommit atomic.Bool
}

var commitQuery, _ = (&pgproto3.Query{String: "commit"}).Encode(nil)

func (c *commitConn) Write(data []byte) (int, error) {
	f := c.fault
	if target := f.cutConnection.Load(); target != nil && target != c &&
		len(f.fence) != 0 && bytes.Contains(data, f.fence) {
		f.fenceOnNewSocket.Store(true)
		if f.scenario.ConfirmationLost && f.fenceCut.CompareAndSwap(false, true) {
			_ = c.NetConn().Close()
			return 0, net.ErrClosed
		}
	}
	if bytes.Contains(data, f.mutation) {
		c.mutationSeen = true
	}
	if !c.mutationSeen || !bytes.Equal(data, commitQuery) || !f.cutConnection.CompareAndSwap(nil, c) {
		return c.Conn.Write(data)
	}
	if f.scenario.Committed {
		c.discardCommit.Store(true)
		return c.Conn.Write(data)
	}

	prefix := data[:len(data)-1]
	n, err := c.Conn.Write(prefix)
	_ = c.NetConn().Close()
	if err == nil && n == len(prefix) {
		f.wireFaultObserved.Store(true)
	}
	return n, net.ErrClosed
}

func (c *commitConn) Read(data []byte) (int, error) {
	if !c.discardCommit.CompareAndSwap(true, false) {
		if c.fault.cutConnection.Load() == c {
			return 0, io.ErrUnexpectedEOF
		}
		return c.Conn.Read(data)
	}
	response, err := pgproto3.NewFrontend(c.Conn, io.Discard).Receive()
	_ = c.NetConn().Close()
	if completed, ok := response.(*pgproto3.CommandComplete); err == nil && ok &&
		bytes.Equal(completed.CommandTag, []byte("COMMIT")) {
		c.fault.wireFaultObserved.Store(true)
	}
	return 0, io.ErrUnexpectedEOF
}
