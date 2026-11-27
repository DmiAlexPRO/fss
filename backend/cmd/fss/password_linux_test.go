package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestInputPasswordPTY(t *testing.T) {
	const maxCharacters = 4096
	lastRune := strings.Repeat("🙂", maxCharacters-1)
	for _, tc := range []struct {
		name, first, second, want, wantMessage string
		wantError                              error
		cancel                                 bool
	}{
		{
			name:   "ASCII limit",
			first:  strings.Repeat("a", maxCharacters),
			second: strings.Repeat("a", maxCharacters),
			want:   strings.Repeat("a", maxCharacters),
		},
		{
			name:   "Unicode limit",
			first:  lastRune + "🍀",
			second: lastRune + "🍀",
			want:   lastRune + "🍀",
		},
		{
			name:        "different tails",
			first:       lastRune + "🍀",
			second:      lastRune + "🙂",
			wantMessage: "password confirmation failed",
		},
		{
			name:        "first over character limit",
			first:       strings.Repeat("a", maxCharacters+1),
			wantMessage: "could not read password: password must contain at most 4096 Unicode characters",
		},
		{
			name:        "confirmation over byte limit",
			first:       lastRune + "🍀",
			second:      lastRune + "🍀🍀",
			wantMessage: "password confirmation failed: password must contain at most 4096 Unicode characters",
		},
		{
			name:   "UTF-8 erase",
			first:  "test 🙂\x7fpassword!\b",
			second: "test password",
			want:   "test password",
		},
		{
			name:      "interrupt",
			first:     "partial\x03",
			wantError: context.Canceled,
		},
		{
			name:      "confirmation EOF",
			first:     "new password",
			second:    "partial\x04",
			wantError: io.EOF,
		},
		{
			name:      "context cancellation",
			cancel:    true,
			wantError: context.Canceled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			master, slave := openPasswordPTY(t)
			fd := int(slave.Fd())
			original, err := unix.IoctlGetTermios(fd, unix.TCGETS)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			deadline, _ := ctx.Deadline()
			if err := master.SetWriteDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			prompts := make(passwordPrompts, 2)
			type result struct {
				secret []byte
				err    error
			}
			done := make(chan result, 1)
			go func() {
				secret, err := inputPassword(ctx, slave, prompts, maxCharacters)
				done <- result{secret, err}
			}()
			awaitPasswordPrompt(t, ctx, prompts, "New password: ")
			mode, err := unix.IoctlGetTermios(fd, unix.TCGETS)
			if err != nil || mode.Lflag&(unix.ECHO|unix.ECHONL|unix.ICANON) != 0 {
				t.Fatal("terminal is not in hidden noncanonical input mode", err)
			}
			if tc.cancel {
				cancel()
			} else {
				if _, err := io.WriteString(master, tc.first+"\n"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.second != "" {
				awaitPasswordPrompt(t, ctx, prompts, "Confirm password: ")
				if _, err := io.WriteString(master, tc.second+"\r"); err != nil {
					t.Fatal(err)
				}
			}
			var got result
			select {
			case got = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("password prompt did not finish")
			}
			defer clear(got.secret)
			if string(got.secret) != tc.want || (tc.want == "" && got.secret != nil) {
				t.Fatalf("unexpected password result of %d bytes", len(got.secret))
			}
			switch {
			case tc.wantError != nil:
				if !errors.Is(got.err, tc.wantError) {
					t.Fatalf("expected %v, got %v", tc.wantError, got.err)
				}
			case tc.wantMessage != "":
				if got.err == nil || got.err.Error() != tc.wantMessage {
					t.Fatalf("expected %q, got %v", tc.wantMessage, got.err)
				}
			default:
				if got.err != nil {
					t.Fatal(got.err)
				}
			}
			restored, err := unix.IoctlGetTermios(fd, unix.TCGETS)
			if err != nil || *restored != *original {
				t.Fatal("terminal settings were not restored", err)
			}
			if pending, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCINQ); err != nil || pending != 0 {
				t.Fatalf("unexpected PTY echo (%d bytes): %v", pending, err)
			}
		})
	}
}

type passwordPrompts chan string

func (p passwordPrompts) Write(data []byte) (int, error) {
	if string(data) != "\n" {
		p <- string(data)
	}
	return len(data), nil
}

func awaitPasswordPrompt(t *testing.T, ctx context.Context, prompts passwordPrompts, want string) {
	t.Helper()
	select {
	case got := <-prompts:
		if got != want {
			t.Fatalf("expected %q, got %q", want, got)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %q", want)
	}
}

func openPasswordPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENODEV) {
		t.Skip("Linux devpts is unavailable", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close() })
	fd := int(master.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = slave.Close() })
	return master, slave
}
