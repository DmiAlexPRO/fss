package files

import (
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"mime"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"time"

	"fss/internal/auth"
	"fss/internal/httpapi"
	"fss/internal/storage"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
)

const (
	uploadContentType = "application/offset+octet-stream"
	uploadBlockBytes  = 1 << 20
	uploadRequestMax  = 16 << 10
)

var (
	fingerprintPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	errOffset          = errors.New("upload offset mismatch")
	errBusy            = errors.New("upload is being written")
)

type Upload struct {
	ID            int64      `json:"id"`
	FileName      string     `json:"fileName"`
	FileSize      int64      `json:"fileSize"`
	ReceivedBytes int64      `json:"receivedBytes"`
	Fingerprint   string     `json:"fingerprint"`
	ExpiresAt     *time.Time `json:"expiresAt,omitempty"`
	File          *FileMeta  `json:"file,omitempty"`
}

type pendingUpload struct {
	object
	Name        string
	Size        int64
	Received    int64
	HashState   []byte
	Fingerprint string
	Expires     time.Time
}

func (u pendingUpload) status() Upload {
	expires := u.Expires.UTC()
	return Upload{
		ID:            u.ID,
		FileName:      u.Name,
		FileSize:      u.Size,
		ReceivedBytes: u.Received,
		Fingerprint:   u.Fingerprint,
		ExpiresAt:     &expires,
	}
}

type uploadReader struct {
	reader     io.Reader
	controller *http.ResponseController
	deadline   time.Time
	idle       time.Duration
}

func (r uploadReader) Read(b []byte) (int, error) {
	deadline := time.Now().Add(r.idle)
	if r.deadline.Before(deadline) {
		deadline = r.deadline
	}
	if err := r.controller.SetReadDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, err
	}
	return r.reader.Read(b)
}

type uploadRequest struct {
	FileName    string `json:"fileName"`
	FileSize    *int64 `json:"fileSize"`
	Fingerprint string `json:"fingerprint"`
}

const pendingColumns = "id,batch_id,original_file_name,file_size,received_bytes,hash_state,client_fingerprint," +
	"upload_expires_at,stored_file_name,ownership_token,COALESCE(operation_request_id,'')"

const activePending = " AND state='pending' AND disk_stage='owned' AND received_bytes IS NOT NULL" +
	" AND upload_expires_at>statement_timestamp()"

func scanPending(row pgx.Row, owner int64) (pendingUpload, error) {
	u := pendingUpload{object: object{Owner: owner, Stage: "owned"}}
	err := row.Scan(&u.ID, &u.Batch, &u.Name, &u.Size, &u.Received, &u.HashState, &u.Fingerprint,
		&u.Expires, &u.Key, &u.Token, &u.RequestID)
	return u, err
}

func (s *Service) listUploads(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.Policy.RequestTimeout())
	defer cancel()
	r = r.WithContext(ctx)

	p, ok := s.identity(w, r, true)
	if !ok {
		return
	}
	result := []Upload{}
	err := s.transaction(ctx, p, false, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			"SELECT "+pendingColumns+" FROM fss.file_metadata WHERE owner_id=$1"+activePending+" ORDER BY id",
			p.UserID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			u, err := scanPending(rows, p.UserID)
			if err != nil {
				return err
			}
			result = append(result, u.status())
		}
		return rows.Err()
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	httpapi.WriteJSON(w, http.StatusOK, result)
}

func (s *Service) getUpload(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.Policy.RequestTimeout())
	defer cancel()
	r = r.WithContext(ctx)

	p, ok := s.identity(w, r, true)
	if !ok {
		return
	}
	id, ok := parseFileID(chi.URLParam(r, "id"))
	if !ok {
		badRequest(w, r, "invalid_request", "Некорректный ID загрузки")
		return
	}

	var result Upload
	err := s.transaction(ctx, p, false, func(tx pgx.Tx) error {
		u, err := scanPending(tx.QueryRow(ctx,
			"SELECT "+pendingColumns+" FROM fss.file_metadata WHERE id=$1 AND owner_id=$2"+activePending,
			id, p.UserID), p.UserID)
		if err == nil {
			result = u.status()
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		meta, err := scanFile(tx.QueryRow(ctx,
			"SELECT "+metaColumns+",client_fingerprint FROM fss.file_metadata"+
				" WHERE id=$1 AND owner_id=$2 AND state='ready' AND client_fingerprint IS NOT NULL",
			id, p.UserID), &result.Fingerprint)
		if err != nil {
			return err
		}
		result.ID, result.FileName, result.FileSize, result.ReceivedBytes = meta.ID, meta.FileName, meta.FileSize, meta.FileSize
		result.File = &meta
		return nil
	})
	if err != nil {
		s.writeUploadError(w, r, err)
		return
	}
	httpapi.WriteJSON(w, http.StatusOK, result)
}

func (s *Service) createUpload(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.Policy.RequestTimeout())
	defer cancel()
	r = r.WithContext(ctx)

	p, ok := s.identity(w, r, true)
	if !ok {
		return
	}
	requestID := httpapi.RequestID(ctx)
	req, failure := s.readUploadRequest(w, r)
	if failure != "" {
		s.recordUploadFailure(ctx, p.UserID, requestID, "", 0, failure)
		return
	}

	batch := storage.RandomUUID()
	s.setActive(batch, true)
	defer s.setActive(batch, false)

	u, err := s.reserveUpload(ctx, p, batch, req)
	if err == nil {
		err = s.prepareObject(ctx, p, u.object)
	}
	if err == nil && u.Size == 0 {
		var meta FileMeta
		if meta, err = s.publishUpload(ctx, p, u); err == nil {
			result := u.status()
			result.File = &meta
			httpapi.WriteJSON(w, http.StatusCreated, result)
			return
		}
	}
	if err != nil {
		code := s.writeError(w, r, err)
		s.recordUploadFailure(ctx, p.UserID, requestID, batch, u.ID, code)
		if u.ID != 0 && code != codeOutcomeUnknown {
			s.discard(batch, p.UserID, requestID)
		}
		return
	}
	httpapi.WriteJSON(w, http.StatusCreated, u.status())
}

func (s *Service) readUploadRequest(w http.ResponseWriter, r *http.Request) (uploadRequest, string) {
	var req uploadRequest
	typ, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || typ != "application/json" {
		return req, s.writeError(w, r, ErrFormat)
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, uploadRequestMax))
	decoder.DisallowUnknownFields()
	err = decoder.Decode(&req)
	if err == nil {
		if extra := decoder.Decode(&struct{}{}); extra != io.EOF {
			err = errors.New("trailing input")
		}
	}
	switch {
	case httpapi.IsBodyTooLarge(err):
		return req, s.writeError(w, r, errLimit)
	case err != nil || req.FileSize == nil || *req.FileSize < 0 || !fingerprintPattern.MatchString(req.Fingerprint):
		return req, badRequest(w, r, "invalid_request", "Нужны имя файла, размер и отпечаток")
	case ValidateFilename(req.FileName, s.Policy.MaxFilenameBytes) != nil:
		return req, badRequest(w, r, "invalid_filename", "Недопустимое имя файла")
	case *req.FileSize > s.Policy.MaxFileBytes:
		return req, s.writeError(w, r, errLimit)
	}
	return req, ""
}

func (s *Service) checkCapacity(ctx context.Context, size int64) error {
	var outstanding int64
	if err := s.Pool.QueryRow(ctx,
		"SELECT COALESCE(sum(file_size-received_bytes),0) FROM fss.file_metadata"+
			" WHERE state='pending' AND received_bytes IS NOT NULL",
	).Scan(&outstanding); err != nil {
		return err
	}
	release, err := s.Storage.Reserve(outstanding + size)
	if err != nil {
		return err
	}
	release()
	return nil
}

func (s *Service) reserveUpload(ctx context.Context, p auth.Principal, batch string, req uploadRequest) (pendingUpload, error) {
	u := pendingUpload{
		object: object{
			Key:       storage.RandomKey(),
			Token:     storage.RandomKey(),
			Owner:     p.UserID,
			Stage:     "reserved",
			Batch:     batch,
			RequestID: httpapi.RequestID(ctx),
		},
		Name:        req.FileName,
		Size:        *req.FileSize,
		Fingerprint: req.Fingerprint,
	}
	state, err := sha256.New().(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return u, err
	}
	u.HashState = state
	if err = s.checkCapacity(ctx, u.Size); err != nil {
		return u, err
	}

	err = s.transaction(ctx, p, true, func(tx pgx.Tx) error {
		var files, used int64
		if err := tx.QueryRow(ctx, "SELECT count(*),"+quotaBytes+quotaRows, p.UserID).Scan(&files, &used); err != nil {
			return err
		}
		if files >= int64(s.Policy.QuotaFiles) || u.Size > s.Policy.QuotaBytes-used {
			return errQuota
		}
		if err := tx.QueryRow(ctx,
			"INSERT INTO fss.file_metadata(owner_id,batch_id,original_file_name,stored_file_name,ownership_token,"+
				"state,disk_stage,operation_request_id,file_size,reserved_bytes,received_bytes,hash_state,client_fingerprint,upload_expires_at)"+
				" VALUES($1,$2,$3,$4,$5,'pending','reserved',NULLIF($6,''),$7,$7,0,$8,$9,"+
				"statement_timestamp()+make_interval(secs=>$10::int))"+
				" RETURNING id,upload_expires_at",
			p.UserID, batch, u.Name, u.Key, u.Token, u.RequestID, u.Size, u.HashState, u.Fingerprint,
			s.Policy.UploadExpirySeconds,
		).Scan(&u.ID, &u.Expires); err != nil {
			return err
		}
		return audit(ctx, tx, p, u.RequestID, "upload", "started", batch, &u.ID)
	})
	return u, err
}

func (s *Service) prepareObject(ctx context.Context, p auth.Principal, obj object) error {
	releaseObject, err := s.Storage.ReserveObject()
	if err != nil {
		return err
	}
	defer releaseObject()
	if err = s.Storage.CreateObject(obj.Key, obj.Token); err != nil {
		return err
	}

	err = s.transaction(ctx, p, false, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			"UPDATE fss.file_metadata SET disk_stage='owned' WHERE id=$1 AND state='pending' AND disk_stage='reserved'",
			obj.ID)
		if err == nil && tag.RowsAffected() != 1 {
			return storage.ErrOwnership
		}
		return err
	})
	if err != nil {
		return err
	}
	f, err := s.Storage.CreateData(obj.Key, obj.Token)
	if err != nil {
		return err
	}
	if err = errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	return s.Storage.SyncObject(obj.Key, obj.Token)
}

func (s *Service) appendUpload(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.Policy.UploadTimeout())
	defer cancel()
	r = r.WithContext(ctx)

	p, ok := s.identity(w, r, true)
	if !ok {
		return
	}
	id, ok := parseFileID(chi.URLParam(r, "id"))
	if !ok {
		badRequest(w, r, "invalid_request", "Некорректный ID загрузки")
		return
	}
	offset, ok := s.parseAppendHeaders(w, r)
	if !ok {
		return
	}

	release, ok := s.slot(p.UserID, true)
	if !ok {
		rateLimit(w, r)
		return
	}
	defer release()
	if !s.beginAppend(id) {
		s.writeUploadError(w, r, errBusy)
		return
	}
	defer s.endAppend(id)

	var u pendingUpload
	err := s.transaction(ctx, p, true, func(tx pgx.Tx) error {
		var err error
		u, err = scanPending(tx.QueryRow(ctx,
			"SELECT "+pendingColumns+" FROM fss.file_metadata WHERE id=$1 AND owner_id=$2"+activePending+" FOR UPDATE",
			id, p.UserID), p.UserID)
		return err
	})
	switch {
	case err != nil:
	case offset != u.Received:
		err = errOffset
	case offset+r.ContentLength > u.Size:
		err = errLimit
	}
	if err != nil {
		s.writeUploadError(w, r, err)
		return
	}

	s.setActive(u.Batch, true)
	defer s.setActive(u.Batch, false)
	if err = s.writeUpload(w, r, &u); err != nil {
		code := s.uploadReadError(w, r, err)
		s.recordUploadFailure(ctx, p.UserID, httpapi.RequestID(ctx), u.Batch, u.ID, code)
		return
	}

	result := u.status()
	if u.Received == u.Size {
		meta, err := s.publishUpload(ctx, p, u)
		if err != nil {
			code := s.writeError(w, r, err)
			s.recordUploadFailure(ctx, p.UserID, httpapi.RequestID(ctx), u.Batch, u.ID, code)
			return
		}
		result.File = &meta
	}
	httpapi.WriteJSON(w, http.StatusOK, result)
}

func (s *Service) parseAppendHeaders(w http.ResponseWriter, r *http.Request) (int64, bool) {
	typ, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || typ != uploadContentType {
		s.writeError(w, r, ErrFormat)
		return 0, false
	}
	values := r.Header.Values("Upload-Offset")
	if len(values) != 1 {
		badRequest(w, r, "invalid_request", "Нужен заголовок Upload-Offset")
		return 0, false
	}
	offset, err := strconv.ParseInt(values[0], 10, 64)
	if err != nil || offset < 0 || strconv.FormatInt(offset, 10) != values[0] {
		badRequest(w, r, "invalid_request", "Некорректный Upload-Offset")
		return 0, false
	}
	if r.ContentLength < 0 {
		httpapi.WriteError(w, r, http.StatusLengthRequired, "length_required", "Нужен Content-Length")
		return 0, false
	}
	if r.ContentLength > s.Policy.UploadChunkBytes {
		s.writeError(w, r, errLimit)
		return 0, false
	}
	return offset, true
}

func restoreHash(state []byte) (hash.Hash, error) {
	h := sha256.New()
	if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(state); err != nil {
		return nil, fmt.Errorf("%w: hash state", storage.ErrOwnership)
	}
	return h, nil
}

func (s *Service) writeUpload(w http.ResponseWriter, r *http.Request, u *pendingUpload) error {
	length := r.ContentLength
	if length == 0 {
		return nil
	}
	h, err := restoreHash(u.HashState)
	if err != nil {
		return err
	}
	f, err := s.Storage.OpenData(u.Key, u.Token)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err = f.Truncate(u.Received); err != nil {
		return err
	}
	if _, err = f.Seek(u.Received, io.SeekStart); err != nil {
		return err
	}

	deadline, _ := r.Context().Deadline()
	stream := uploadReader{
		reader:     http.MaxBytesReader(w, r.Body, length),
		controller: http.NewResponseController(w),
		deadline:   deadline,
		idle:       s.Transfer.UploadReadTimeout,
	}
	block := make([]byte, min(uploadBlockBytes, length))
	var written int64
	var failure error
	for written < length && failure == nil {
		n, readErr := io.ReadFull(stream, block[:min(int64(len(block)), length-written)])
		if n > 0 {
			if err := s.writeBlock(f, block[:n]); err != nil {
				failure = err
				break
			}
			h.Write(block[:n])
			written += int64(n)
		}
		failure = readErr
	}
	if written == 0 {
		return failure
	}
	if err = f.Sync(); err != nil {
		return err
	}
	return errors.Join(failure, s.commitProgress(r.Context(), u, written, h))
}

func (s *Service) writeBlock(f *os.File, block []byte) error {
	release, err := s.Storage.Reserve(int64(len(block)))
	if err != nil {
		return err
	}
	defer release()
	n, err := f.Write(block)
	if err == nil && n != len(block) {
		err = io.ErrShortWrite
	}
	return err
}

func (s *Service) ownerTransaction(ctx context.Context, owner int64, fn func(pgx.Tx) error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()
	if _, err = tx.Exec(ctx, "SELECT id FROM fss.users WHERE id=$1 FOR UPDATE", owner); err != nil {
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

func (s *Service) commitProgress(parent context.Context, u *pendingUpload, written int64, h hash.Hash) error {
	state, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
	defer cancel()
	return s.ownerTransaction(ctx, u.Owner, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			"UPDATE fss.file_metadata SET received_bytes=received_bytes+$1,hash_state=$2,"+
				"upload_expires_at=statement_timestamp()+make_interval(secs=>$3::int)"+
				" WHERE id=$4 AND owner_id=$5 AND state='pending' AND disk_stage='owned' AND received_bytes=$6"+
				" RETURNING received_bytes,upload_expires_at",
			written, state, s.Policy.UploadExpirySeconds, u.ID, u.Owner, u.Received,
		).Scan(&u.Received, &u.Expires)
		if errors.Is(err, pgx.ErrNoRows) {
			return storage.ErrOwnership
		}
		u.HashState = state
		return err
	})
}

func (s *Service) detectMIME(u pendingUpload) (string, error) {
	f, err := s.Storage.Read(u.Key, u.Token)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if info.Size() != u.Size {
		return "", storage.ErrOwnership
	}
	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", err
	}
	if n == 0 {
		return "application/octet-stream", nil
	}
	return http.DetectContentType(head[:n]), nil
}

func (s *Service) publishUpload(ctx context.Context, p auth.Principal, u pendingUpload) (FileMeta, error) {
	h, err := restoreHash(u.HashState)
	if err != nil {
		return FileMeta{}, err
	}
	mimeType, err := s.detectMIME(u)
	if err != nil {
		return FileMeta{}, err
	}
	if err = s.Storage.SyncObject(u.Key, u.Token); err != nil {
		return FileMeta{}, err
	}

	var meta FileMeta
	err = s.transaction(ctx, p, true, func(tx pgx.Tx) error {
		meta, err = scanFile(tx.QueryRow(ctx,
			"UPDATE fss.file_metadata SET state='ready',upload_date=transaction_timestamp(),mime_type=$1,sha256=$2,"+
				"antivirus_status='not_scanned',hash_state=NULL,upload_expires_at=NULL"+
				" WHERE id=$3 AND owner_id=$4 AND state='pending' AND disk_stage='owned' AND received_bytes=file_size"+
				" RETURNING "+metaColumns,
			mimeType, h.Sum(nil), u.ID, p.UserID))
		if errors.Is(err, pgx.ErrNoRows) {
			return storage.ErrOwnership
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO fss.audit_events(request_id,user_id,operation,result,batch_id,file_id,details)
			VALUES($1,$2,'upload','published',$3,$4,jsonb_build_object('antivirusMode',$5::text,'antivirusStatus',$6::text))`,
			httpapi.RequestID(ctx), p.UserID, u.Batch, u.ID, s.Policy.AntivirusMode, meta.AntivirusStatus)
		return err
	})
	if !errors.Is(err, errUnknown) {
		return meta, err
	}

	published, checkErr := s.publicationOutcome(p.UserID, u.Batch)
	switch {
	case checkErr != nil:
		return FileMeta{}, errUnknown
	case published:
		return meta, nil
	default:
		return FileMeta{}, errors.New("publication transaction did not commit")
	}
}

func (s *Service) cancelUpload(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.Policy.RequestTimeout())
	defer cancel()
	r = r.WithContext(ctx)

	p, ok := s.identity(w, r, true)
	if !ok {
		return
	}
	id, ok := parseFileID(chi.URLParam(r, "id"))
	if !ok {
		badRequest(w, r, "invalid_request", "Некорректный ID загрузки")
		return
	}
	requestID := httpapi.RequestID(ctx)
	err := s.transaction(ctx, p, true, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `WITH hidden AS (
			UPDATE fss.file_metadata SET state='deleting',operation_request_id=$3
			WHERE id=$1 AND owner_id=$2 AND state='pending' AND received_bytes IS NOT NULL
			RETURNING id,batch_id
		)
		INSERT INTO fss.audit_events(request_id,user_id,operation,result,batch_id,file_id)
		SELECT $3,$2,'upload','canceled',batch_id,id FROM hidden`, id, p.UserID, requestID)
		if err == nil && tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return err
	})
	if err != nil {
		s.writeUploadError(w, r, err)
		return
	}
	s.cleanupNow(requestID, p.UserID, "")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) discard(batch string, owner int64, requestID string) {
	s.abandon(context.Background(), batch, owner, requestID)
	s.cleanupNow(requestID, owner, batch)
}

func (s *Service) cleanupNow(requestID string, owner int64, batch string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.cleanup(ctx); err != nil {
		s.Logger.Error("upload cleanup deferred", "request_id", requestID, "user_id", owner,
			"batch_id", batch, "error", cleanupCause(err))
	}
}

func (s *Service) setActive(batch string, active bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if active {
		s.active[batch]++
		return
	}
	s.active[batch]--
	if s.active[batch] <= 0 {
		delete(s.active, batch)
	}
}

func (s *Service) beginAppend(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.appending[id] {
		return false
	}
	s.appending[id] = true
	return true
}

func (s *Service) endAppend(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.appending, id)
}

func (s *Service) writeUploadError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		httpapi.WriteError(w, r, http.StatusNotFound, "not_found", "Загрузка недоступна")
	case errors.Is(err, errOffset):
		httpapi.WriteError(w, r, http.StatusConflict, "offset_mismatch", "Сервер принял другой объём файла. Продолжите с актуального места")
	case errors.Is(err, errBusy):
		httpapi.WriteError(w, r, http.StatusConflict, "upload_busy", "Эта загрузка уже выполняется")
	default:
		s.writeError(w, r, err)
	}
}

func badRequest(w http.ResponseWriter, r *http.Request, code, message string) string {
	httpapi.WriteError(w, r, http.StatusBadRequest, code, message)
	return code
}

func (s *Service) recordUploadFailure(ctx context.Context, userID int64, requestID, batch string, fileID int64, reason string) {
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	result := "rejected"
	if reason == codeOutcomeUnknown {
		result = "outcome_unknown"
	}
	_, err := s.Pool.Exec(auditCtx, `INSERT INTO fss.audit_events(request_id,user_id,operation,result,batch_id,file_id,details)
		VALUES ($1,$2,'upload',$3,NULLIF($4,'')::uuid,NULLIF($5::bigint,0),jsonb_build_object('reason',$6::text))`,
		requestID, userID, result, batch, fileID, reason)
	if err != nil {
		s.Logger.Error("upload audit failed", "request_id", requestID, "user_id", userID, "batch_id", batch,
			"file_id", fileID, "result", result, "reason", reason, "error", cleanupCause(err))
	}
}

func (s *Service) uploadReadError(w http.ResponseWriter, r *http.Request, err error) string {
	if errors.Is(err, errUnknown) {
		err = errors.New("upload progress could not be confirmed")
	}
	if httpapi.IsBodyTooLarge(err) {
		err = errLimit
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		httpapi.WriteError(w, r, http.StatusBadRequest, "invalid_request", "Часть файла передана не полностью")
		return "invalid_request"
	}
	return s.writeError(w, r, err)
}
