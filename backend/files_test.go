package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSaveTextFilePreservesContentAndRejectsStaleVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "example.txt")
	original := []byte("  original\r\n")
	if err := os.WriteFile(path, original, 0750); err != nil {
		t.Fatal(err)
	}

	content := []byte("  updated\r\n\n  ")
	if err := saveTextFile(path, fileRevision(original), content); err != nil {
		t.Fatal(err)
	}
	if err := saveTextFile(path, fileRevision(original), []byte("stale")); !errors.Is(err, errFileChanged) {
		t.Fatalf("stale save returned %v", err)
	}
	actual, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(actual) != string(content) {
		t.Fatalf("want %q, got %q", content, actual)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0750 {
		t.Fatalf("want mode 0750, got %o", info.Mode().Perm())
	}

	if err := saveTextFile(path, fileRevision(content), nil); err != nil {
		t.Fatal(err)
	}
	empty, err := os.ReadFile(path)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty save returned %q, %v", empty, err)
	}
}
