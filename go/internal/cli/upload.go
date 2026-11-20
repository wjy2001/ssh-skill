package cli

import (
	"context"
	"fmt"
	"os"
	"time"

	"ssh-skill/internal/ssh"
	"ssh-skill/internal/types"
)

// transferCommand describes one direction of the shared upload/download flow.
type transferCommand struct {
	action   string // flag-set name and audit action
	progress string // in-flight progress label
	verb     string // completion verb
	prep     string // preposition joining the direction to the target
	transfer func(ctx context.Context, cfg *types.ServerConfig, local, remote string, opts ssh.TransferOptions, onProgress types.ProgressCallback) (*types.FileTransferResult, error)
}

func cmdUpload(args []string) error {
	return runTransferCommand(args, transferCommand{
		action: "upload", progress: "Uploading", verb: "Uploaded", prep: "to",
		transfer: func(ctx context.Context, cfg *types.ServerConfig, local, remote string, opts ssh.TransferOptions, onProgress types.ProgressCallback) (*types.FileTransferResult, error) {
			return ssh.UploadWithOptions(ctx, cfg, local, remote, opts, onProgress)
		},
	})
}

// runTransferCommand runs the flags, resolution, progress, audit and reporting
// pipeline shared by upload and download. transfer maps (local, remote) onto
// the direction-specific entry point.
func runTransferCommand(args []string, cmd transferCommand) error {
	fs := newFlagSet(cmd.action)
	serverID := fs.String("server", "", "Server identifier")
	localPath := fs.String("local", "", "Local file path")
	remotePath := fs.String("remote", "", "Remote file path")
	flags := bindTransferFlags(fs)
	usage := cmd.action + " --server <id> --local <path> --remote <path> [flags]"
	help, err := parseSubcommandFlags(fs, usage, args)
	if err != nil {
		return err
	}
	if help {
		return nil
	}

	if *serverID == "" || *localPath == "" || *remotePath == "" {
		return fmt.Errorf("missing required flags: --server, --local and --remote are required")
	}

	opts, out, err := flags.options()
	if err != nil {
		return err
	}

	app, err := Load()
	if err != nil {
		return err
	}

	cfg, err := resolveServer(app, *serverID)
	if err != nil {
		return reportFailure(os.Stdout, fmt.Errorf("server '%s': %w", *serverID, err), out)
	}

	// The progress bar is stderr-only and meaningless next to a JSON document.
	var progress types.ProgressCallback
	if !out.JSON {
		progress = func(transferred, total int64, elapsed time.Duration) {
			renderProgress(cmd.progress, transferred, total, elapsed)
		}
	}

	result, transferErr := cmd.transfer(context.Background(), cfg, *localPath, *remotePath, opts, progress)
	if result == nil {
		result = &types.FileTransferResult{
			ServerID:    cfg.ID,
			Path:        *remotePath,
			Diagnostics: &types.DiagnosticInfo{},
		}
	}

	if !out.JSON {
		if transferErr != nil {
			fmt.Fprintln(os.Stderr) // terminate the in-place progress line
		} else {
			finishProgress(cmd.progress, result.SizeBytes, time.Duration(result.DurationMs)*time.Millisecond)
		}
	}

	app.logAudit(transferAuditEntry(cmd.action, cfg, *remotePath, result, transferErr), out.JSON)

	summary := fmt.Sprintf("%s %d bytes %s %s:%s (%dms)",
		cmd.verb, result.SizeBytes, cmd.prep, result.ServerID, result.Path, result.DurationMs)
	return reportTransfer(os.Stdout, os.Stderr, cmd.action, summary, result, transferErr, out)
}

// transferAuditEntry builds the audit record for an upload or download.
func transferAuditEntry(action string, cfg *types.ServerConfig, remotePath string, result *types.FileTransferResult, transferErr error) *types.AuditEntry {
	entry := &types.AuditEntry{
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
		Action:       action,
		ServerID:     result.ServerID,
		ServerHost:   hostPort(cfg.Host, cfg.Port),
		Path:         remotePath,
		DurationMs:   result.DurationMs,
		ErrorKind:    kindOf(result.Diagnostics, transferErr),
		ErrorMessage: messageOf(result.Diagnostics, transferErr),
	}
	if result.Diagnostics != nil {
		entry.RetryCount = result.Diagnostics.RetryCount
	}
	return entry
}
