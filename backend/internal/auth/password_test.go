package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoginAndPasswordPolicy(t *testing.T) {
	for _, input := range []string{"", "\ta", "a\n", "а", "K", strings.Repeat("a", 65)} {
		if _, ok := CanonicalLogin(input); ok {
			t.Errorf("accepted invalid login %q", input)
		}
	}
	if login, ok := CanonicalLogin("  A.b-C_01 "); !ok || login != "a.b-c_01" {
		t.Fatal("failed to canonicalize an ASCII login")
	}

	if ValidPassword(strings.Repeat("🙂", 1025)) || !ValidPassword(strings.Repeat("🙂", 1024)) || ValidPassword("\xff") {
		t.Fatal("unexpected Unicode password validation")
	}

	list := filepath.Join(t.TempDir(), "blocklist.txt")
	if err := os.WriteFile(list, []byte("one-common-password\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateNewPassword([]byte("ONE-COMMON-PASSWORD"), "login", list); err == nil {
		t.Fatal("blocklisted password accepted")
	}
	if err := validateNewPassword([]byte(strings.Repeat("🙂", 15)), "login", list); err != nil {
		t.Fatal(err)
	}
	if err := validateNewPassword([]byte("another new password"), "login", filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("password accepted when policy list was unavailable")
	}
}

func TestPasswordHashAndSessionIdentifiers(t *testing.T) {
	secret := []byte("  Пароль дополняет 🔑  ")
	first, second := hashPassword(secret), hashPassword(secret)
	if first == second {
		t.Fatal("password hashes reused the salt")
	}
	if ok, err := verifyPassword(secret, first); err != nil || !ok {
		t.Fatalf("verify original password: %v", err)
	}
	if ok, err := verifyPassword([]byte(strings.TrimSpace(string(secret))), first); err != nil || ok {
		t.Fatalf("password whitespace lost: %v", err)
	}
	if _, err := verifyPassword(secret, strings.Replace(first, "m=65536", "m=2147483647", 1)); err == nil {
		t.Fatal("out-of-policy parameters accepted")
	}
	if _, err := verifyPassword(secret, dummyPassword); err != nil {
		t.Fatal(err)
	}

	id := newSessionID()
	if !ValidSessionID(id) || id == newSessionID() || tokenHash(id) != nil {
		t.Fatal("public session ID has unexpected format or can be parsed as a token")
	}
}
