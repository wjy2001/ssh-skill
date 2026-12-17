// Package config handles configuration resolution and defaults.
package config

import (
	"os"
	"path/filepath"
)

const (
	// DefaultConfigDir is the default directory for ssh-skill configuration.
	DefaultConfigDir = ".ssh-skill"

	// EnvConfigDir overrides the default configuration directory.
	EnvConfigDir = "SSH_SKILL_CONFIG_DIR"
)

// Paths holds the configuration directory and the paths derived from it.
type Paths struct {
	Dir      string
	VaultKey string
	Vault    string
	AuditLog string
}

// Resolve uses SSH_SKILL_CONFIG_DIR when set and nonempty, otherwise ~/.ssh-skill/.
func Resolve() (Paths, error) {
	dir := os.Getenv(EnvConfigDir)
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return Paths{}, err
		}
		dir = filepath.Join(home, DefaultConfigDir)
	}
	return Paths{
		Dir:      dir,
		VaultKey: filepath.Join(dir, ".vault-key"),
		Vault:    filepath.Join(dir, "servers.json.age"),
		AuditLog: filepath.Join(dir, "audit.log"),
	}, nil
}
