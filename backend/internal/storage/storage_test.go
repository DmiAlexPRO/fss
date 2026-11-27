//go:build linux

package storage

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReservedCollisionPreservesUnknownDirectory(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	key, token := RandomKey(), RandomKey()
	if err = os.Mkdir(filepath.Join(root, key), 0700); err != nil {
		t.Fatal(err)
	}
	if err = s.CreateObject(key, token); !errors.Is(err, os.ErrExist) {
		t.Fatalf("exclusive create: %v", err)
	}
	if err = s.RemoveData(key, token, true); !errors.Is(err, ErrUnowned) {
		t.Fatalf("unknown object must skip filesystem finalization: %v", err)
	}
	if _, err = os.Stat(filepath.Join(root, key)); err != nil {
		t.Fatalf("unknown directory changed: %v", err)
	}
}

func TestOwnershipAndConfinement(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if second, e := Open(root); e == nil {
		_ = second.Close()
		t.Fatal("second writer accepted")
	}

	key, token := RandomKey(), RandomKey()
	if e := s.CreateObject(key, token); e != nil {
		t.Fatal(e)
	}
	if e := s.CreateObject(key, RandomKey()); !os.IsExist(e) {
		t.Fatalf("collision: %v", e)
	}

	f, e := s.CreateData(key, token)
	if e != nil {
		t.Fatal(e)
	}
	_, e = f.WriteString("original")
	if e = errors.Join(e, f.Close()); e != nil {
		t.Fatal(e)
	}
	if _, e = s.CreateData(key, token); !os.IsExist(e) {
		t.Fatal("overwritten data")
	}
	if e = s.RemoveData(key, RandomKey(), false); e == nil {
		t.Fatal("removed foreign object")
	}

	outside := filepath.Join(t.TempDir(), "canary")
	if e := os.WriteFile(outside, []byte("untouched"), 0600); e != nil {
		t.Fatal(e)
	}
	evil := RandomKey()
	if e := os.Symlink(filepath.Dir(outside), filepath.Join(root, evil)); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Read(evil, token); e == nil {
		t.Fatal("followed outside symlink")
	}
	if e = s.RemoveData("../../../", token, false); e == nil {
		t.Fatal("accepted traversal")
	}
	if b, _ := os.ReadFile(outside); string(b) != "untouched" {
		t.Fatal("canary changed")
	}

	if e = s.RemoveData(key, token, false); e != nil {
		t.Fatal(e)
	}
	if e = s.FinishRemove(key, token); e != nil {
		t.Fatal(e)
	}
	if e = s.FinishRemove(key, token); e != nil {
		t.Fatal(e)
	}
}
