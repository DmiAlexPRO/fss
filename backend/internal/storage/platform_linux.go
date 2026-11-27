//go:build linux

package storage

import (
	"math"
	"os"

	"golang.org/x/sys/unix"
)

func lockVolume(f *os.File) error { return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) }

func syncDirectory(f *os.File) error { return f.Sync() }

func regular(f *os.File) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return ErrOwnership
	}
	var raw unix.Stat_t
	if err = unix.Fstat(int(f.Fd()), &raw); err != nil {
		return err
	}
	if raw.Nlink != 1 {
		return ErrOwnership
	}
	return nil
}

func volumeSpace(f *os.File) (volumeCapacity, error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &st); err != nil {
		return volumeCapacity{}, err
	}
	unit := int64(st.Frsize)
	if unit == 0 {
		unit = int64(st.Bsize)
	}
	if unit <= 0 || st.Bavail > st.Blocks || uint64(st.Blocks) > uint64(math.MaxInt64/unit) {
		return volumeCapacity{}, ErrSpace
	}
	return volumeCapacity{free: int64(st.Bavail) * unit, total: int64(st.Blocks) * unit, blockSize: unit, inodes: st.Ffree}, nil
}
