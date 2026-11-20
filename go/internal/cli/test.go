package cli

import (
	"context"
	"fmt"
	"os"
	"time"

	"ssh-skill/internal/ssh"
	"ssh-skill/internal/types"
)

func cmdTest(args []string) error {
	fs := newFlagSet("test")
	serverID := fs.String("server", "", "Server identifier")
	connectTimeoutSec := fs.Int("connect-timeout", 30, "Connection timeout in seconds")
	timeoutSec := fs.Int("timeout", 0, "Total timeout in seconds (0 = only the connection timeout applies)")
	verbose := fs.Bool("verbose", false, "Print stage timings and retries to stderr")
	jsonOut := fs.Bool("json", false, "Print a single JSON object to stdout")
	const usage = "test --server <id> [flags]"
	help, err := parseSubcommandFlags(fs, usage, args)
	if err != nil {
		return err
	}
	if help {
		return nil
	}

	if *serverID == "" {
		return fmt.Errorf("missing required flag: --server")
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

	cfg, err := resolveServer(app, *serverID)
	if err != nil {
		return reportFailure(os.Stdout, fmt.Errorf("server '%s': %w", *serverID, err), outputOptions{JSON: *jsonOut})
	}

	ctx := context.Background()
	if *timeoutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(*timeoutSec)*time.Second)
		defer cancel()
	}

	start := time.Now()
	client, diag, connectErr := ssh.ConnectWithDiagnostics(ctx, cfg, ssh.ConnectOptions{
		ConnectTimeout: time.Duration(*connectTimeoutSec) * time.Second,
	})
	elapsed := time.Since(start)
	if client != nil {
		_ = client.Close()
	}

	result := &types.TestResult{
		ServerID:    cfg.ID,
		Host:        cfg.Host,
		Port:        cfg.Port,
		User:        cfg.User,
		OK:          connectErr == nil,
		DurationMs:  elapsed.Milliseconds(),
		Diagnostics: diag,
	}

	app.logAudit(testAuditEntry(cfg, result, connectErr), *jsonOut)

	return reportTest(os.Stdout, os.Stderr, result, connectErr, outputOptions{Verbose: *verbose, JSON: *jsonOut})
}

// testAuditEntry builds the audit record for a connection test.
func testAuditEntry(cfg *types.ServerConfig, result *types.TestResult, connectErr error) *types.AuditEntry {
	exitCode := 0
	if connectErr != nil {
		exitCode = -1
	}
	entry := &types.AuditEntry{
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
		Action:       "test",
		ServerID:     result.ServerID,
		ServerHost:   hostPort(cfg.Host, cfg.Port),
		ExitCode:     exitCode,
		DurationMs:   result.DurationMs,
		ErrorKind:    kindOf(result.Diagnostics, connectErr),
		ErrorMessage: messageOf(result.Diagnostics, connectErr),
	}
	if result.Diagnostics != nil {
		entry.RetryCount = result.Diagnostics.RetryCount
	}
	return entry
}
