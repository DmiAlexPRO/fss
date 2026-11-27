package config

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type Server struct {
	HTTPAddr     string
	PublicOrigin string
	HealthSocket string
	TLS          *tls.Config
	UploadDir    string
	FilePolicy   FilePolicy
	Transfer     TransferLimits
	Volume       VolumeReserve
	Auth         AuthLimits
}

var dbName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
var dnsName = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9.-]{0,251}[a-zA-Z0-9])?$`)

func env(name, defaultValue string) string {
	if value, exists := os.LookupEnv(name); exists {
		return value
	}
	return defaultValue
}

func envPath(name, defaultValue string) (string, error) {
	path := env(name, defaultValue)
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", fmt.Errorf("%s must be a clean absolute path", name)
	}
	return path, nil
}

func port(value string) bool {
	number, err := strconv.ParseUint(value, 10, 16)
	return err == nil && number > 0 && strconv.FormatUint(number, 10) == value
}

func validOrigin(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" || parsed.Scheme != "https" || value != "https://"+parsed.Host {
		return false
	}
	hostname := parsed.Hostname()
	if !dnsName.MatchString(hostname) && net.ParseIP(hostname) == nil {
		return false
	}
	canonical := hostname
	if strings.Contains(hostname, ":") {
		canonical = "[" + hostname + "]"
	}
	if originPort := parsed.Port(); originPort != "" {
		if !port(originPort) || originPort == "443" {
			return false
		}
		canonical += ":" + originPort
	}
	return parsed.Host == canonical && hostname == strings.ToLower(hostname)
}

func HealthSocket() (string, error) {
	return envPath("FSS_HEALTH_SOCKET", "/tmp/fss-health.sock")
}

func LoadServer() (Server, error) {
	var config Server
	config.HTTPAddr = env("FSS_HTTP_ADDR", ":8443")
	host, httpPort, err := net.SplitHostPort(config.HTTPAddr)
	if err != nil || !port(httpPort) || (host != "" && net.ParseIP(host) == nil) {
		return Server{}, errors.New("FSS_HTTP_ADDR must contain an IP address or empty host and a numeric port")
	}

	config.PublicOrigin = env("FSS_PUBLIC_ORIGIN", "")
	if !validOrigin(config.PublicOrigin) {
		return Server{}, errors.New("FSS_PUBLIC_ORIGIN must be a canonical HTTPS origin without a path")
	}

	if err := config.loadLimits(); err != nil {
		return Server{}, err
	}

	config.HealthSocket, err = HealthSocket()
	if err != nil {
		return Server{}, err
	}
	config.UploadDir, err = envPath("FSS_UPLOAD_DIR", "/app/uploads")
	if err != nil {
		return Server{}, err
	}

	config.TLS, err = serverTLS()
	return config, err
}

func loadTLS(certEnv, keyEnv, caEnv string) (tls.Certificate, *x509.CertPool, error) {
	var empty tls.Certificate
	certFile, err := envPath(certEnv, "")
	if err != nil {
		return empty, nil, err
	}
	keyFile, err := envPath(keyEnv, "")
	if err != nil {
		return empty, nil, err
	}
	caFile, err := envPath(caEnv, "")
	if err != nil {
		return empty, nil, err
	}

	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return empty, nil, fmt.Errorf("could not load certificate or key from %s and %s", certEnv, keyEnv)
	}
	now := time.Now()
	if now.Before(cert.Leaf.NotBefore) || !now.Before(cert.Leaf.NotAfter) {
		return empty, nil, fmt.Errorf("certificate from %s is not currently valid", certEnv)
	}

	caData, err := os.ReadFile(caFile)
	pool := x509.NewCertPool()
	if err != nil || !pool.AppendCertsFromPEM(caData) {
		return empty, nil, fmt.Errorf("could not load CA from %s", caEnv)
	}
	return cert, pool, nil
}

func serverTLS() (*tls.Config, error) {
	const identityEnv = "FSS_FRONTEND_IDENTITY"
	frontend := env(identityEnv, "frontend")
	if !dnsName.MatchString(frontend) || net.ParseIP(frontend) != nil {
		return nil, fmt.Errorf("%s must name a DNS certificate identity", identityEnv)
	}
	cert, pool, err := loadTLS("FSS_TLS_CERT_FILE", "FSS_TLS_KEY_FILE", "FSS_CLIENT_CA_FILE")
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:             tls.VersionTLS12,
		Certificates:           []tls.Certificate{cert},
		ClientCAs:              pool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		SessionTicketsDisabled: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.VerifiedChains) > 0 {
				for _, name := range state.VerifiedChains[0][0].DNSNames {
					if strings.EqualFold(name, frontend) {
						return nil
					}
				}
			}
			return errors.New("unexpected frontend certificate identity")
		},
	}, nil
}

func Postgres(role string) (*pgxpool.Config, error) {
	limits := new(limitReader)
	maxConnections := limits.integer("FSS_DB_MAX_CONNECTIONS", 12, 1, 64)
	connectTimeout := limits.seconds("FSS_DB_CONNECT_TIMEOUT_SECONDS", 5*time.Second, 300)
	if limits.err != nil {
		return nil, limits.err
	}

	host := env("FSS_POSTGRES_HOST", "db")
	dbPort := env("FSS_POSTGRES_PORT", "5432")
	database := env("FSS_POSTGRES_DB", "fss")
	user := env("FSS_POSTGRES_USER", role)
	if (!dnsName.MatchString(host) && net.ParseIP(host) == nil) ||
		!port(dbPort) || !dbName.MatchString(database) ||
		!dbName.MatchString(role) || user != role {
		return nil, errors.New("invalid PostgreSQL host, port, database, or role for command")
	}

	cert, pool, err := loadTLS("FSS_POSTGRES_CERT_FILE", "FSS_POSTGRES_KEY_FILE", "FSS_POSTGRES_CA_FILE")
	if err != nil {
		return nil, err
	}
	if os.Getenv("PGSERVICE") != "" {
		return nil, errors.New("PGSERVICE is incompatible with explicit PostgreSQL configuration")
	}

	dsn := fmt.Sprintf(
		"host=%s port=%s dbname=%s user=%s sslmode=disable sslrootcert='' sslnegotiation=postgres passfile='' password='' target_session_attrs=any connect_timeout=%d",
		host, dbPort, database, user, connectTimeout/time.Second,
	)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("invalid PostgreSQL configuration: %w", err)
	}

	cfg.ConnConfig.Password = ""
	cfg.ConnConfig.Fallbacks = nil
	cfg.ConnConfig.RuntimeParams = map[string]string{
		"search_path":      "fss, pg_catalog",
		"application_name": "fss",
	}
	cfg.ConnConfig.TLSConfig = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		RootCAs:      pool,
		ServerName:   host,
		Certificates: []tls.Certificate{cert},
	}
	cfg.MaxConns = int32(maxConnections)
	cfg.MinConns = 0
	return cfg, nil
}

func PasswordBlocklist() (string, error) {
	return envPath("FSS_PASSWORD_BLOCKLIST_FILE", "")
}
