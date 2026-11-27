package files

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"fss/internal/auth"
	"fss/internal/config"
	"fss/internal/httpapi"
	"fss/internal/storage"

	"github.com/jackc/pgx/v5"
)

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

type uploadAttempt struct {
	principal auth.Principal
	requestID string
	batch     string
	fileID    int64
	release   func()
	failure   string
}

func (s *Service) upload(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.Policy.UploadTimeout())
	defer cancel()
	r = r.WithContext(ctx)

	p, ok := s.identity(w, r, false)
	if !ok {
		return
	}
	attempt := &uploadAttempt{
		principal: p,
		requestID: httpapi.RequestID(ctx),
		failure:   "interrupted_upload",
	}
	defer s.finishUpload(ctx, attempt)
	attempt.failure = s.runUpload(w, r, attempt)
}

func (s *Service) runUpload(w http.ResponseWriter, r *http.Request, a *uploadAttempt) string {
	ctx := r.Context()
	if !httpapi.RequireMatchingSession(w, r, a.principal) {
		return "session_binding_failed"
	}
	boundary, encoded, failure := s.parseUploadHeaders(w, r)
	if failure != "" {
		return failure
	}

	release, ok := s.slot(a.principal.UserID, true)
	if !ok {
		rateLimit(w, r)
		return "rate_limited"
	}
	a.release = release
	if err := s.transaction(ctx, a.principal, true, func(pgx.Tx) error { return nil }); err != nil {
		return s.uploadReadError(w, r, err)
	}

	a.batch = storage.RandomUUID()
	s.mu.Lock()
	s.active[a.batch] = true
	s.mu.Unlock()

	stream := s.uploadStream(w, r)
	count, failure := s.receiveParts(w, r, a, multipart.NewReader(stream, boundary), encoded)
	if failure != "" {
		return failure
	}
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return s.uploadReadError(w, r, err)
	}

	a.failure = codeOutcomeUnknown
	result, err := s.publishBatch(ctx, a, count)
	if err != nil {
		return s.writeError(w, r, err)
	}
	slices.SortStableFunc(result, func(x, y FileMeta) int { return cmp.Compare(x.ID, y.ID) })
	httpapi.WriteJSON(w, http.StatusCreated, result)
	return ""
}

func (s *Service) parseUploadHeaders(w http.ResponseWriter, r *http.Request) (boundary string, encoded bool, failure string) {
	typ, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || typ != "multipart/form-data" || params["boundary"] == "" {
		return "", false, s.writeError(w, r, ErrFormat)
	}
	encoding := r.Header.Values("X-FSS-Filename-Encoding")
	if len(encoding) > 0 && (len(encoding) != 1 || encoding[0] != "percent-utf8") {
		return "", false, badRequest(w, r, "invalid_request", "Неизвестное кодирование имён файлов")
	}
	return params["boundary"], len(encoding) != 0, ""
}

func (s *Service) uploadStream(w http.ResponseWriter, r *http.Request) uploadReader {
	deadline, _ := r.Context().Deadline()
	r.Body = http.MaxBytesReader(w, r.Body, s.Policy.MaxBatchBytes+config.MultipartAllowance)
	return uploadReader{
		reader:     r.Body,
		controller: http.NewResponseController(w),
		deadline:   deadline,
		idle:       s.Transfer.UploadReadTimeout,
	}
}

func (s *Service) receiveParts(
	w http.ResponseWriter, r *http.Request, a *uploadAttempt, reader *multipart.Reader, encoded bool,
) (int, string) {
	var count int
	var total int64
	for {
		a.fileID = 0
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, s.multipartReadError(w, r, err)
		}

		count++
		if count > s.Policy.MaxUploadFiles {
			return 0, s.writeError(w, r, errLimit)
		}
		name, err := uploadFilename(part.Header.Values("Content-Disposition"), encoded, s.Policy.MaxFilenameBytes)
		if err != nil {
			return 0, badRequest(w, r, "invalid_filename", "Недопустимое имя файла или поле multipart")
		}
		if part.Header.Get("Content-Transfer-Encoding") != "" {
			return 0, badRequest(w, r, "invalid_request", "Кодирование multipart не поддерживается")
		}

		if err := s.receive(r.Context(), a.principal, a.batch, name, part, &total, &a.fileID); err != nil {
			return 0, s.uploadReadError(w, r, err)
		}
		if err := part.Close(); err != nil {
			return 0, s.uploadReadError(w, r, err)
		}
	}
	if count == 0 {
		return 0, badRequest(w, r, "invalid_request", "Выберите хотя бы один файл")
	}
	return count, ""
}

func (s *Service) publishBatch(ctx context.Context, a *uploadAttempt, count int) ([]FileMeta, error) {
	var result []FileMeta
	err := s.transaction(ctx, a.principal, false, func(tx pgx.Tx) error {
		rows, err := tx.Query(
			ctx,
			"UPDATE fss.file_metadata SET state='ready',upload_date=transaction_timestamp()"+
				" WHERE batch_id=$1 AND owner_id=$2 AND state='pending' AND disk_stage='owned'"+
				" RETURNING "+metaColumns,
			a.batch, a.principal.UserID,
		)
		if err != nil {
			return err
		}
		result, err = scanMeta(rows)
		rows.Close()
		if err != nil {
			return err
		}
		if len(result) != count {
			return storage.ErrOwnership
		}

		tag, err := tx.Exec(ctx, `INSERT INTO fss.audit_events(request_id,user_id,operation,result,batch_id,file_id,details)
		 SELECT $1,owner_id,'upload','published',batch_id,id,jsonb_build_object('antivirusMode',$3::text,'antivirusStatus',antivirus_status)
		 FROM fss.file_metadata WHERE batch_id=$2 AND state='ready'`, a.requestID, a.batch, s.Policy.AntivirusMode)
		if err == nil && tag.RowsAffected() != int64(count) {
			return storage.ErrOwnership
		}
		return err
	})
	if !errors.Is(err, errUnknown) {
		return result, err
	}

	published, checkErr := s.publicationOutcome(a.principal.UserID, a.batch)
	switch {
	case checkErr != nil:
		return nil, errUnknown
	case published:
		return result, nil
	default:
		return nil, errors.New("publication transaction did not commit")
	}
}

func (s *Service) finishUpload(ctx context.Context, a *uploadAttempt) {
	if a.release != nil {
		defer a.release()
	}
	userID := a.principal.UserID
	if a.failure != "" {
		s.recordUploadFailure(ctx, userID, a.requestID, a.batch, a.fileID, a.failure)
	}
	if a.batch == "" {
		return
	}

	abandon := a.failure != "" && a.failure != codeOutcomeUnknown
	if abandon {
		s.abandon(context.Background(), a.batch, userID, a.requestID)
	}
	s.mu.Lock()
	delete(s.active, a.batch)
	s.mu.Unlock()
	if !abandon {
		return
	}

	cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.cleanup(cleanCtx); err != nil {
		s.Logger.Error("upload cleanup deferred", "request_id", a.requestID, "user_id", userID,
			"batch_id", a.batch, "error", cleanupCause(err))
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

func uploadFilename(headers []string, encoded bool, maxBytes int) (string, error) {
	name, valid := multipartFilename(headers)
	if !valid {
		return "", errors.New("invalid multipart disposition")
	}
	if encoded {
		if err := ValidateFilename(name, 3*maxBytes); err != nil {
			return "", err
		}
		decoded, err := url.PathUnescape(name)
		if err != nil {
			return "", err
		}
		name = decoded
	}
	return name, ValidateFilename(name, maxBytes)
}

func (s *Service) uploadReadError(w http.ResponseWriter, r *http.Request, err error) string {
	if errors.Is(err, errUnknown) {
		err = errors.New("upload preparation could not be confirmed")
	}
	if httpapi.IsBodyTooLarge(err) {
		err = errLimit
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		httpapi.WriteError(w, r, http.StatusBadRequest, "invalid_request", "Незавершённая загрузка")
		return "invalid_request"
	}
	return s.writeError(w, r, err)
}

func (s *Service) multipartReadError(w http.ResponseWriter, r *http.Request, err error) string {
	if httpapi.IsBodyTooLarge(err) {
		return s.writeError(w, r, errLimit)
	}
	httpapi.WriteError(w, r, http.StatusBadRequest, "invalid_request", "Некорректное или незавершённое тело multipart")
	return "invalid_request"
}

type writtenData struct {
	size     int64
	mimeType string
	sha256   []byte
}

func (s *Service) receive(ctx context.Context, p auth.Principal, batch, name string, part io.Reader, total, fileID *int64) error {
	obj, err := s.reserveObject(ctx, p, batch, name)
	*fileID = obj.ID
	if err != nil {
		return err
	}

	f, err := s.createOwnedObject(ctx, p, obj)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()

	data, err := s.copyPart(ctx, p, obj.ID, f, part, total)
	if err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	err = f.Close()
	closed = true
	if err != nil {
		return err
	}
	if err = s.Storage.SyncObject(obj.Key, obj.Token); err != nil {
		return err
	}
	return s.recordWritten(ctx, p, obj.ID, data)
}

func (s *Service) createOwnedObject(ctx context.Context, p auth.Principal, obj object) (*os.File, error) {
	releaseObject, err := s.Storage.ReserveObject()
	if err != nil {
		return nil, err
	}
	defer releaseObject()
	if err = s.Storage.CreateObject(obj.Key, obj.Token); err != nil {
		return nil, err
	}

	err = s.transaction(ctx, p, false, func(tx pgx.Tx) error {
		tag, err := tx.Exec(
			ctx,
			"UPDATE fss.file_metadata SET disk_stage='owned'"+
				" WHERE id=$1 AND state='pending' AND disk_stage='reserved'",
			obj.ID,
		)
		if err == nil && tag.RowsAffected() != 1 {
			return storage.ErrOwnership
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.Storage.CreateData(obj.Key, obj.Token)
}

func (s *Service) copyPart(ctx context.Context, p auth.Principal, id int64, f *os.File, part io.Reader, total *int64) (writtenData, error) {
	hash := sha256.New()
	reader := bufio.NewReaderSize(part, 1<<20)
	data := writtenData{mimeType: "application/octet-stream"}
	for {
		// Peek keeps a short final chunk distinguishable from a truncated multipart body.
		chunk, readErr := reader.Peek(reader.Size())
		if n := len(chunk); n > 0 {
			if data.size == 0 {
				data.mimeType = http.DetectContentType(chunk[:min(n, 512)])
			}
			data.size += int64(n)
			*total += int64(n)
			if data.size > s.Policy.MaxFileBytes || *total > s.Policy.MaxBatchBytes {
				return data, errLimit
			}
			if err := s.writeChunk(ctx, p, id, f, chunk); err != nil {
				return data, err
			}
			hash.Write(chunk)
			_, _ = reader.Discard(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return data, readErr
		}
		if err := ctx.Err(); err != nil {
			return data, err
		}
	}
	data.sha256 = hash.Sum(nil)
	return data, nil
}

func (s *Service) writeChunk(ctx context.Context, p auth.Principal, id int64, f *os.File, chunk []byte) error {
	if err := s.reserveBytes(ctx, p, id, int64(len(chunk))); err != nil {
		return err
	}
	release, err := s.Storage.Reserve(int64(len(chunk)))
	if err != nil {
		return err
	}
	defer release()
	written, err := f.Write(chunk)
	if err != nil {
		return err
	}
	if written != len(chunk) {
		return io.ErrShortWrite
	}
	return nil
}

func (s *Service) recordWritten(ctx context.Context, p auth.Principal, id int64, data writtenData) error {
	return s.transaction(ctx, p, false, func(tx pgx.Tx) error {
		tag, err := tx.Exec(
			ctx,
			"UPDATE fss.file_metadata SET file_size=$1,mime_type=$2,sha256=$3,antivirus_status='not_scanned'"+
				" WHERE id=$4 AND state='pending' AND disk_stage='owned'",
			data.size, data.mimeType, data.sha256, id,
		)
		if err == nil && tag.RowsAffected() != 1 {
			return storage.ErrOwnership
		}
		return err
	})
}

func multipartFilename(headers []string) (string, bool) {
	if len(headers) != 1 {
		return "", false
	}

	header := headers[0]
	quoted, escaped, start := false, false, 0
	for i := 0; i <= len(header); i++ {
		if i == len(header) || header[i] == ';' && !quoted {
			if start > 0 {
				key, _, ok := strings.Cut(header[start:i], "=")
				key = strings.ToLower(strings.TrimSpace(key))
				if !ok || (key != "name" && key != "filename") {
					return "", false
				}
			}
			start = i + 1
			continue
		}
		if escaped {
			escaped = false
			continue
		}
		if quoted && header[i] == '\\' {
			escaped = true
			continue
		}
		if header[i] == '"' {
			quoted = !quoted
		}
	}
	if quoted || escaped {
		return "", false
	}

	disposition, attributes, err := mime.ParseMediaType(header)
	name, present := attributes["filename"]
	return name, err == nil && disposition == "form-data" && attributes["name"] == "files" && present
}
