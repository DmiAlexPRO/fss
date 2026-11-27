package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPublicOrigin(t *testing.T) {
	for _, input := range []string{"https://localhost:8443", "https://fss.example", "https://[::1]:8443"} {
		if !validOrigin(input) {
			t.Errorf("rejected origin %q", input)
		}
	}
	for _, input := range []string{
		"",
		"http://fss.example",
		"https://FSS.example",
		"https://fss.example:443",
		"https://fss.example:0",
		"https://user@fss.example",
		"https://fss.example/",
		"https://fss.example?test=1",
	} {
		if validOrigin(input) {
			t.Errorf("accepted invalid origin %q", input)
		}
	}
}

func TestFrontendMutualTLS(t *testing.T) {
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caPublic, caPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, caPublic, caPrivate)
	if err != nil {
		t.Fatal(err)
	}
	authority := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	root := x509.NewCertPool()
	root.AppendCertsFromPEM(authority)
	ca, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	issue := func(serial int64, name string, use x509.ExtKeyUsage) ([]byte, []byte) {
		t.Helper()
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		template := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			DNSNames:     []string{name},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{use},
		}
		certDER, err := x509.CreateCertificate(rand.Reader, template, ca, pub, caPrivate)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	}

	serverCert, serverKey := issue(2, "app", x509.ExtKeyUsageServerAuth)
	dir := t.TempDir()
	for key, content := range map[string][]byte{
		"FSS_TLS_CERT_FILE":  serverCert,
		"FSS_TLS_KEY_FILE":   serverKey,
		"FSS_CLIENT_CA_FILE": authority,
	} {
		path := filepath.Join(dir, key)
		if err := os.WriteFile(path, content, 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(key, path)
	}
	t.Setenv("FSS_FRONTEND_IDENTITY", "frontend")

	t.Run("server ignores legacy antivirus settings", func(t *testing.T) {
		for name, value := range map[string]string{
			"FSS_PUBLIC_ORIGIN":                "https://localhost:8443",
			"FSS_UPLOAD_DIR":                   dir,
			"FSS_HEALTH_SOCKET":                filepath.Join(dir, "health.sock"),
			"FSS_ANTIVIRUS_MODE":               "required",
			"FSS_CLAMD_SOCKET":                 "invalid",
			"FSS_CLAMD_UID":                    "invalid",
			"FSS_AV_MAX_SIGNATURE_AGE_SECONDS": "invalid",
			"FSS_AV_SCAN_TIMEOUT_SECONDS":      "invalid",
			"FSS_AV_MAX_THREADS":               "invalid",
			"FSS_MAX_FILE_BYTES":               "2147483648",
			"FSS_MAX_BATCH_BYTES":              "2147483648",
			"FSS_QUOTA_BYTES":                  "2147483648",
		} {
			t.Setenv(name, value)
		}
		cfg, err := LoadServer()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.FilePolicy.AntivirusMode != "disabled" || cfg.FilePolicy.MaxFileBytes != 1<<31 {
			t.Fatalf("unexpected effective file policy: %+v", cfg.FilePolicy)
		}
	})

	server, err := serverTLS()
	if err != nil {
		t.Fatal(err)
	}

	for i, test := range []struct {
		name        string
		identity    string
		wantSuccess bool
	}{
		{"frontend", "frontend", true},
		{"another certificate from the same CA", "other", false},
		{"wildcard is not frontend identity", "*.frontend", false},
		{"missing client certificate", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &tls.Config{ServerName: "app", RootCAs: root, MaxVersion: tls.VersionTLS12}
			if test.identity != "" {
				cert, key := issue(int64(3+i), test.identity, x509.ExtKeyUsageClientAuth)
				identity, err := tls.X509KeyPair(cert, key)
				if err != nil {
					t.Fatal(err)
				}
				client.Certificates = []tls.Certificate{identity}
			}

			toServer, toClient := net.Pipe()
			defer func() { _ = toServer.Close() }()
			defer func() { _ = toClient.Close() }()
			deadline := time.Now().Add(2 * time.Second)
			_ = toServer.SetDeadline(deadline)
			_ = toClient.SetDeadline(deadline)

			clientResult := make(chan error, 1)
			go func() { clientResult <- tls.Client(toClient, client).Handshake() }()
			serverErr := tls.Server(toServer, server).Handshake()
			clientErr := <-clientResult
			if (serverErr == nil && clientErr == nil) != test.wantSuccess {
				t.Fatalf("server handshake: %v, client handshake: %v", serverErr, clientErr)
			}
		})
	}
}
