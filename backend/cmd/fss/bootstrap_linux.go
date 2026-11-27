package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func readLocalPassword(path string, maxBytes int) ([]byte, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || maxBytes < 1 {
		return nil, errors.New("local password requires a clean absolute file path")
	}

	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, errors.New("could not open local password file")
	}
	file := os.NewFile(uintptr(fd), "local-password")
	defer func() { _ = file.Close() }()

	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG ||
		stat.Uid != uint32(os.Getuid()) || stat.Mode&0077 != 0 || stat.Nlink != 1 {
		return nil, errors.New("local password must be a private regular file owned by the command user")
	}

	secret, err := io.ReadAll(io.LimitReader(file, int64(maxBytes)+2))
	if err != nil {
		clear(secret)
		return nil, errors.New("could not read local password file")
	}
	secret = bytes.TrimSuffix(secret, []byte{'\n'})
	if len(secret) == 0 || len(secret) > maxBytes {
		clear(secret)
		return nil, errors.New("local password file has an invalid size")
	}
	return secret, nil
}
