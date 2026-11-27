package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

func readTerminalPasswords(
	ctx context.Context, fd int, output io.Writer, maxCharacters int,
) (secret []byte, err error) {
	original, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return nil, err
	}

	mode := *original
	// The canonical input queue silently discards bytes past its 4095-byte limit.
	mode.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	mode.Iflag &^= unix.ISTRIP | unix.IXON | unix.INLCR | unix.IGNCR |
		unix.ICRNL | unix.PARMRK | unix.BRKINT | unix.IGNBRK
	mode.Cflag = mode.Cflag&^(unix.CSIZE|unix.PARENB) | unix.CS8
	mode.Cc[unix.VMIN], mode.Cc[unix.VTIME] = 1, 0
	if err := unix.IoctlSetTermios(fd, unix.TCSETSF, &mode); err != nil {
		return nil, err
	}
	defer func() {
		if restoreErr := unix.IoctlSetTermios(fd, unix.TCSETSF, original); restoreErr != nil {
			clear(secret)
			secret = nil
			err = errors.Join(err, fmt.Errorf("restore terminal: %w", restoreErr))
		}
	}()

	return confirmPassword(output, maxCharacters, func() ([]byte, error) {
		return readPasswordLine(ctx, fd, original.Cc[:], maxCharacters*utf8.UTFMax)
	})
}

func readPasswordLine(ctx context.Context, fd int, controls []byte, maxBytes int) ([]byte, error) {
	line := make([]byte, 0, maxBytes)
	overflow := false
	input := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	var key [1]byte
	defer clear(key[:])

	for {
		if err := ctx.Err(); err != nil {
			return line, err
		}
		ready, err := unix.Poll(input, 100)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return line, err
		}
		if ready == 0 {
			continue
		}

		n, err := unix.Read(fd, key[:])
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		if err != nil {
			return line, err
		}
		if n == 0 {
			return line, io.EOF
		}

		value := key[0]
		switch {
		case value == '\n' || value == '\r':
			if overflow {
				return line, errPasswordTooLong
			}
			return line, nil
		case value != 0 && (value == controls[unix.VINTR] ||
			value == controls[unix.VQUIT] || value == controls[unix.VSUSP]):
			return line, context.Canceled
		case value != 0 && value == controls[unix.VEOF]:
			return line, io.EOF
		case value != 0 && value == controls[unix.VKILL]:
			clear(line)
			line = line[:0]
			overflow = false
		case value == '\b' || value == 0x7f || (value != 0 && value == controls[unix.VERASE]):
			if len(line) > 0 && !overflow {
				_, width := utf8.DecodeLastRune(line)
				clear(line[len(line)-width:])
				line = line[:len(line)-width]
			}
		case len(line) == maxBytes:
			overflow = true
		default:
			line = append(line, value)
		}
	}
}
