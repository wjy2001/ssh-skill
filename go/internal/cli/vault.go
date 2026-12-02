package cli

import (
	"encoding/hex"
	"fmt"

	"ssh-skill/internal/vault"
)

func cmdVault(args []string) error {
	if len(args) < 1 {
		fmt.Print(vaultUsage())
		return nil
	}

	switch args[0] {
	case "init":
		return cmdVaultInit(args[1:])
	case "--help", "-h", "help":
		fmt.Print(vaultUsage())
		return nil
	default:
		return fmt.Errorf("unknown vault subcommand: %s (see 'ssh-skill vault --help')", args[0])
	}
}

func vaultUsage() string {
	return `Usage: ssh-skill vault <subcommand>

Subcommands:
  init    Initialize the vault key and configuration file (idempotent)

Run 'ssh-skill vault init --help' for details.
`
}

// cmdVaultInit initializes the key and configuration file. It parses its own
// flags first, so "-h"/"--help" prints usage and returns without creating or
// rewriting anything, and an unknown flag is an error instead of an init.
func cmdVaultInit(args []string) error {
	fs := newFlagSet("vault init")
	help, err := parseSubcommandFlags(fs, "vault init", args)
	if err != nil {
		return err
	}
	if help {
		return nil
	}

	app, err := Load()
	if err != nil {
		return err
	}
	// Save before reporting success so a failed write does not print a
	// success message.
	if err := app.Save(); err != nil {
		return err
	}
	fmt.Printf("Vault initialized.\n")
	fmt.Printf("  Config directory: %s\n", app.ConfigDir)
	fmt.Printf("  Vault file:       %s\n", app.VaultPath)
	fmt.Printf("  Key length:       %d bytes\n", len(app.VaultKey))
	fmt.Printf("  Servers:          %d\n", len(app.Vault.Servers))
	fmt.Println("Vault key and empty configuration file created.")
	return nil
}

// encryptField encrypts a plaintext value using the vault key.
func encryptField(vaultKey []byte, plaintext string) (string, error) {
	encrypted, err := vault.Encrypt([]byte(plaintext), vaultKey)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(encrypted), nil
}

// decryptField decrypts an encrypted hex-encoded value using the vault key.
func decryptField(vaultKey []byte, hexCiphertext string) (string, error) {
	encrypted, err := hex.DecodeString(hexCiphertext)
	if err != nil {
		return "", fmt.Errorf("decrypt: invalid hex: %w", err)
	}
	plaintext, err := vault.Decrypt(encrypted, vaultKey)
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}
