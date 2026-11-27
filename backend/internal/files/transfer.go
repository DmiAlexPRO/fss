package files

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"fss/internal/auth"
	"fss/internal/httpapi"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
)

const maxJSONSafeInteger = 1<<53 - 1

type DeleteError struct {
	ID   int64  `json:"id"`
	Code string `json:"code"`
}

type DeleteResult struct {
	DeletedIDs []int64       `json:"deletedIds"`
	Errors     []DeleteError `json:"errors"`
}

const massDeletionThreshold = 20

func (s *Service) delete(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.Policy.RequestTimeout())
	defer cancel()
	r = r.WithContext(ctx)

	p, ok := s.identity(w, r, true)
	if !ok {
		return
	}
	typ, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || typ != "application/json" {
		s.writeError(w, r, ErrFormat)
		return
	}

	ids, err := s.readDeleteIDs(w, r)
	if httpapi.IsBodyTooLarge(err) {
		s.writeError(w, r, errLimit)
		return
	}
	if err != nil {
		badRequest(w, r, "invalid_request", "Нужен непустой список уникальных ID файлов")
		return
	}

	hidden, err := s.hideFiles(ctx, p, ids)
	if err != nil {
		s.writeError(w, r, err)
		return
	}

	result := DeleteResult{DeletedIDs: []int64{}, Errors: []DeleteError{}}
	for _, id := range ids {
		if hidden[id] {
			result.DeletedIDs = append(result.DeletedIDs, id)
		} else {
			result.Errors = append(result.Errors, DeleteError{ID: id, Code: "not_found"})
		}
	}
	if len(result.DeletedIDs) >= massDeletionThreshold {
		s.Logger.Warn("mass deletion", "user_id", p.UserID, "count", len(result.DeletedIDs),
			"request_id", httpapi.RequestID(ctx))
	}
	httpapi.WriteJSON(w, http.StatusOK, result)
}

func (s *Service) readDeleteIDs(w http.ResponseWriter, r *http.Request) ([]int64, error) {
	body := http.MaxBytesReader(w, r.Body, int64(max(8<<10, 2+18*s.Policy.MaxDeleteIDs)))
	decoder := json.NewDecoder(body)
	var ids []int64
	if err := decoder.Decode(&ids); err != nil {
		return nil, err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			err = errors.New("trailing input")
		}
		return nil, err
	}

	if len(ids) == 0 || len(ids) > s.Policy.MaxDeleteIDs {
		return nil, errors.New("invalid number of IDs")
	}
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id < 1 || id > maxJSONSafeInteger || seen[id] {
			return nil, errors.New("invalid or duplicate ID")
		}
		seen[id] = true
	}
	return ids, nil
}

func (s *Service) hideFiles(ctx context.Context, p auth.Principal, ids []int64) (map[int64]bool, error) {
	hidden := make(map[int64]bool, len(ids))
	err := s.transaction(ctx, p, true, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `WITH hidden AS (
			UPDATE fss.file_metadata SET state='deleting',operation_request_id=$3
			WHERE owner_id=$1 AND state='ready' AND id=ANY($2::bigint[])
			RETURNING id
		)
		INSERT INTO fss.audit_events(request_id,user_id,operation,result,file_id)
		SELECT $3,$1,'delete','hidden',id FROM hidden ORDER BY id
		RETURNING file_id`, p.UserID, ids, httpapi.RequestID(ctx))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			hidden[id] = true
		}
		return rows.Err()
	})
	return hidden, err
}

type downloadFile struct {
	meta  FileMeta
	file  *os.File
	close func()
}

func (s *Service) download(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.Transfer.DownloadTimeout)
	defer cancel()
	r = r.WithContext(ctx)

	p, ok := s.identity(w, r, false)
	if !ok {
		return
	}
	id, ok := parseFileID(chi.URLParam(r, "id"))
	if !ok {
		badRequest(w, r, "invalid_request", "Некорректный ID файла")
		return
	}
	release, ok := s.slot(p.UserID, false)
	if !ok {
		rateLimit(w, r)
		return
	}
	defer release()

	requestID := httpapi.RequestID(ctx)
	var opened downloadFile
	defer s.closeDownload(id, &opened)
	err := s.openDownload(ctx, p, id, requestID, &opened)

	result := "aborted"
	if err == nil || errors.Is(err, errUnknown) {
		defer func() { s.auditDownload(ctx, p, requestID, id, result) }()
	}
	if err != nil {
		s.writeDownloadError(w, r, p.UserID, id, err)
		return
	}
	if s.streamDownload(w, r, &opened) {
		result = "completed"
	}
}

func parseFileID(raw string) (int64, bool) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 1 || id > maxJSONSafeInteger || strconv.FormatInt(id, 10) != raw {
		return 0, false
	}
	return id, true
}

func (s *Service) openDownload(ctx context.Context, p auth.Principal, id int64, requestID string, d *downloadFile) error {
	return s.transaction(ctx, p, false, func(tx pgx.Tx) error {
		var key, token string
		err := tx.QueryRow(
			ctx,
			"SELECT original_file_name,file_size,stored_file_name,ownership_token FROM fss.file_metadata"+
				" WHERE id=$1 AND owner_id=$2 AND state='ready' FOR UPDATE",
			id, p.UserID,
		).Scan(&d.meta.FileName, &d.meta.FileSize, &key, &token)
		if err != nil {
			return err
		}

		file, err := s.Storage.Read(key, token)
		if err != nil {
			return err
		}
		d.file = file
		s.mu.Lock()
		s.openDownloads[id]++
		s.mu.Unlock()
		d.close = sync.OnceFunc(func() { _ = file.Close() })

		info, err := file.Stat()
		if err != nil {
			return err
		}
		if info.Size() != d.meta.FileSize {
			return os.ErrNotExist
		}

		if err = s.Auth.AuthorizeTx(ctx, tx, p, true); err != nil {
			return err
		}
		return audit(ctx, tx, p, requestID, "download", "started", "", &id)
	})
}

func (s *Service) closeDownload(id int64, d *downloadFile) {
	if d.close == nil {
		return
	}
	d.close()
	s.mu.Lock()
	s.openDownloads[id]--
	if s.openDownloads[id] == 0 {
		delete(s.openDownloads, id)
	}
	s.mu.Unlock()
}

func (s *Service) auditDownload(ctx context.Context, p auth.Principal, requestID string, id int64, result string) {
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := audit(auditCtx, s.Pool, p, requestID, "download", result, "", &id); err != nil {
		s.Logger.Error("download audit failed", "request_id", requestID, "user_id", p.UserID,
			"file_id", id, "result", result, "error", cleanupCause(err))
	}
}

func (s *Service) writeDownloadError(w http.ResponseWriter, r *http.Request, userID, id int64, err error) {
	missing := errors.Is(err, os.ErrNotExist)
	if !missing && !errors.Is(err, pgx.ErrNoRows) {
		s.writeError(w, r, err)
		return
	}
	if missing {
		s.Logger.Error("published file bytes missing", "request_id", httpapi.RequestID(r.Context()),
			"user_id", userID, "file_id", id)
	}
	httpapi.WriteError(w, r, http.StatusNotFound, "not_found", "Файл недоступен")
}

func (s *Service) streamDownload(w http.ResponseWriter, r *http.Request, d *downloadFile) bool {
	ctx := r.Context()
	transport := w
	if wrapped, ok := w.(middleware.WrapResponseWriter); ok {
		transport = wrapped.Unwrap()
	}
	controller := http.NewResponseController(transport)
	deadline, _ := ctx.Deadline()
	if err := controller.SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.writeError(w, r, err)
		return false
	}
	defer func() { _ = controller.SetWriteDeadline(time.Time{}) }()
	stop := context.AfterFunc(ctx, d.close)
	defer stop()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(d.meta.FileSize, 10))
	w.Header().Set("Content-Disposition", attachmentDisposition(d.meta.FileName))
	w.WriteHeader(http.StatusOK)
	if n, err := io.Copy(w, d.file); err != nil || n != d.meta.FileSize {
		panic(http.ErrAbortHandler)
	}
	if err := controller.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		panic(http.ErrAbortHandler)
	}
	return true
}

func attachmentDisposition(name string) string {
	encoded := strings.ReplaceAll(url.QueryEscape(name), "+", "%20")
	return `attachment; filename="download"; filename*=UTF-8''` + encoded
}
