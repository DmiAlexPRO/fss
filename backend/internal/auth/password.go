package auth

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"

	"fss/internal/config"

	"golang.org/x/crypto/argon2"
)

const passwordPrefix = "$argon2id$v=19$m=65536,t=3,p=1$"

var loginPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
var sessionIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func CanonicalLogin(value string) (string, bool) {
	value = strings.Trim(value, " ")
	if !loginPattern.MatchString(value) {
		return "", false
	}
	return strings.ToLower(value), true
}

func ValidPassword(value string, policies ...config.PasswordPolicy) bool {
	policy := config.DefaultPasswordPolicy()
	if len(policies) > 0 {
		policy = policies[0]
	}
	return value != "" && utf8.ValidString(value) && utf8.RuneCountInString(value) <= policy.MaxCharacters
}

func ValidSessionID(value string) bool {
	return sessionIDPattern.MatchString(value)
}

func validateNewPassword(secret []byte, login, blocklist string, policies ...config.PasswordPolicy) error {
	policy := config.DefaultPasswordPolicy()
	if len(policies) > 0 {
		policy = policies[0]
	}
	count := utf8.RuneCount(secret)
	if !utf8.Valid(secret) || count < policy.MinCharacters || count > policy.MaxCharacters {
		return fmt.Errorf("password must contain from %d to %d Unicode characters", policy.MinCharacters, policy.MaxCharacters)
	}

	file, err := os.Open(blocklist)
	if err != nil {
		return errors.New("password blocklist is not readable")
	}
	defer func() { _ = file.Close() }()

	value := string(secret)
	if strings.EqualFold(login, value) {
		return errors.New("password matches login")
	}
	scanner := bufio.NewScanner(file)
	sawEntry := false
	for scanner.Scan() {
		entry := scanner.Text()
		if entry == "" {
			continue
		}
		sawEntry = true
		if strings.EqualFold(entry, value) {
			return errors.New("password matches local blocklist")
		}
	}
	if scanner.Err() != nil || !sawEntry {
		return errors.New("password blocklist is empty or invalid")
	}
	return nil
}

func hashPassword(secret []byte) string {
	salt := make([]byte, 16)
	rand.Read(salt)
	hash := argon2.IDKey(secret, salt, 3, 64*1024, 1, 32)
	return passwordPrefix + base64.RawStdEncoding.EncodeToString(salt) + "$" + base64.RawStdEncoding.EncodeToString(hash)
}

func verifyPassword(secret []byte, encoded string) (bool, error) {
	parts, ok := strings.CutPrefix(encoded, passwordPrefix)
	saltString, hashString, separator := strings.Cut(parts, "$")
	if !ok || !separator || len(saltString) != 22 || len(hashString) != 43 {
		return false, errors.New("invalid stored password hash format")
	}
	salt, saltErr := base64.RawStdEncoding.Strict().DecodeString(saltString)
	expected, hashErr := base64.RawStdEncoding.Strict().DecodeString(hashString)
	if saltErr != nil || hashErr != nil {
		return false, errors.New("invalid stored password hash components")
	}

	actual := argon2.IDKey(secret, salt, 3, 64*1024, 1, 32)
	return subtle.ConstantTimeCompare(actual, expected) == 1, nil
}

func newSessionID() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}
