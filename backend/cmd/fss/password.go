package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"unicode/utf8"

	"golang.org/x/term"
)

var errPasswordTooLong = errors.New("password is too long")

func inputPassword(ctx context.Context, input *os.File, output io.Writer, maxCharacters int) ([]byte, error) {
	fd := int(input.Fd())
	if !term.IsTerminal(fd) {
		return nil, errors.New("new password requires a terminal without input redirection")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return readTerminalPasswords(ctx, fd, output, maxCharacters)
}

func confirmPassword(output io.Writer, maxCharacters int, read func() ([]byte, error)) ([]byte, error) {
	prompt := func(message string) ([]byte, error) {
		if _, err := io.WriteString(output, message); err != nil {
			return nil, err
		}
		secret, err := read()
		_, newlineErr := io.WriteString(output, "\n")
		if errors.Is(err, errPasswordTooLong) || (err == nil && utf8.RuneCount(secret) > maxCharacters) {
			err = fmt.Errorf("password must contain at most %d Unicode characters", maxCharacters)
		}
		if err == nil {
			err = newlineErr
		}
		if err != nil {
			clear(secret)
			return nil, err
		}
		return secret, nil
	}

	secret, err := prompt("New password: ")
	if err != nil {
		return nil, fmt.Errorf("could not read password: %w", err)
	}

	confirmation, err := prompt("Confirm password: ")
	defer clear(confirmation)
	if err != nil {
		clear(secret)
		return nil, fmt.Errorf("password confirmation failed: %w", err)
	}
	if !bytes.Equal(secret, confirmation) {
		clear(secret)
		return nil, errors.New("password confirmation failed")
	}
	return secret, nil
}
