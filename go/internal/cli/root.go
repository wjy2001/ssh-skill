// Package cli implements the ssh-skill command-line interface.
// Each subcommand is defined in its own file and registered in root.go.
package cli

import (
	"errors"
	"fmt"
	"os"

	"ssh-skill/internal/audit"
	"ssh-skill/internal/config"
	"ssh-skill/internal/types"
	"ssh-skill/internal/vault"
)

// version holds the build-injected version string. Set via SetVersion() from
// main.go. Defaults to "dev" when built from source without ldflags.
var version = "dev"

// SetVersion is called by main.go to inject the build-time version string.
func SetVersion(v string) {
	if v != "" {
		version = v
	}
}

// App holds the runtime state shared across all subcommands.
type App struct {
	Vault     *types.Vault
	VaultKey  []byte
	VaultPath string
	AuditLog  *audit.Logger
	ConfigDir string
}

// ReportedError wraps a failure whose message a subcommand has already printed
// in its own format (a "FAILED:" line, a usage hint, or a --json document).
// main.go exits non-zero without printing it a second time.
type ReportedError struct {
	err error
}

func (e *ReportedError) Error() string { return e.err.Error() }

func (e *ReportedError) Unwrap() error { return e.err }

// reported marks err as already shown to the user.
func reported(err error) error {
	if err == nil {
		return nil
	}
	return &ReportedError{err: err}
}

// IsReported reports whether err was already printed by the subcommand.
func IsReported(err error) bool {
	var target *ReportedError
	return errors.As(err, &target)
}

// logAudit appends the entry to the audit log as a best-effort side effect. A
// write failure only warns outside --json mode, where stderr must stay free of
// unstructured text.
func (a *App) logAudit(entry *types.AuditEntry, quiet bool) {
	if a == nil || a.AuditLog == nil || entry == nil {
		return
	}
	if err := a.AuditLog.Log(entry); err != nil && !quiet {
		fmt.Fprintf(os.Stderr, "warning: audit log write failed: %v\n", err)
	}
}

// Load initializes the application state: config directory, vault key, vault data.
func Load() (*App, error) {
	configDir, err := config.Dir()
	if err != nil {
		return nil, fmt.Errorf("resolve config dir: %w", err)
	}

	keyPath, err := config.VaultKeyPath()
	if err != nil {
		return nil, fmt.Errorf("resolve key path: %w", err)
	}

	vaultKey, err := vault.EnsureKey(keyPath)
	if err != nil {
		return nil, fmt.Errorf("ensure vault key: %w", err)
	}

	vaultPath, err := config.VaultFilePath()
	if err != nil {
		return nil, fmt.Errorf("resolve vault path: %w", err)
	}

	v, err := vault.Load(vaultPath, vaultKey)
	if err != nil {
		return nil, fmt.Errorf("load vault: %w", err)
	}

	auditPath, err := config.AuditLogPath()
	if err != nil {
		return nil, fmt.Errorf("resolve audit path: %w", err)
	}

	auditLog, err := audit.NewLogger(auditPath)
	if err != nil {
		return nil, fmt.Errorf("init audit: %w", err)
	}

	return &App{
		Vault:     v,
		VaultKey:  vaultKey,
		VaultPath: vaultPath,
		AuditLog:  auditLog,
		ConfigDir: configDir,
	}, nil
}

// Save persists the current vault state to disk.
func (a *App) Save() error {
	return vault.Save(a.VaultPath, a.VaultKey, a.Vault)
}

// Run executes the CLI with the given arguments.
// It dispatches to the appropriate subcommand.
func Run(args []string) error {
	if len(args) < 2 {
		printUsage()
		return nil
	}

	cmd := args[1]
	cmdArgs := args[2:]

	switch cmd {
	case "list":
		return cmdList(cmdArgs)
	case "add":
		return cmdAdd(cmdArgs)
	case "remove":
		return cmdRemove(cmdArgs)
	case "exec":
		return cmdExec(cmdArgs)
	case "upload":
		return cmdUpload(cmdArgs)
	case "download":
		return cmdDownload(cmdArgs)
	case "test":
		return cmdTest(cmdArgs)
	case "vault":
		return cmdVault(cmdArgs)
	case "--version", "-V":
		fmt.Printf("ssh-skill %s\n", version)
		return nil
	case "--help", "-h", "help":
		printUsage()
		return nil
	default:
		printUsage()
		return fmt.Errorf("unknown command: %s", cmd)
	}
}

func printUsage() {
	fmt.Println(`ssh-skill — secure SSH remote operations

Usage:
  ssh-skill list                    List all configured servers
  ssh-skill add                     Add a new server configuration
  ssh-skill remove --id <id>        Remove a server configuration
  ssh-skill exec --server <id> --command <cmd>  Execute a command
  ssh-skill upload --server <id> --local <path> --remote <path>  Upload a file
  ssh-skill download --server <id> --remote <path> --local <path>  Download a file
  ssh-skill test --server <id>      Test SSH connection
  ssh-skill vault init              Initialize vault key and config
  ssh-skill --version, -V           Print version

Use 'ssh-skill <command> --help' for detailed options.`)
}
