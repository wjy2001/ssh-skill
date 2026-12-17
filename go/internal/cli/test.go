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
	timeoutSec := fs.Int("timeout", 0, "Total timeout in seconds (0 = no total limit; JumpServer probe still capped at 30s)")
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

	out := outputOptions{Verbose: *verbose, JSON: *jsonOut}
	app, cfg, err := prepareRemote(*serverID, out)
	if err != nil {
		return err
	}

	return runTest(app, cfg, time.Duration(*timeoutSec)*time.Second, ssh.ConnectOptions{
		ConnectTimeout: time.Duration(*connectTimeoutSec) * time.Second,
	}, out)
}

func runTest(app *App, cfg *types.ServerConfig, timeout time.Duration, connect ssh.ConnectOptions, out outputOptions) error {
	var result *types.TestResult
	var testErr error
	if cfg.JumpServer != nil {
		result, testErr = ssh.TestJumpServer(context.Background(), cfg, ssh.JumpServerTestOptions{
			Timeout: timeout,
			Connect: connect,
		})
	} else {
		ctx := context.Background()
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		start := time.Now()
		client, diag, connectErr := ssh.ConnectWithDiagnostics(ctx, cfg, connect)
		elapsed := time.Since(start)
		if client != nil {
			_ = client.Close()
		}

		result = &types.TestResult{
			ServerID:    cfg.ID,
			Host:        cfg.Host,
			Port:        ssh.EffectivePort(cfg),
			User:        cfg.User,
			OK:          connectErr == nil,
			DurationMs:  elapsed.Milliseconds(),
			Diagnostics: diag,
		}
		testErr = connectErr
	}

	if out.dynamicTarget && testErr != nil {
		testErr = dynamicFailure(result.Diagnostics, testErr)
		result.TargetAsset, result.TargetSystemUser = "", ""
	}
	app.logAudit(testAuditEntry(cfg, result, testErr), out.JSON)

	return reportTest(os.Stdout, os.Stderr, result, testErr, out)
}

// testAuditEntry builds the audit record for a connection test.
func testAuditEntry(cfg *types.ServerConfig, result *types.TestResult, connectErr error) *types.AuditEntry {
	entry := remoteAuditEntry("test", cfg, result.ServerID, result.DurationMs, result.Diagnostics, connectErr)
	if connectErr != nil {
		entry.ExitCode = -1
	}
	return entry
}
