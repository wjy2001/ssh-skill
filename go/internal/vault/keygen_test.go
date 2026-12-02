package vault

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureKeyMkdirFailure(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}

	_, err := EnsureKey(filepath.Join(blocker, ".vault-key"))
	if err == nil {
		t.Fatal("EnsureKey succeeded with a non-directory parent")
	}
}

func TestEnsureKeyRejectsInvalidLength(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".vault-key")
	if err := os.WriteFile(path, []byte("short"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureKey(path); err == nil {
		t.Fatal("EnsureKey accepted a short key")
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "short" {
		t.Fatalf("invalid key changed: %q, %v", got, err)
	}
}
