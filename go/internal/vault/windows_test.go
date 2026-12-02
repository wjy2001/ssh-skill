//go:build windows

package vault

import (
	"os"
	"path/filepath"
	"testing"

	"ssh-skill/internal/types"
)

func TestWindowsSaveLongPath(t *testing.T) {
	dir := t.TempDir()
	for len(dir) < 280 {
		dir = filepath.Join(dir, "long-directory-name")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Skipf("long path unavailable: %v", err)
	}
	path := filepath.Join(dir, "servers.json.age")
	key, err := GenerateRandomKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(path, key, &types.Vault{Version: 1, Servers: []types.ServerConfig{{ID: "long"}}}); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path, key)
	if err != nil || len(loaded.Servers) != 1 || loaded.Servers[0].ID != "long" {
		t.Fatalf("load long path: %+v, %v", loaded, err)
	}
}
