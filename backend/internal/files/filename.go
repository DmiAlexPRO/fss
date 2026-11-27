package files

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

func ValidateFilename(name string, max int) error {
	if name == "" || name == "." || name == ".." ||
		len(name) > max || !utf8.ValidString(name) ||
		strings.ContainsAny(name, "/\\") {
		return errors.New("invalid filename")
	}

	for _, r := range name {
		if unicode.IsControl(r) {
			return errors.New("invalid filename")
		}
	}
	return nil
}
