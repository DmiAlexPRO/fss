//go:build !linux

package storage

import (
	"errors"
	"os"
)

func lockVolume(*os.File) error {
	return errors.New("storage requires Linux filesystem and locking guarantees")
}

func syncDirectory(f *os.File) error { return f.Sync() }

func regular(f *os.File) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return ErrOwnership
	}
	return nil
}

func volumeSpace(*os.File) (volumeCapacity, error) {
	return volumeCapacity{}, errors.New("storage requires Linux")
}
