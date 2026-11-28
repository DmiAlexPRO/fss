package files

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"syscall"
	"time"

	"fss/internal/auth"
	"fss/internal/config"
	"fss/internal/httpapi"
	"fss/internal/storage"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var errQuota = errors.New("quota exceeded")
var errUnknown = errors.New("operation outcome unknown")
var errLimit = errors.New("file or batch limit exceeded")
var ErrFormat = errors.New("unsupported request media type")

const codeOutcomeUnknown = "operation_outcome_unknown"

type Options struct {
	Pool     *pgxpool.Pool
	Auth     *auth.Service
	Storage  *storage.Store
	Policy   config.FilePolicy
	Transfer config.TransferLimits
	Logger   *slog.Logger
}

type Service struct {
	Options
	mu                         sync.Mutex
	active                     map[string]int
	appending                  map[int64]bool
	uploads                    map[int64]int
	downloads                  map[int64]int
	openDownloads              map[int64]int
	uploadCount, downloadCount int
	wake                       chan struct{}
	cancel                     context.CancelFunc
	done                       chan struct{}
	cleanupMu                  sync.Mutex
	cleanupAfter               int64
	cleanupThrough             int64
}

type FileMeta struct {
	ID              int64     `json:"id"`
	FileName        string    `json:"fileName"`
	FileSize        int64     `json:"fileSize"`
	UploadDate      time.Time `json:"uploadDate"`
	MIMEType        string    `json:"mimeType"`
	AntivirusStatus string    `json:"antivirusStatus"`
}

type object struct {
	ID                int64
	Key, Token, Stage string
	Owner             int64
	Batch, RequestID  string
}

func New(o Options) (*Service, error) {
	if o.Pool == nil || o.Auth == nil || o.Storage == nil || o.Logger == nil {
		return nil, errors.New("incomplete file dependencies")
	}
	if o.Transfer == (config.TransferLimits{}) {
		o.Transfer = config.DefaultTransferLimits()
	}

	return &Service{
		Options:       o,
		active:        map[string]int{},
		appending:     map[int64]bool{},
		uploads:       map[int64]int{},
		downloads:     map[int64]int{},
		openDownloads: map[int64]int{},
		done:          make(chan struct{}),
		wake:          make(chan struct{}, 1),
	}, nil
}

func (s *Service) Register(r chi.Router) {
	r.Get("/api/files", s.list)
	r.Delete("/api/files", s.delete)
	r.Get("/api/files/{id}/download", s.download)
	r.Get("/api/storage", s.usage)
	r.Get("/api/uploads", s.listUploads)
	r.Post("/api/uploads", s.createUpload)
	r.Get("/api/uploads/{id}", s.getUpload)
	r.Patch("/api/uploads/{id}", s.appendUpload)
	r.Delete("/api/uploads/{id}", s.cancelUpload)
}

func (s *Service) Close() {
	if s.cancel != nil {
		s.cancel()
		<-s.done
	}
}

func (s *Service) identity(w http.ResponseWriter, r *http.Request, bind bool) (auth.Principal, bool) {
	p, err := s.Auth.Authenticate(r.Context(), httpapi.CookieToken(r))
	if err != nil {
		s.writeError(w, r, err)
		return p, false
	}
	if bind && !httpapi.RequireMatchingSession(w, r, p) {
		return p, false
	}
	return p, true
}

func (s *Service) transaction(ctx context.Context, p auth.Principal, touch bool, fn func(pgx.Tx) error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()

	if err = s.Auth.AuthorizeTx(ctx, tx, p, touch); err != nil {
		return err
	}
	if err = fn(tx); err != nil {
		return err
	}

	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("%w: %v", errUnknown, err)
	}
	return nil
}

func (s *Service) slot(user int64, upload bool) (func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	counts, total := s.downloads, &s.downloadCount
	limit, ownerLimit := s.Transfer.DownloadsGlobal, s.Transfer.DownloadsPerUser
	if upload {
		counts, total = s.uploads, &s.uploadCount
		limit, ownerLimit = s.Transfer.UploadsGlobal, s.Transfer.UploadsPerUser
	}
	if *total >= limit || counts[user] >= ownerLimit {
		return nil, false
	}

	*total++
	counts[user]++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		*total--
		counts[user]--
		if counts[user] == 0 {
			delete(counts, user)
		}
	}, true
}

func (s *Service) writeError(w http.ResponseWriter, r *http.Request, err error) string {
	status, code, message := http.StatusServiceUnavailable, "service_unavailable", "Сервис временно недоступен"
	switch {
	case errors.Is(err, auth.ErrUnauthorized):
		status, code, message = http.StatusUnauthorized, "authentication_required", "Войдите в систему"
	case errors.Is(err, errQuota):
		status, code, message = http.StatusConflict, "quota_exceeded", "Загрузка невозможна: для файлов не хватит места в хранилище"
	case errors.Is(err, errLimit):
		status, code, message = http.StatusRequestEntityTooLarge, "limit_exceeded", "Загрузка невозможна: превышен допустимый размер или количество файлов"
	case errors.Is(err, ErrFormat):
		status, code, message = http.StatusUnsupportedMediaType, "unsupported_media_type", "Тип содержимого запроса не поддерживается"
	case errors.Is(err, storage.ErrSpace), errors.Is(err, storage.ErrOwnership):
		code, message = "storage_unavailable", "Файловое хранилище временно недоступно"
	case errors.Is(err, errUnknown):
		code, message = codeOutcomeUnknown, "Результат операции неизвестен. Обновите список"
	}

	s.Logger.Warn("file operation rejected", "request_id", httpapi.RequestID(r.Context()), "code", code)
	httpapi.WriteError(w, r, status, code, message)
	return code
}

func rateLimit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Retry-After", "2")
	httpapi.WriteError(w, r, http.StatusTooManyRequests, "rate_limited", "Все доступные операции заняты. Повторите позже")
}

type auditExecutor interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func audit(ctx context.Context, db auditExecutor, p auth.Principal, requestID, operation, result, batch string, id *int64) error {
	var batchValue any
	if batch != "" {
		batchValue = batch
	}
	_, err := db.Exec(
		ctx,
		"INSERT INTO fss.audit_events(request_id,user_id,operation,result,batch_id,file_id)"+
			" VALUES($1,$2,$3,$4,$5,$6)",
		requestID,
		p.UserID,
		operation,
		result,
		batchValue,
		id,
	)
	return err
}

const metaColumns = "id,original_file_name,file_size,upload_date,mime_type,antivirus_status"

func scanFile(row pgx.Row, extra ...any) (FileMeta, error) {
	var f FileMeta
	err := row.Scan(append([]any{&f.ID, &f.FileName, &f.FileSize, &f.UploadDate, &f.MIMEType, &f.AntivirusStatus}, extra...)...)
	f.UploadDate = f.UploadDate.UTC()
	return f, err
}

func scanMeta(rows pgx.Rows) ([]FileMeta, error) {
	result := []FileMeta{}
	for rows.Next() {
		var f FileMeta
		if err := rows.Scan(&f.ID, &f.FileName, &f.FileSize, &f.UploadDate, &f.MIMEType, &f.AntivirusStatus); err != nil {
			return nil, err
		}
		f.UploadDate = f.UploadDate.UTC()
		result = append(result, f)
	}
	return result, rows.Err()
}

func (s *Service) list(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.Policy.RequestTimeout())
	defer cancel()
	r = r.WithContext(ctx)

	p, ok := s.identity(w, r, true)
	if !ok {
		return
	}

	limit, after, err := parsePageQuery(r.URL.Query(), s.Policy.FilePageSize)
	if err != nil {
		badRequest(w, r, "invalid_request", "Некорректные параметры страницы списка")
		return
	}

	var page FilePage
	err = s.transaction(ctx, p, true, func(tx pgx.Tx) error {
		var rows pgx.Rows
		var err error
		if after == nil {
			rows, err = tx.Query(ctx, listQuery+listOrder, p.UserID, limit+1)
		} else {
			rows, err = tx.Query(ctx, listQuery+" AND (upload_date,id)<($3,$4)"+listOrder,
				p.UserID, limit+1, after.UploadDate, after.ID)
		}
		if err != nil {
			return err
		}
		defer rows.Close()
		page.Items, err = scanMeta(rows)
		return err
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = encodeCursor(pageKey{last.UploadDate, last.ID})
	}
	httpapi.WriteJSON(w, http.StatusOK, page)
}

const listQuery = "SELECT " + metaColumns + " FROM fss.file_metadata WHERE owner_id=$1 AND state='ready'"
const listOrder = " ORDER BY upload_date DESC,id DESC LIMIT $2"

type storageUsage struct {
	UsedBytes      int64 `json:"usedBytes"`
	UsedFiles      int64 `json:"usedFiles"`
	ReleasingBytes int64 `json:"releasingBytes"`
	ReleasingFiles int64 `json:"releasingFiles"`
	QuotaBytes     int64 `json:"quotaBytes"`
	QuotaFiles     int   `json:"quotaFiles"`
}

const quotaRows = " FROM fss.file_metadata WHERE owner_id=$1 AND disk_stage<>'bytes_removed'"
const quotaBytes = "COALESCE(sum(reserved_bytes),0)"

func (s *Service) usage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.Policy.RequestTimeout())
	defer cancel()
	r = r.WithContext(ctx)

	p, ok := s.identity(w, r, true)
	if !ok {
		return
	}

	result := storageUsage{QuotaBytes: s.Policy.QuotaBytes, QuotaFiles: s.Policy.QuotaFiles}

	err := s.transaction(ctx, p, false, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT "+quotaBytes+",count(*),"+
			"COALESCE(sum(reserved_bytes) FILTER (WHERE state='deleting'),0),count(*) FILTER (WHERE state='deleting')"+quotaRows,
			p.UserID).Scan(&result.UsedBytes, &result.UsedFiles, &result.ReleasingBytes, &result.ReleasingFiles)
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	httpapi.WriteJSON(w, http.StatusOK, result)
}

func (s *Service) publicationOutcome(owner int64, batch string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id int64
	if err = tx.QueryRow(ctx, "SELECT id FROM fss.users WHERE id=$1 FOR UPDATE", owner).Scan(&id); err != nil {
		return false, err
	}

	var published bool
	err = tx.QueryRow(
		ctx,
		"SELECT EXISTS(SELECT 1 FROM fss.audit_events"+
			" WHERE batch_id=$1 AND operation='upload' AND result='published')",
		batch,
	).Scan(&published)
	return published, err
}

const staleUpload = "(received_bytes IS NULL OR disk_stage='reserved' OR upload_expires_at<=statement_timestamp())"

func abandonPending(ctx context.Context, db auditExecutor, batch *string) error {
	_, err := db.Exec(ctx, `WITH hidden AS (
		UPDATE fss.file_metadata SET state='deleting'
		WHERE state='pending' AND (batch_id=$1 OR ($1::uuid IS NULL AND `+staleUpload+`))
		RETURNING owner_id,batch_id,operation_request_id,upload_expires_at<=statement_timestamp() AS expired
	)
	INSERT INTO fss.audit_events(request_id,user_id,operation,result,batch_id,details)
	SELECT DISTINCT COALESCE(operation_request_id,''),owner_id,'upload','interrupted',batch_id,
		jsonb_build_object('reason',CASE WHEN expired THEN 'expired' ELSE 'interrupted_upload' END)
	FROM hidden WHERE NOT EXISTS (
		SELECT FROM fss.audit_events WHERE audit_events.batch_id=hidden.batch_id
		AND operation='upload' AND result IN ('rejected','outcome_unknown','interrupted')
	)`, batch)
	return err
}

func (s *Service) abandon(parent context.Context, batch string, owner int64, requestID string) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	tx, err := s.Pool.Begin(ctx)
	if err == nil {
		defer func() { _ = tx.Rollback(ctx) }()
		var id int64
		err = tx.QueryRow(ctx, "SELECT id FROM fss.users WHERE id=$1 FOR UPDATE", owner).Scan(&id)
		if err == nil {
			err = abandonPending(ctx, tx, &batch)
		}
		if err == nil {
			err = tx.Commit(ctx)
		}
	}
	if err != nil {
		s.Logger.Error("batch reconciliation deferred", "request_id", requestID, "user_id", owner, "batch_id", batch, "error", cleanupCause(err))
	}
}

func (s *Service) Recover(ctx context.Context) error {
	if err := abandonPending(ctx, s.Pool, nil); err != nil {
		return err
	}
	if err := s.cleanup(ctx); err != nil {
		return err
	}

	background, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	go func() {
		defer close(s.done)
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-background.Done():
				return
			case <-ticker.C:
			case <-s.wake:
			}
			cleanCtx, c := context.WithTimeout(background, 30*time.Second)
			err := s.reconcile(cleanCtx)
			for err == nil && s.cleanupUnfinished() {
				err = s.cleanup(cleanCtx)
			}
			if err != nil {
				s.Logger.Error("file cleanup deferred", "error", cleanupCause(err))
			}
			c()
		}
	}()
	return nil
}

func (s *Service) wakeCleanup() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) cleanupUnfinished() bool {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	return s.cleanupThrough != 0
}

const pendingBatches = "SELECT DISTINCT batch_id,owner_id,COALESCE(operation_request_id,'') FROM fss.file_metadata" +
	" WHERE state='pending' AND " + staleUpload
const cleanupBatch = "SELECT id,stored_file_name,ownership_token,disk_stage,owner_id,batch_id,COALESCE(operation_request_id,'') FROM fss.file_metadata" +
	" WHERE state='deleting' AND id>$1 AND id<=$2 ORDER BY id LIMIT 100"

func (s *Service) reconcile(ctx context.Context) error {
	rows, err := s.Pool.Query(ctx, pendingBatches)
	if err != nil {
		return err
	}

	type batch struct {
		id, requestID string
		owner         int64
	}
	var pending []batch
	for rows.Next() {
		var b batch
		if err = rows.Scan(&b.id, &b.owner, &b.requestID); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, b)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}

	for _, b := range pending {
		s.mu.Lock()
		active := s.active[b.id] > 0
		s.mu.Unlock()
		if !active {
			s.abandon(ctx, b.id, b.owner, b.requestID)
		}
	}
	return s.cleanup(ctx)
}

func (s *Service) cleanup(ctx context.Context) error {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()

	if s.cleanupThrough == 0 {
		if err := s.Pool.QueryRow(
			ctx,
			"SELECT COALESCE(max(id),0) FROM fss.file_metadata WHERE state='deleting'",
		).Scan(&s.cleanupThrough); err != nil {
			return err
		}
		if s.cleanupThrough == 0 {
			return nil
		}
	}

	rows, err := s.Pool.Query(ctx, cleanupBatch, s.cleanupAfter, s.cleanupThrough)
	if err != nil {
		return err
	}
	var objects []object
	for rows.Next() {
		var o object
		if err = rows.Scan(&o.ID, &o.Key, &o.Token, &o.Stage, &o.Owner, &o.Batch, &o.RequestID); err != nil {
			rows.Close()
			return err
		}
		objects = append(objects, o)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}

	for _, o := range objects {
		s.cleanupAfter = o.ID
		s.mu.Lock()
		busy := s.openDownloads[o.ID] > 0 || s.appending[o.ID]
		s.mu.Unlock()
		if busy {
			continue
		}

		if o.Stage != "bytes_removed" {
			if err = s.Storage.RemoveData(o.Key, o.Token, o.Stage == "reserved"); err != nil {
				if errors.Is(err, storage.ErrUnowned) && o.Stage == "reserved" {
					if err = s.recordCleanupProblem(ctx, o, "preserved", err); err != nil {
						return err
					}
					if _, err = s.Pool.Exec(
						ctx,
						"DELETE FROM fss.file_metadata WHERE id=$1 AND state='deleting' AND disk_stage='reserved'",
						o.ID,
					); err != nil {
						return err
					}
					continue
				}
				if err = s.recordCleanupProblem(ctx, o, "failed", err); err != nil {
					return err
				}
				continue
			}

			tag, err := s.Pool.Exec(
				ctx,
				"UPDATE fss.file_metadata SET disk_stage='bytes_removed',reserved_bytes=0"+
					" WHERE id=$1 AND state='deleting' AND disk_stage IN ($2,'bytes_removed')",
				o.ID, o.Stage,
			)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				continue
			}
			o.Stage = "bytes_removed"
		}

		if err = s.Storage.FinishRemove(o.Key, o.Token); err != nil {
			if err = s.recordCleanupProblem(ctx, o, "failed", err); err != nil {
				return err
			}
			continue
		}
		if _, err = s.Pool.Exec(
			ctx,
			"DELETE FROM fss.file_metadata WHERE id=$1 AND state='deleting' AND disk_stage='bytes_removed'",
			o.ID,
		); err != nil {
			return err
		}
	}

	if len(objects) < 100 || s.cleanupAfter == s.cleanupThrough {
		s.cleanupAfter, s.cleanupThrough = 0, 0
	}
	return nil
}

func (s *Service) recordCleanupProblem(ctx context.Context, o object, result string, failure error) error {
	reason := cleanupCause(failure)
	tag, err := s.Pool.Exec(ctx, `INSERT INTO fss.audit_events(request_id,user_id,operation,result,batch_id,file_id,details)
		VALUES ($1,$2,'file_cleanup',$3,$4,$5,jsonb_build_object('stage',$6::text,'reason',$7::text)) ON CONFLICT DO NOTHING`,
		o.RequestID, o.Owner, result, o.Batch, o.ID, o.Stage, reason)
	if err != nil || tag.RowsAffected() == 1 {
		level := slog.LevelError
		if err == nil && result == "preserved" {
			level = slog.LevelWarn
		}
		s.Logger.Log(ctx, level, "file cleanup requires inspection", "request_id", o.RequestID,
			"user_id", o.Owner, "batch_id", o.Batch, "file_id", o.ID, "result", result, "stage", o.Stage, "reason", reason)
	}
	return err
}

func cleanupCause(err error) string {
	var errno syscall.Errno
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &errno):
		return fmt.Sprintf("filesystem errno %d", errno)
	case errors.As(err, &pgErr):
		return "postgres " + pgErr.Code
	case errors.Is(err, storage.ErrOwnership):
		return "ownership verification failed"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return fmt.Sprintf("%T", err)
	}
}
