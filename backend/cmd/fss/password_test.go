package main

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

type passwordOutput struct {
	writesLeft int
}

func (w *passwordOutput) Write(p []byte) (int, error) {
	if w.writesLeft == 0 {
		return 0, io.ErrClosedPipe
	}
	w.writesLeft--
	return len(p), nil
}

func TestConfirmPasswordStopsOnOutputError(t *testing.T) {
	for _, tc := range []struct {
		name       string
		writesLeft int
		wantReads  int
	}{
		{"first prompt", 0, 0},
		{"first newline", 1, 1},
		{"confirmation prompt", 2, 1},
		{"confirmation newline", 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var inputs [][]byte
			read := func() ([]byte, error) {
				input := []byte("sample")
				inputs = append(inputs, input)
				return input, nil
			}
			secret, err := confirmPassword(&passwordOutput{tc.writesLeft}, 32, read)
			if secret != nil || !errors.Is(err, io.ErrClosedPipe) || len(inputs) != tc.wantReads {
				t.Fatalf("returned %d bytes, error %v, reads %d", len(secret), err, len(inputs))
			}
			for _, input := range inputs {
				if !bytes.Equal(input, make([]byte, len(input))) {
					t.Fatal("retained password bytes after an output error")
				}
			}
		})
	}
}
