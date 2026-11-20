package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"

	"ssh-skill/internal/types"
)

// transferBufferSize is the buffer size used for file transfers (256KB).
// Larger than io.Copy default (32KB) for better throughput on high-latency links.
const transferBufferSize = 256 * 1024

// TransferOptions customizes an upload/download.
type TransferOptions struct {
	// Timeout bounds the whole transfer (all attempts). Zero means no extra
	// timeout; only the caller's ctx bounds the work.
	Timeout time.Duration
	// Connect configures dial/handshake/keepalive behaviour. Its
	// Retry.MaxAttempts bounds whole-transfer attempts (default 3).
	Connect ConnectOptions
	// SFTP configures packet size, per-file concurrency and stall detection.
	SFTP SFTPConfig
}

// transferProgress is a shared, lock-free timestamp updated on every byte moved
// by the reader/writer wrappers. The stall watchdog reads it.
type transferProgress struct {
	last int64 // UnixNano
}

func newTransferProgress() *transferProgress {
	p := &transferProgress{}
	p.mark()
	return p
}

func (p *transferProgress) mark() {
	atomic.StoreInt64(&p.last, time.Now().UnixNano())
}

func (p *transferProgress) idle() time.Duration {
	last := atomic.LoadInt64(&p.last)
	if last == 0 {
		return 0
	}
	return time.Duration(time.Now().UnixNano() - last)
}

// progressMeter reports transfer progress for both directions.
type progressMeter struct {
	total   int64
	moved   int64
	start   time.Time
	last    time.Time
	onTick  types.ProgressCallback
	onBytes func()
}

func newProgressMeter(total int64, onTick types.ProgressCallback, onBytes func()) *progressMeter {
	now := time.Now()
	return &progressMeter{total: total, start: now, last: now, onTick: onTick, onBytes: onBytes}
}

func (m *progressMeter) advance(n int) {
	m.moved += int64(n)
	if m.onBytes != nil {
		m.onBytes()
	}
	// Fire at most 10 times per second. Never emit the 100% state here: the
	// single final tick is sent after the destination has been replaced.
	if m.onTick != nil && m.moved < m.total && time.Since(m.last) >= 100*time.Millisecond {
		m.onTick(m.moved, m.total, time.Since(m.start))
		m.last = time.Now()
	}
}

// progressReader feeds pkg/sftp File.ReadFrom (concurrent writes). Size lets
// the library split the file across concurrent write requests.
type progressReader struct {
	r io.Reader
	m *progressMeter
}

func (pr *progressReader) Read(p []byte) (int, error) {
	n, err := pr.r.Read(p)
	pr.m.advance(n)
	return n, err
}

func (pr *progressReader) Size() int64 { return pr.m.total }

// progressWriter is the download counterpart, driven by File.WriteTo.
type progressWriter struct {
	w io.Writer
	m *progressMeter
}

func (pw *progressWriter) Write(p []byte) (int, error) {
	n, err := pw.w.Write(p)
	pw.m.advance(n)
	return n, err
}

// UploadWithOptions uploads localPath to remotePath with explicit options.
// The cfg must have its password already decrypted (done by the CLI layer).
func UploadWithOptions(ctx context.Context, cfg *types.ServerConfig, localPath, remotePath string, opts TransferOptions, onProgress types.ProgressCallback) (*types.FileTransferResult, error) {
	return transferFile(ctx, cfg, transferUpload, localPath, remotePath, opts, onProgress)
}

// DownloadWithOptions downloads remotePath to localPath with explicit options.
func DownloadWithOptions(ctx context.Context, cfg *types.ServerConfig, remotePath, localPath string, opts TransferOptions, onProgress types.ProgressCallback) (*types.FileTransferResult, error) {
	return transferFile(ctx, cfg, transferDownload, localPath, remotePath, opts, onProgress)
}

type transferDirection int

const (
	transferUpload transferDirection = iota
	transferDownload
)

// transferFile runs the shared retry/validation/diagnostics pipeline for both
// directions. A failed attempt reconnects from scratch; the outer loop is the
// only retry budget, so a transfer never nests connection retries (at most
// Retry.MaxAttempts dials end to end, 3 by default).
func transferFile(ctx context.Context, cfg *types.ServerConfig, dir transferDirection, localPath, remotePath string, opts TransferOptions, onProgress types.ProgressCallback) (*types.FileTransferResult, error) {
	serverID := ""
	if cfg != nil {
		serverID = cfg.ID
	}
	result := &types.FileTransferResult{
		ServerID:    serverID,
		Path:        remotePath,
		Diagnostics: &types.DiagnosticInfo{},
	}

	// Pre-flight the local source: missing/permission/directory failures are
	// permanent and must not connect or retry.
	if dir == transferUpload {
		info, err := os.Stat(localPath)
		if err != nil {
			return failTransferBeforeStart(result, err)
		}
		if info.IsDir() {
			return failTransferBeforeStart(result, fmt.Errorf("%w: local path %s is a directory", ErrConfigInvalid, localPath))
		}
	}

	opts.SFTP = withSFTPDefaults(opts.SFTP)

	totalStart := time.Now()
	transferCtx := ctx
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		transferCtx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	retryCfg := opts.Connect.retryConfig()
	connectOpts := opts.Connect
	connectOpts.Retry.MaxAttempts = 1 // one dial per attempt; see the loop bound

	var lastErr error
	for attempt := 1; attempt <= retryCfg.MaxAttempts; attempt++ {
		if attempt > 1 {
			timer := time.NewTimer(retryCfg.BaseDelay)
			select {
			case <-transferCtx.Done():
				timer.Stop()
				return finalizeTransferFailure(result, dir, contextCause(ctx, transferCtx, ErrTransferTimeout, "transfer timeout"), attempt-1, retryCfg.MaxAttempts, totalStart)
			case <-timer.C:
			}
		}
		if err := ctx.Err(); err != nil {
			return finalizeTransferFailure(result, dir, err, attempt-1, retryCfg.MaxAttempts, totalStart)
		}

		client, connectDiag, connectErr := ConnectWithDiagnostics(transferCtx, cfg, connectOpts)
		if connectDiag != nil {
			result.Diagnostics = connectDiag
		}
		if connectErr != nil {
			lastErr = connectErr
			if !IsRetryable(connectErr) || ctx.Err() != nil || transferCtx.Err() != nil || attempt >= retryCfg.MaxAttempts {
				return finalizeTransferFailure(result, dir, connectErr, attempt-1, retryCfg.MaxAttempts, totalStart)
			}
			continue
		}

		sftpClient, sftpErr := newSFTPClient(transferCtx, client, opts.SFTP)
		if sftpErr != nil {
			if cause := guardCause(ctx, transferCtx, ErrTransferTimeout, "transfer timeout", client); cause != nil {
				sftpErr = cause
			}
			_ = client.Close()
			lastErr = sftpErr
			if !IsRetryable(sftpErr) || ctx.Err() != nil || transferCtx.Err() != nil || attempt >= retryCfg.MaxAttempts {
				return finalizeTransferFailure(result, dir, sftpErr, attempt-1, retryCfg.MaxAttempts, totalStart)
			}
			continue
		}

		result.Diagnostics.Stage = "transfer"
		result.Diagnostics.ErrorKind = ""
		result.Diagnostics.ErrorMessage = ""

		sessionStart := time.Now()
		written, sessionErr := runTransferSession(transferCtx, ctx, client, sftpClient, opts.SFTP.StallTimeout, dir, localPath, remotePath, onProgress)
		result.Diagnostics.Timings.SessionMs = time.Since(sessionStart).Milliseconds()
		_ = sftpClient.Close()
		_ = client.Close()

		if sessionErr == nil {
			result.SizeBytes = written
			result.Diagnostics.Stage = "completed"
			result.Diagnostics.ErrorKind = ""
			result.Diagnostics.ErrorMessage = ""
			result.Diagnostics.RetryCount = attempt - 1
			result.Diagnostics.Timings.TotalMs = time.Since(totalStart).Milliseconds()
			result.DurationMs = result.Diagnostics.Timings.TotalMs
			return result, nil
		}

		lastErr = sessionErr
		if ctx.Err() != nil || transferCtx.Err() != nil || !IsRetryable(sessionErr) || attempt >= retryCfg.MaxAttempts {
			return finalizeTransferFailure(result, dir, sessionErr, attempt-1, retryCfg.MaxAttempts, totalStart)
		}
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("%w: no transfer attempt made", ErrConnectFailed)
	}
	return finalizeTransferFailure(result, dir, lastErr, retryCfg.MaxAttempts-1, retryCfg.MaxAttempts, totalStart)
}

// runTransferSession runs one whole-transfer attempt with a stall watchdog.
func runTransferSession(transferCtx, parentCtx context.Context, client *Client, sftpClient *sftp.Client, stallTimeout time.Duration, dir transferDirection, localPath, remotePath string, onProgress types.ProgressCallback) (int64, error) {
	progress := newTransferProgress()
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	var stalled int32

	go func() {
		defer close(watchDone)

		interval := stallTimeout / 4
		if interval < 10*time.Millisecond {
			interval = 10 * time.Millisecond
		}
		if interval > 250*time.Millisecond {
			interval = 250 * time.Millisecond
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-stopWatch:
				return
			case <-transferCtx.Done():
				_ = client.Close()
				_ = sftpClient.Close()
				return
			case <-client.Done():
				_ = client.Close()
				_ = sftpClient.Close()
				return
			case <-ticker.C:
				if progress.idle() >= stallTimeout {
					atomic.StoreInt32(&stalled, 1)
					_ = client.Close()
					_ = sftpClient.Close()
					return
				}
			}
		}
	}()

	var written int64
	var err error
	if dir == transferUpload {
		written, err = uploadFile(sftpClient, localPath, remotePath, onProgress, progress)
	} else {
		written, err = downloadFile(sftpClient, remotePath, localPath, onProgress, progress)
	}

	close(stopWatch)
	<-watchDone

	if err == nil {
		return written, nil
	}

	switch {
	case parentCtx.Err() != nil:
		err = parentCtx.Err()
	case atomic.LoadInt32(&stalled) == 1:
		err = wrapSentinel(ErrTransferStall, err, "transfer stalled")
	case client.Err() != nil:
		err = client.Err()
	case errors.Is(transferCtx.Err(), context.DeadlineExceeded):
		err = wrapSentinel(ErrTransferTimeout, transferCtx.Err(), "transfer timeout")
	case transferCtx.Err() != nil:
		err = transferCtx.Err()
	}
	return written, err
}

// failTransferBeforeStart records a permanent pre-flight error and returns it
// without opening a connection or consuming retry budget.
func failTransferBeforeStart(result *types.FileTransferResult, err error) (*types.FileTransferResult, error) {
	setDiagnosticError(result.Diagnostics, err)
	result.Diagnostics.Stage = "transfer"
	return result, err
}

// finalizeTransferFailure fills diagnostics and wraps the error with the real
// number of attempts made. retries is the count of retries already performed,
// so the final attempt number is retries+1.
func finalizeTransferFailure(result *types.FileTransferResult, dir transferDirection, err error, retries, maxAttempts int, start time.Time) (*types.FileTransferResult, error) {
	diag := result.Diagnostics
	if diag.Stage == "" || diag.Stage == "connected" {
		diag.Stage = "transfer"
	}
	setDiagnosticError(diag, err)
	diag.RetryCount = retries
	diag.Timings.TotalMs = time.Since(start).Milliseconds()
	result.DurationMs = diag.Timings.TotalMs

	verb := "upload"
	if dir == transferDownload {
		verb = "download"
	}
	return result, fmt.Errorf("%s attempt %d/%d: %w", verb, retries+1, maxAttempts, err)
}
