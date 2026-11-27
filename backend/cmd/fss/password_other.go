//go:build !linux

package main

import (
	"context"
	"io"

	"golang.org/x/term"
)

func readTerminalPasswords(ctx context.Context, fd int, output io.Writer, maxCharacters int) ([]byte, error) {
	return confirmPassword(output, maxCharacters, func() ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return term.ReadPassword(fd)
	})
}
