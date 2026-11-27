//go:build linux

package storage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func openResourceTestVolume(t *testing.T, env string) (*Store, string, unix.Statfs_t) {
	t.Helper()
	mount := os.Getenv(env)
	if mount == "" {
		t.Skipf("%s must point to an isolated test tmpfs mount", env)
	}
	mount = filepath.Clean(mount)
	var fs unix.Statfs_t
	if err := unix.Statfs(mount, &fs); err != nil {
		t.Fatal(err)
	}
	var target, parent unix.Stat_t
	if err := unix.Stat(mount, &target); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(filepath.Dir(mount), &parent); err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(mount) || fs.Type != unix.TMPFS_MAGIC || target.Dev == parent.Dev {
		t.Fatal("resource exhaustion requires its own tmpfs mount")
	}

	root, err := os.MkdirTemp(mount, "storage-resource-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})

	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, root, fs
}

func TestVolumeByteExhaustion(t *testing.T) {
	store, root, fs := openResourceTestVolume(t, "FSS_TEST_BYTE_VOLUME")
	const maximum = 512 << 10
	if size := int64(fs.Bsize) * int64(fs.Blocks); size <= 0 || size > maximum {
		t.Fatal("byte exhaustion test requires a tmpfs of at most 512 KiB")
	}
	if _, err := store.ReserveObject(); !errors.Is(err, ErrSpace) {
		t.Fatalf("object reservation accepted below the byte reserve: %v", err)
	}

	key, token := RandomKey(), RandomKey()
	if err := store.CreateObject(key, token); err != nil {
		t.Fatal(err)
	}
	data, err := store.CreateData(key, token)
	if err != nil {
		t.Fatal(err)
	}
	const canary = "existing bytes remain intact"
	_, writeErr := data.WriteString(canary)
	if err := errors.Join(writeErr, data.Close()); err != nil {
		t.Fatal(err)
	}

	fillerPath := filepath.Join(root, "byte-filler")
	filler, err := os.Create(fillerPath)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr = filler.Write(make([]byte, maximum+4096))
	if err := filler.Close(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(writeErr, unix.ENOSPC) {
		t.Fatalf("real write did not encounter byte ENOSPC: %v", writeErr)
	}

	data, err = store.Read(key, token)
	if err != nil {
		t.Fatal(err)
	}
	content, readErr := io.ReadAll(data)
	if err := errors.Join(readErr, data.Close()); err != nil || string(content) != canary {
		t.Fatalf("existing object changed under byte exhaustion: %v", err)
	}

	if err := store.RemoveData(key, token, false); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishRemove(key, token); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "after-delete"), []byte("page available"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestShortWritesRespectBlockFloor(t *testing.T) {
	store, root, _ := openResourceTestVolume(t, "FSS_TEST_BYTE_VOLUME")
	space, err := volumeSpace(store.lock)
	if err != nil {
		t.Fatal(err)
	}
	store.reserveFloor.Percent = 0
	store.reserveFloor.Inodes = 0
	store.reserveFloor.Bytes = space.free - 2*space.blockSize + 1
	release, err := store.Reserve(1)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := store.Reserve(1); !errors.Is(err, ErrSpace) {
		t.Fatalf("two pending short writes cross the floor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "short"), []byte{1}, 0600); err != nil {
		t.Fatal(err)
	}
	release()
	after, err := volumeSpace(store.lock)
	if err != nil || after.free < store.reserveFloor.Bytes || after.free >= space.free {
		t.Fatalf("unexpected physical space after writing one byte: %+v, %v", after, err)
	}
	if _, err := store.Reserve(1); !errors.Is(err, ErrSpace) {
		t.Fatalf("accepted a write with less than a full block available: %v", err)
	}
}

func TestVolumeInodeReserveAndExhaustion(t *testing.T) {
	store, root, fs := openResourceTestVolume(t, "FSS_TEST_INODE_VOLUME")
	if fs.Files < 48 || fs.Files > 128 {
		t.Fatal("inode exhaustion test requires a tmpfs limited to 48–128 inodes")
	}

	space, err := volumeSpace(store.lock)
	if err != nil {
		t.Fatal(err)
	}
	free := space.free
	floor := max(space.total/20, 1<<30)
	if free <= floor {
		t.Fatal("inode test volume needs more free bytes than the byte reserve")
	}

	releaseBytes, err := store.Reserve(free - floor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reserve(1); !errors.Is(err, ErrSpace) {
		t.Fatalf("exceeded byte floor with in-flight reservation: %v", err)
	}
	releaseBytes()
	releaseBytes()
	if _, err := store.Reserve(free - floor + 1); !errors.Is(err, ErrSpace) {
		t.Fatalf("released reservation moved byte floor: %v", err)
	}

	key, token := RandomKey(), RandomKey()
	if err := store.CreateObject(key, token); err != nil {
		t.Fatal(err)
	}

	var fillers []string
	fillTo := func(want uint64) {
		t.Helper()
		space, err := volumeSpace(store.lock)
		if err != nil {
			t.Fatal(err)
		}
		available := space.inodes
		if available < want || available > 128 {
			t.Fatalf("unexpected available inodes: %d", available)
		}
		for range available - want {
			path := filepath.Join(root, fmt.Sprintf("inode-filler-%d", len(fillers)))
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			fillers = append(fillers, path)
		}
	}

	fillTo(37)
	releaseObject, err := store.ReserveObject()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveObject(); !errors.Is(err, ErrSpace) {
		t.Fatalf("exceeded inode floor with in-flight reservation: %v", err)
	}
	releaseObject()

	fillTo(34)
	if _, err := store.ReserveObject(); !errors.Is(err, ErrSpace) {
		t.Fatalf("object accepted below inode reserve: %v", err)
	}

	fillTo(0)
	if data, err := store.CreateData(key, token); !errors.Is(err, unix.ENOSPC) {
		if data != nil {
			_ = data.Close()
		}
		t.Fatalf("real create did not encounter inode ENOSPC: %v", err)
	}

	if err := store.RemoveData(key, token, true); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishRemove(key, token); err != nil {
		t.Fatal(err)
	}

	for _, path := range fillers {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	releaseObject, err = store.ReserveObject()
	if err != nil {
		t.Fatalf("object reservation did not recover after freeing inodes: %v", err)
	}
	releaseObject()
}
