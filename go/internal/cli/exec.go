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

	out := outputOptions{Verbose: *verbose, JSON: *jsonOut}
	app, cfg, err := prepareRemote(*serverID, out)
	if err != nil {
		return err
	}

	return runExec(app, cfg, *command, ssh.ExecOptions{
		Timeout: time.Duration(*timeoutSec) * time.Second,
		Connect: ssh.ConnectOptions{
			ConnectTimeout: time.Duration(*connectTimeoutSec) * time.Second,
		},
	}, out)
}

func runExec(app *App, cfg *types.ServerConfig, command string, opts ssh.ExecOptions, out outputOptions) error {
	result, execErr := ssh.ExecWithOptions(context.Background(), cfg, command, opts)

	if out.dynamicTarget {
		execErr = dynamicFailure(result.Diagnostics, execErr)
	}
	entry := execAuditEntry(cfg, result, execErr)
	if out.dynamicTarget {
		entry.Command = "[redacted]"
	}
	app.logAudit(entry, out.JSON)

	return reportExec(os.Stdout, os.Stderr, result, execErr, out)
}

// execAuditEntry builds the audit record for a command execution.
func execAuditEntry(cfg *types.ServerConfig, result *types.ExecResult, execErr error) *types.AuditEntry {
	entry := remoteAuditEntry("exec", cfg, result.ServerID, result.DurationMs, result.Diagnostics, execErr)
	entry.Command = result.Command
	entry.ExitCode = result.ExitCode
	entry.StdoutLen = len(result.Stdout)
	entry.StderrLen = len(result.Stderr)
	return entry
}
