package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"fss/internal/auth"
	"fss/internal/config"
	"fss/internal/files"
	"fss/internal/httpapi"
	"fss/internal/storage"

	"github.com/jackc/pgx/v5/pgxpool"
)

func serve(ctx context.Context, logger *slog.Logger) error {
	cfg, err := config.LoadServer()
	if err != nil {
		return err
	}
	dbCfg, err := config.Postgres("fss_app")
	if err != nil {
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, dbCfg)
	if err != nil {
		return err
	}
	defer pool.Close()

	startup, cancelStartup := context.WithTimeout(ctx, 2*time.Minute)
	defer cancelStartup()
	if err := pool.Ping(startup); err != nil {
		return err
	}

	accounts := auth.New(pool, cfg.Auth)
	store, err := storage.Open(cfg.UploadDir, cfg.Volume)
	if err != nil {
		return err
	}
	defer func() {
		if err := store.Close(); err != nil {
			logger.Error("file storage close failed", "error_type", fmt.Sprintf("%T", err))
		}
	}()
	if err := store.Bind(startup, pool); err != nil {
		return err
	}

	fileService, err := files.New(files.Options{
		Pool:     pool,
		Auth:     accounts,
		Storage:  store,
		Policy:   cfg.FilePolicy,
		Transfer: cfg.Transfer,
		Logger:   logger,
	})
	if err != nil {
		return err
	}
	defer fileService.Close()
	if err := fileService.Recover(startup); err != nil {
		return err
	}

	var gate admission
	ready := func(ctx context.Context) bool {
		if !gate.isOpen() || !store.Ready() {
			return false
		}
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		return pool.Ping(bounded) == nil
	}
	requests, cancelRequests := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelRequests()
	api := httpapi.New(accounts, logger, cfg.PublicOrigin, cfg.FilePolicy, fileService.Register)
	server := newServer(requests, cfg, withDiagnostics(ready, gate.wrap(api)))

	local, err := listenHealth(cfg.HealthSocket)
	if err != nil {
		return err
	}
	defer func() { _ = local.Close() }()
	listener, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()

	if err := accounts.ApplySessionIdlePolicy(startup); err != nil {
		return fmt.Errorf("apply session idle policy: %w", err)
	}
	gate.open()
	go serveHealth(ctx, local, ready)
	cleanupCtx, cancelCleanup := context.WithCancel(ctx)
	defer cancelCleanup()
	go maintainAuth(cleanupCtx, accounts, logger)
	failures := make(chan error, 1)
	go func() { failures <- server.ServeTLS(listener, "", "") }()
	logger.Info("server listening")

	select {
	case <-ctx.Done():
	case err = <-failures:
	}
	gate.close()
	cancelCleanup()
	return shutdown(server, cancelRequests, &gate, err)
}

func newServer(base context.Context, cfg config.Server, handler http.Handler) *http.Server {
	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		TLSConfig:         cfg.TLS,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		BaseContext:       func(net.Listener) context.Context { return base },
		Handler:           handler,
	}
	server.Protocols = new(http.Protocols)
	server.Protocols.SetHTTP1(true)
	return server
}

func shutdown(server *http.Server, cancelRequests context.CancelFunc, gate *admission, err error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if shutdownErr := server.Shutdown(ctx); shutdownErr != nil {
		cancelRequests()
		_ = server.Close()
		if err == nil {
			err = shutdownErr
		}
	}
	gate.wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func withDiagnostics(ready func(context.Context) bool, next http.Handler) http.Handler {
	diagnostics := http.NewServeMux()
	diagnostics.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	diagnostics.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !ready(r.Context()) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/livez" || r.URL.Path == "/readyz" {
			diagnostics.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type admission struct {
	mu       sync.Mutex
	accepted atomic.Bool
	inflight sync.WaitGroup
}

func (a *admission) open() { a.accepted.Store(true) }

func (a *admission) close() {
	a.mu.Lock()
	a.accepted.Store(false)
	a.mu.Unlock()
}

func (a *admission) isOpen() bool { return a.accepted.Load() }

func (a *admission) wait() { a.inflight.Wait() }

func (a *admission) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		if !a.accepted.Load() {
			a.mu.Unlock()
			httpapi.WriteUnavailable(w, r)
			return
		}
		a.inflight.Add(1)
		a.mu.Unlock()
		defer a.inflight.Done()
		next.ServeHTTP(w, r)
	})
}

func maintainAuth(ctx context.Context, accounts *auth.Service, logger *slog.Logger) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			work, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := accounts.Cleanup(work)
			cancel()
			if err != nil && ctx.Err() == nil {
				logger.Warn("auth cleanup failed")
			}
		}
	}
}

func listenHealth(path string) (net.Listener, error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("health path exists and is not a Unix socket")
		}
		connection, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			_ = connection.Close()
			return nil, errors.New("health socket is already in use")
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, errors.New("could not verify stale health socket")
		}
		if err := os.Remove(path); err != nil {
			return nil, errors.New("could not remove stale health socket")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("could not inspect health socket")
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, errors.New("could not listen on health socket")
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		return nil, errors.New("could not restrict health socket")
	}
	return listener, nil
}

func serveHealth(ctx context.Context, listener net.Listener, ready func(context.Context) bool) {
	for {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		_ = connection.SetWriteDeadline(time.Now().Add(3 * time.Second))
		if ready(ctx) {
			_, _ = io.WriteString(connection, "ready\n")
		}
		_ = connection.Close()
	}
}

func checkHealth(ctx context.Context) error {
	path, err := config.HealthSocket()
	if err != nil {
		return err
	}
	dial := net.Dialer{Timeout: time.Second}
	connection, err := dial.DialContext(ctx, "unix", path)
	if err != nil {
		return errors.New("health socket unavailable")
	}
	defer func() { _ = connection.Close() }()
	if err := connection.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return errors.New("could not set health socket deadline")
	}
	message, err := io.ReadAll(io.LimitReader(connection, 7))
	if err != nil || string(message) != "ready\n" {
		return fmt.Errorf("server is not ready")
	}
	return nil
}
