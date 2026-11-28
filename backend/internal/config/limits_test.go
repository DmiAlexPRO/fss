package config

import (
	"strings"
	"testing"
	"time"
)

func TestConfiguredLimits(t *testing.T) {
	for name, value := range map[string]string{
		"FSS_MAX_FILE_BYTES":          "1024",
		"FSS_UPLOAD_CHUNK_BYTES":      "2097152",
		"FSS_UPLOAD_EXPIRY_SECONDS":   "7200",
		"FSS_MAX_DELETE_IDS":          "24",
		"FSS_FILE_PAGE_SIZE":          "30",
		"FSS_QUOTA_BYTES":             "4096",
		"FSS_QUOTA_FILES":             "40",
		"FSS_MAX_FILENAME_BYTES":      "900",
		"FSS_UPLOAD_TIMEOUT_SECONDS":  "33",
		"FSS_REQUEST_TIMEOUT_SECONDS": "6",

		"FSS_UPLOADS_PER_USER":            "3",
		"FSS_UPLOADS_GLOBAL":              "5",
		"FSS_DOWNLOADS_PER_USER":          "5",
		"FSS_DOWNLOADS_GLOBAL":            "6",
		"FSS_UPLOAD_READ_TIMEOUT_SECONDS": "12",
		"FSS_DOWNLOAD_TIMEOUT_SECONDS":    "120",

		"FSS_VOLUME_RESERVE_BYTES":   "50",
		"FSS_VOLUME_RESERVE_PERCENT": "20",
		"FSS_VOLUME_RESERVE_INODES":  "42",

		"FSS_MIN_PASSWORD_CHARACTERS":      "24",
		"FSS_MAX_PASSWORD_CHARACTERS":      "2048",
		"FSS_SESSION_TTL_SECONDS":          "500",
		"FSS_SESSION_IDLE_TIMEOUT_SECONDS": "100",
		"FSS_MAX_SESSIONS":                 "8",
		"FSS_LOGIN_ATTEMPTS_PER_LOGIN":     "2",
		"FSS_LOGIN_ATTEMPTS_PER_IP":        "6",
		"FSS_LOGIN_WINDOW_SECONDS":         "75",
		"FSS_PASSWORD_HASH_SLOTS":          "1",
	} {
		t.Setenv(name, value)
	}

	want := Server{
		FilePolicy: FilePolicy{
			AntivirusMode:         "disabled",
			MaxFileBytes:          1024,
			UploadChunkBytes:      2 << 20,
			UploadExpirySeconds:   7200,
			MaxDeleteIDs:          24,
			FilePageSize:          30,
			QuotaBytes:            4096,
			QuotaFiles:            40,
			MaxFilenameBytes:      900,
			UploadTimeoutSeconds:  33,
			RequestTimeoutSeconds: 6,
		},
		Transfer: TransferLimits{
			UploadsPerUser:    3,
			UploadsGlobal:     5,
			DownloadsPerUser:  5,
			DownloadsGlobal:   6,
			UploadReadTimeout: 12 * time.Second,
			DownloadTimeout:   120 * time.Second,
		},
		Volume: VolumeReserve{Bytes: 50, Percent: 20, Inodes: 42},
		Auth: AuthLimits{
			Password:              PasswordPolicy{MinCharacters: 24, MaxCharacters: 2048},
			SessionLifetime:       500 * time.Second,
			SessionIdle:           100 * time.Second,
			LoginWindow:           75 * time.Second,
			MaxSessions:           8,
			LoginAttemptsPerLogin: 2,
			LoginAttemptsPerIP:    6,
			PasswordHashSlots:     1,
		},
	}
	var cfg Server
	if err := cfg.loadLimits(); err != nil || cfg != want {
		t.Fatalf("configured limits got %+v, want %+v: %v", cfg, want, err)
	}
	if policy, err := LoadPasswordPolicy(); err != nil || policy != want.Auth.Password {
		t.Fatalf("account password policy got %+v: %v", policy, err)
	}
}

func TestRejectInvalidLimits(t *testing.T) {
	for _, c := range []struct{ name, value string }{
		{"FSS_MAX_FILE_BYTES", ""},
		{"FSS_MAX_FILE_BYTES", "1099511627777"},
		{"FSS_UPLOAD_CHUNK_BYTES", "-1"},
		{"FSS_UPLOAD_CHUNK_BYTES", "1048575"},
		{"FSS_UPLOAD_CHUNK_BYTES", "1073741825"},
		{"FSS_UPLOAD_EXPIRY_SECONDS", "3599"},
		{"FSS_UPLOAD_EXPIRY_SECONDS", "2592001"},
		{"FSS_QUOTA_BYTES", "1"},
		{"FSS_MAX_DELETE_IDS", "1.5"},
		{"FSS_FILE_PAGE_SIZE", "0"},
		{"FSS_FILE_PAGE_SIZE", "1001"},
		{"FSS_MAX_FILENAME_BYTES", "1025"},
		{"FSS_UPLOADS_PER_USER", "5"},
		{"FSS_DOWNLOADS_GLOBAL", "3"},
		{"FSS_UPLOAD_READ_TIMEOUT_SECONDS", "301"},
		{"FSS_DOWNLOAD_TIMEOUT_SECONDS", "86401"},
		{"FSS_REQUEST_TIMEOUT_SECONDS", "9223372036854775808"},
		{"FSS_VOLUME_RESERVE_PERCENT", "0"},
		{"FSS_VOLUME_RESERVE_INODES", "2147483648"},
		{"FSS_SESSION_TTL_SECONDS", "10"},
		{"FSS_LOGIN_WINDOW_SECONDS", "900s"},
		{"FSS_MIN_PASSWORD_CHARACTERS", "7"},
		{"FSS_MIN_PASSWORD_CHARACTERS", "2048"},
		{"FSS_MAX_PASSWORD_CHARACTERS", "63"},
	} {
		t.Run(c.name+"="+c.value, func(t *testing.T) {
			t.Setenv(c.name, c.value)
			var cfg Server
			if err := cfg.loadLimits(); err == nil || !strings.Contains(err.Error(), c.name) {
				t.Fatalf("want validation error naming %s, got %v", c.name, err)
			}
		})
	}

	t.Setenv("FSS_DB_MAX_CONNECTIONS", "0")
	if _, err := Postgres("fss_app"); err == nil || !strings.Contains(err.Error(), "FSS_DB_MAX_CONNECTIONS") {
		t.Fatalf("want invalid pool size error, got %v", err)
	}
}
