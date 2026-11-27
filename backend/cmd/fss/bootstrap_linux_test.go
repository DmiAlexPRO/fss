package main

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLocalPasswordFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "password")
	if err := os.WriteFile(path, []byte("test-only password\n"), 0600); err != nil {
		t.Fatal(err)
	}
	secret, err := readLocalPassword(path, 32)
	if err != nil || string(secret) != "test-only password" {
		t.Fatal("private file was not read correctly", err)
	}
	clear(secret)

	if _, err := readLocalPassword(path, 4); err == nil {
		t.Fatal("oversized password accepted")
	}

	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readLocalPassword(path, 32); err == nil {
		t.Fatal("public password accepted")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(dir, "symlink")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readLocalPassword(link, 32); err == nil {
		t.Fatal("symlink password accepted")
	}

	hardlink := filepath.Join(dir, "hardlink")
	if err := os.Link(path, hardlink); err != nil {
		t.Fatal(err)
	}
	if _, err := readLocalPassword(path, 32); err == nil {
		t.Fatal("multiply linked password accepted")
	}

	fifo := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readLocalPassword(fifo, 32); err == nil {
		t.Fatal("FIFO password accepted")
	}
	if _, err := readLocalPassword("relative", 32); err == nil {
		t.Fatal("relative password path accepted")
	}
}
