package vault

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"ssh-skill/internal/types"
)

func TestLoadVaultWrittenByLegacyWritePath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json.age")
	key, err := GenerateRandomKey()
	if err != nil {
		t.Fatal(err)
	}
	legacy := &types.Vault{Version: 1, Servers: []types.ServerConfig{{ID: "legacy", Host: "10.0.0.9", Port: 22, User: "root"}}}
	plaintext, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := Encrypt(plaintext, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encrypted, 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path, key)
	if err != nil || len(loaded.Servers) != 1 || loaded.Servers[0].ID != "legacy" {
		t.Fatalf("load legacy vault: %+v, %v", loaded, err)
	}
	loaded.Servers[0].ID = "updated"
	if err := Save(path, key, loaded); err != nil {
		t.Fatal(err)
	}
	loaded, err = Load(path, key)
	if err != nil || len(loaded.Servers) != 1 || loaded.Servers[0].ID != "updated" {
		t.Fatalf("load updated vault: %+v, %v", loaded, err)
	}
}

func TestSaveFailure(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Save(filepath.Join(blocker, "vault"), make([]byte, keyLen), &types.Vault{}); err == nil {
		t.Fatal("Save succeeded with a non-directory parent")
	}
}

func TestDecryptModifiedCiphertext(t *testing.T) {
	key, err := GenerateRandomKey()
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := Encrypt([]byte("secret"), key)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext[len(ciphertext)-1] ^= 1
	if _, err := Decrypt(ciphertext, key); err != ErrDecryptionFailed {
		t.Fatalf("modified ciphertext: %v", err)
	}
}
