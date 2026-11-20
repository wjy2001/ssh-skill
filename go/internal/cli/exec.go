package cli

import (
	"context"
	"fmt"
	"os"
	"time"

	"ssh-skill/internal/ssh"
	"ssh-skill/internal/types"
)

func cmdExec(args []string) error {
	fs := newFlagSet("exec")
	serverID := fs.String("server", "", "Server identifier")
	command := fs.String("command", "", "Command to execute")
	timeoutSec := fs.Int("timeout", 30, "Total command timeout in seconds (0 = no session timeout)")
	connectTimeoutSec := fs.Int("connect-timeout", 30, "Connection timeout in seconds")
	verbose := fs.Bool("verbose", false, "Print stage timings and retries to stderr")
	jsonOut := fs.Bool("json", false, "Print a single JSON object to stdout")
	const usage = "exec --server <id> --command <cmd> [flags]"
	help, err := parseSubcommandFlags(fs, usage, args)
	if err != nil {
		return err
	}
	if help {
		return nil
	}

	if *serverID == "" || *command == "" {
		return fmt.Errorf("missing required flags: --server and --command are required")
	}
	if *timeoutSec < 0 {
		return fmt.Errorf("invalid --timeout %d: must be >= 0", *timeoutSec)
	}
	if *connectTimeoutSec < 0 {
		return fmt.Errorf("invalid --connect-timeout %d: must be >= 0", *connectTimeoutSec)
	}

	app, err := Load()
	if err != nil {
		return err
	}

	// resolveServer returns a decrypted copy of the vault entry, so ssh.Exec
	// never sees the still-encrypted password stored in app.Vault.
	cfg, err := resolveServer(app, *serverID)
	if err != nil {
		return reportFailure(os.Stdout, fmt.Errorf("server '%s': %w", *serverID, err), outputOptions{JSON: *jsonOut})
	}

	result, execErr := ssh.ExecWithOptions(context.Background(), cfg, *command, ssh.ExecOptions{
		Timeout: time.Duration(*timeoutSec) * time.Second,
		Connect: ssh.ConnectOptions{
			ConnectTimeout: time.Duration(*connectTimeoutSec) * time.Second,
		},
	})

	// Defensive nil check: ssh.ExecWithOptions only returns nil on programmer
	// error, but an audit entry must still be written.
	if result == nil {
		result = &types.ExecResult{
			ServerID:    cfg.ID,
			Command:     *command,
			ExitCode:    -1,
			Diagnostics: &types.DiagnosticInfo{},
		}
	}

	app.logAudit(execAuditEntry(cfg, result, execErr), *jsonOut)

	return reportExec(os.Stdout, os.Stderr, result, execErr, outputOptions{Verbose: *verbose, JSON: *jsonOut})
}

// execAuditEntry builds the audit record for a command execution.
func execAuditEntry(cfg *types.ServerConfig, result *types.ExecResult, execErr error) *types.AuditEntry {
	entry := &types.AuditEntry{
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
		Action:       "exec",
		ServerID:     result.ServerID,
		ServerHost:   hostPort(cfg.Host, cfg.Port),
		Command:      result.Command,
		ExitCode:     result.ExitCode,
		StdoutLen:    len(result.Stdout),
		StderrLen:    len(result.Stderr),
		DurationMs:   result.DurationMs,
		ErrorKind:    kindOf(result.Diagnostics, execErr),
		ErrorMessage: messageOf(result.Diagnostics, execErr),
	}
	if result.Diagnostics != nil {
		entry.RetryCount = result.Diagnostics.RetryCount
	}
	return entry
}
