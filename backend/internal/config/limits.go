package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"
)

const (
	MaxSessionIDs         = 100
	AntivirusModeDisabled = "disabled"
	maxTransferBytes      = 1 << 40
	maxQuotaBytes         = 1 << 50
	maxOperationSeconds   = 86400
	maxUploadExpiry       = 30 * 86400
)

type FilePolicy struct {
	AntivirusMode         string `json:"antivirusMode"`
	MaxFileBytes          int64  `json:"maxFileBytes"`
	UploadChunkBytes      int64  `json:"uploadChunkBytes"`
	UploadExpirySeconds   int    `json:"uploadExpirySeconds"`
	MaxDeleteIDs          int    `json:"maxDeleteIds"`
	FilePageSize          int    `json:"filePageSize"`
	QuotaBytes            int64  `json:"quotaBytes"`
	QuotaFiles            int    `json:"quotaFiles"`
	MaxFilenameBytes      int    `json:"maxFilenameBytes"`
	UploadTimeoutSeconds  int    `json:"uploadTimeoutSeconds"`
	RequestTimeoutSeconds int    `json:"requestTimeoutSeconds"`
}

func DefaultFilePolicy() FilePolicy {
	return FilePolicy{
		AntivirusMode:         AntivirusModeDisabled,
		MaxFileBytes:          25 << 20,
		UploadChunkBytes:      64 << 20,
		UploadExpirySeconds:   7 * 86400,
		MaxDeleteIDs:          100,
		FilePageSize:          100,
		QuotaBytes:            2 << 30,
		QuotaFiles:            1000,
		MaxFilenameBytes:      255,
		UploadTimeoutSeconds:  300,
		RequestTimeoutSeconds: 15,
	}
}

func (p FilePolicy) UploadTimeout() time.Duration {
	return time.Duration(p.UploadTimeoutSeconds) * time.Second
}

func (p FilePolicy) UploadExpiry() time.Duration {
	return time.Duration(p.UploadExpirySeconds) * time.Second
}

func (p FilePolicy) RequestTimeout() time.Duration {
	return time.Duration(p.RequestTimeoutSeconds) * time.Second
}

type TransferLimits struct {
	UploadsPerUser, UploadsGlobal, DownloadsPerUser, DownloadsGlobal int
	UploadReadTimeout, DownloadTimeout                               time.Duration
}

func DefaultTransferLimits() TransferLimits {
	return TransferLimits{
		UploadsPerUser:    2,
		UploadsGlobal:     4,
		DownloadsPerUser:  4,
		DownloadsGlobal:   16,
		UploadReadTimeout: 30 * time.Second,
		DownloadTimeout:   600 * time.Second,
	}
}

type VolumeReserve struct {
	Bytes   int64
	Percent int64
	Inodes  uint64
}

func DefaultVolumeReserve() VolumeReserve {
	return VolumeReserve{Bytes: 1 << 30, Percent: 5, Inodes: 32}
}

type PasswordPolicy struct {
	MinCharacters, MaxCharacters int
}

func DefaultPasswordPolicy() PasswordPolicy {
	return PasswordPolicy{MinCharacters: 15, MaxCharacters: 1024}
}

type AuthLimits struct {
	Password                                                                  PasswordPolicy
	SessionLifetime, SessionIdle, LoginWindow                                 time.Duration
	MaxSessions, LoginAttemptsPerLogin, LoginAttemptsPerIP, PasswordHashSlots int
}

func DefaultAuthLimits() AuthLimits {
	return AuthLimits{
		Password:              DefaultPasswordPolicy(),
		SessionLifetime:       8 * time.Hour,
		SessionIdle:           30 * time.Minute,
		LoginWindow:           15 * time.Minute,
		MaxSessions:           5,
		LoginAttemptsPerLogin: 10,
		LoginAttemptsPerIP:    50,
		PasswordHashSlots:     2,
	}
}

type limitReader struct{ err error }

func (r *limitReader) number(name string, fallback, minimum, maximum int64) int64 {
	if r.err != nil {
		return fallback
	}
	raw, present := os.LookupEnv(name)
	if !present {
		return fallback
	}
	value, err := strconv.ParseUint(raw, 10, 63)
	if err != nil || int64(value) < minimum || int64(value) > maximum {
		r.err = fmt.Errorf("%s must be a decimal integer between %d and %d", name, minimum, maximum)
		return fallback
	}
	return int64(value)
}

func (r *limitReader) integer(name string, fallback, minimum, maximum int) int {
	return int(r.number(name, int64(fallback), int64(minimum), int64(maximum)))
}

func (r *limitReader) seconds(name string, fallback time.Duration, maximum int64) time.Duration {
	return time.Duration(r.number(name, int64(fallback/time.Second), 1, maximum)) * time.Second
}

func LoadPasswordPolicy() (PasswordPolicy, error) {
	reader := new(limitReader)
	policy := reader.password()
	return policy, reader.err
}

func (r *limitReader) password() PasswordPolicy {
	p := DefaultPasswordPolicy()
	p.MinCharacters = r.integer("FSS_MIN_PASSWORD_CHARACTERS", p.MinCharacters, 8, 4096)
	p.MaxCharacters = r.integer("FSS_MAX_PASSWORD_CHARACTERS", p.MaxCharacters, 64, 4096)
	if r.err == nil && p.MinCharacters > p.MaxCharacters {
		r.err = errors.New("FSS_MIN_PASSWORD_CHARACTERS must not exceed FSS_MAX_PASSWORD_CHARACTERS")
	}
	return p
}

func (s *Server) loadLimits() error {
	r := new(limitReader)
	p := DefaultFilePolicy()
	p.MaxFileBytes = r.number("FSS_MAX_FILE_BYTES", p.MaxFileBytes, 1, maxTransferBytes)
	p.UploadChunkBytes = r.number("FSS_UPLOAD_CHUNK_BYTES", p.UploadChunkBytes, 1<<20, 1<<30)
	p.UploadExpirySeconds = r.integer("FSS_UPLOAD_EXPIRY_SECONDS", p.UploadExpirySeconds, 3600, maxUploadExpiry)
	p.MaxDeleteIDs = r.integer("FSS_MAX_DELETE_IDS", p.MaxDeleteIDs, 1, 1000)
	p.FilePageSize = r.integer("FSS_FILE_PAGE_SIZE", p.FilePageSize, 1, 1000)
	p.QuotaBytes = r.number("FSS_QUOTA_BYTES", p.QuotaBytes, 1, maxQuotaBytes)
	p.QuotaFiles = r.integer("FSS_QUOTA_FILES", p.QuotaFiles, 1, 10000)
	p.MaxFilenameBytes = r.integer("FSS_MAX_FILENAME_BYTES", p.MaxFilenameBytes, 1, 1024)
	p.UploadTimeoutSeconds = r.integer("FSS_UPLOAD_TIMEOUT_SECONDS", p.UploadTimeoutSeconds, 1, maxOperationSeconds)
	p.RequestTimeoutSeconds = r.integer("FSS_REQUEST_TIMEOUT_SECONDS", p.RequestTimeoutSeconds, 1, maxOperationSeconds)
	s.FilePolicy = p

	t := DefaultTransferLimits()
	t.UploadsPerUser = r.integer("FSS_UPLOADS_PER_USER", t.UploadsPerUser, 1, 64)
	t.UploadsGlobal = r.integer("FSS_UPLOADS_GLOBAL", t.UploadsGlobal, 1, 64)
	t.DownloadsPerUser = r.integer("FSS_DOWNLOADS_PER_USER", t.DownloadsPerUser, 1, 256)
	t.DownloadsGlobal = r.integer("FSS_DOWNLOADS_GLOBAL", t.DownloadsGlobal, 1, 256)
	t.UploadReadTimeout = r.seconds("FSS_UPLOAD_READ_TIMEOUT_SECONDS", t.UploadReadTimeout, maxOperationSeconds)
	t.DownloadTimeout = r.seconds("FSS_DOWNLOAD_TIMEOUT_SECONDS", t.DownloadTimeout, maxOperationSeconds)
	s.Transfer = t

	v := DefaultVolumeReserve()
	v.Bytes = r.number("FSS_VOLUME_RESERVE_BYTES", v.Bytes, 1, maxQuotaBytes)
	v.Percent = r.number("FSS_VOLUME_RESERVE_PERCENT", v.Percent, 1, 99)
	v.Inodes = uint64(r.number("FSS_VOLUME_RESERVE_INODES", int64(v.Inodes), 1, 1<<31-1))
	s.Volume = v

	a := DefaultAuthLimits()
	a.Password = r.password()
	a.SessionLifetime = r.seconds("FSS_SESSION_TTL_SECONDS", a.SessionLifetime, maxOperationSeconds)
	a.SessionIdle = r.seconds("FSS_SESSION_IDLE_TIMEOUT_SECONDS", a.SessionIdle, maxOperationSeconds)
	a.MaxSessions = r.integer("FSS_MAX_SESSIONS", a.MaxSessions, 1, MaxSessionIDs)
	a.LoginAttemptsPerLogin = r.integer("FSS_LOGIN_ATTEMPTS_PER_LOGIN", a.LoginAttemptsPerLogin, 1, 10000)
	a.LoginAttemptsPerIP = r.integer("FSS_LOGIN_ATTEMPTS_PER_IP", a.LoginAttemptsPerIP, 1, 10000)
	a.LoginWindow = r.seconds("FSS_LOGIN_WINDOW_SECONDS", a.LoginWindow, maxOperationSeconds)
	a.PasswordHashSlots = r.integer("FSS_PASSWORD_HASH_SLOTS", a.PasswordHashSlots, 1, 16)
	s.Auth = a

	switch {
	case r.err != nil:
		return r.err
	case p.MaxFileBytes > p.QuotaBytes:
		return errors.New("FSS_MAX_FILE_BYTES must not exceed FSS_QUOTA_BYTES")
	case t.UploadsPerUser > t.UploadsGlobal:
		return errors.New("FSS_UPLOADS_PER_USER must not exceed FSS_UPLOADS_GLOBAL")
	case t.DownloadsPerUser > t.DownloadsGlobal:
		return errors.New("FSS_DOWNLOADS_PER_USER must not exceed FSS_DOWNLOADS_GLOBAL")
	case t.UploadReadTimeout > p.UploadTimeout():
		return errors.New("FSS_UPLOAD_READ_TIMEOUT_SECONDS must not exceed FSS_UPLOAD_TIMEOUT_SECONDS")
	case a.SessionIdle > a.SessionLifetime:
		return errors.New("FSS_SESSION_IDLE_TIMEOUT_SECONDS must not exceed FSS_SESSION_TTL_SECONDS")
	}
	return nil
}
