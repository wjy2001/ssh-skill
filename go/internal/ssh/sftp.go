package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/pkg/sftp"

	"ssh-skill/internal/types"
)

// Default SFTP reliability knobs. 32KB is the largest packet size every SFTP
// server is required to support; larger values are only used when explicitly
// configured.
const (
	DefaultSFTPPacketSize    = 32768
	DefaultSFTPMaxConcurrent = 16
	DefaultSFTPStallTimeout  = 30 * time.Second
)

// SFTPConfig configures SFTP transfer reliability. Zero values use defaults.
type SFTPConfig struct {
	PacketSize    int
	MaxConcurrent int
	StallTimeout  time.Duration
}

// remoteTempSuffix is the deterministic sibling path used while a remote file
// is being replaced. Each attempt rewrites the same temporary path, so a
// cleanup that could not run over a dead connection never accumulates orphans.
const remoteTempSuffix = ".ssh-skill-tmp"

func withSFTPDefaults(cfg SFTPConfig) SFTPConfig {
	if cfg.PacketSize <= 0 {
		cfg.PacketSize = DefaultSFTPPacketSize
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = DefaultSFTPMaxConcurrent
	}
	if cfg.StallTimeout <= 0 {
		cfg.StallTimeout = DefaultSFTPStallTimeout
	}
	return cfg
}

// newSFTPClient creates an SFTP client with concurrent reads/writes and the
// configured packet size and per-file concurrency. The subsystem handshake is
// bounded by ctx: the connection is closed when ctx expires or is torn down, so
// a blocked sftp.NewClient cannot outlive the transfer deadline.
func newSFTPClient(ctx context.Context, conn *Client, sftpCfg SFTPConfig) (*sftp.Client, error) {
	cfg := withSFTPDefaults(sftpCfg)

	opts := []sftp.ClientOption{
		sftp.UseConcurrentWrites(true),
		sftp.UseConcurrentReads(true),
		sftp.MaxConcurrentRequestsPerFile(cfg.MaxConcurrent),
	}
	if cfg.PacketSize <= DefaultSFTPPacketSize {
		opts = append(opts, sftp.MaxPacket(cfg.PacketSize))
	} else {
		opts = append(opts, sftp.MaxPacketUnchecked(cfg.PacketSize))
	}

	guard := newSessionGuard(ctx, conn)
	sftpClient, sftpErr := sftp.NewClient(conn.Client, opts...)
	guard.release()
	if sftpErr != nil {
		return nil, fmt.Errorf("start sftp: %w", sftpErr)
	}
	return sftpClient, nil
}

// isSFTPOpUnsupported reports whether the server rejected posix-rename@openssh.com.
func isSFTPOpUnsupported(err error) bool {
	var statusErr *sftp.StatusError
	if errors.As(err, &statusErr) {
		return statusErr.Code == uint32(sftp.ErrSSHFxOpUnsupported)
	}
	return errors.Is(err, sftp.ErrSSHFxOpUnsupported)
}

// uploadFile copies a local file to the remote server via SFTP and atomically
// replaces the destination. It never writes through the destination path: the
// data goes to a deterministic temporary sibling, which is size-verified and
// then renamed over the target. On any failure the temporary file is removed
// and the existing destination is left untouched.
func uploadFile(sftpClient *sftp.Client, localPath, remotePath string, onProgress types.ProgressCallback, progress *transferProgress) (int64, error) {
	start := time.Now()

	localFile, err := os.Open(localPath)
	if err != nil {
		return 0, fmt.Errorf("open local file %s: %w", localPath, err)
	}
	defer localFile.Close()

	localInfo, err := localFile.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat local file %s: %w", localPath, err)
	}
	if localInfo.IsDir() {
		return 0, fmt.Errorf("%w: local path %s is a directory", ErrConfigInvalid, localPath)
	}

	// Remote paths are POSIX paths, independent of the local OS separator.
	remoteDir := path.Dir(remotePath)
	if remoteDir != "." && remoteDir != "/" {
		if err := sftpClient.MkdirAll(remoteDir); err != nil {
			return 0, fmt.Errorf("create remote dir %s: %w", remoteDir, err)
		}
	}
	tmpRemotePath := remotePath + remoteTempSuffix

	landed := false
	defer func() {
		if !landed {
			// Best effort: a lost connection may make cleanup impossible, but
			// the target path is never touched by this cleanup.
			_ = sftpClient.Remove(tmpRemotePath)
		}
	}()

	remoteFile, err := sftpClient.Create(tmpRemotePath)
	if err != nil {
		return 0, fmt.Errorf("create remote temp file %s: %w", tmpRemotePath, err)
	}

	src := &progressReader{r: localFile, m: newProgressMeter(localInfo.Size(), onProgress, progress.mark)}
	buf := make([]byte, transferBufferSize)
	written, err := io.CopyBuffer(remoteFile, src, buf)
	if err != nil {
		_ = remoteFile.Close()
		return written, fmt.Errorf("transfer: %w", err)
	}

	// Concurrent writes may leave a trailing hole in the remote file.
	if err := remoteFile.Truncate(written); err != nil {
		_ = remoteFile.Close()
		return written, fmt.Errorf("truncate remote temp file %s: %w", tmpRemotePath, err)
	}
	if err := remoteFile.Close(); err != nil {
		return written, fmt.Errorf("close remote temp file %s: %w", tmpRemotePath, err)
	}

	remoteStat, err := sftpClient.Stat(tmpRemotePath)
	if err != nil {
		return written, fmt.Errorf("stat remote temp file %s: %w", tmpRemotePath, err)
	}
	if remoteStat.Size() != localInfo.Size() {
		return written, fmt.Errorf("remote size %d does not match local size %d for %s", remoteStat.Size(), localInfo.Size(), remotePath)
	}

	// Prefer the POSIX rename extension (atomic replace); fall back to the
	// standard rename on servers that reject it.
	if err := sftpClient.PosixRename(tmpRemotePath, remotePath); err != nil {
		if !isSFTPOpUnsupported(err) {
			return written, fmt.Errorf("rename %s to %s: %w", tmpRemotePath, remotePath, err)
		}
		if renameErr := sftpClient.Rename(tmpRemotePath, remotePath); renameErr != nil {
			return written, fmt.Errorf("rename %s to %s: %w", tmpRemotePath, remotePath, renameErr)
		}
	}
	landed = true

	// Exactly one 100% tick, after the destination has been replaced.
	if onProgress != nil {
		onProgress(written, localInfo.Size(), time.Since(start))
	}
	return written, nil
}

// downloadFile copies a remote file to the local machine via SFTP. Data is
// written to a temporary file in the destination directory, size-verified,
// synced, and then renamed over the target, so a failed transfer never leaves
// a partial destination behind.
func downloadFile(sftpClient *sftp.Client, remotePath, localPath string, onProgress types.ProgressCallback, progress *transferProgress) (int64, error) {
	start := time.Now()

	remoteFile, err := sftpClient.Open(remotePath)
	if err != nil {
		// ClassifyError understands *os.PathError even when pkg/sftp returns a
		// bare os.ErrNotExist/os.ErrPermission.
		return 0, &os.PathError{Op: "open", Path: remotePath, Err: err}
	}
	defer remoteFile.Close()

	remoteInfo, err := remoteFile.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat remote file %s: %w", remotePath, err)
	}
	if remoteInfo.IsDir() {
		return 0, fmt.Errorf("%w: remote path %s is a directory", ErrConfigInvalid, remotePath)
	}

	localDir := filepath.Dir(localPath)
	if localDir != "." {
		if err := os.MkdirAll(localDir, 0o755); err != nil {
			return 0, fmt.Errorf("create local dir %s: %w", localDir, err)
		}
	}

	tmpFile, err := os.CreateTemp(localDir, ".ssh-skill-tmp-*")
	if err != nil {
		return 0, fmt.Errorf("create local temp file: %w", err)
	}
	tmpPath := tmpFile.Name()

	landed := false
	defer func() {
		if !landed {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	dst := &progressWriter{w: tmpFile, m: newProgressMeter(remoteInfo.Size(), onProgress, progress.mark)}
	written, err := remoteFile.WriteTo(dst)
	if err != nil {
		return written, fmt.Errorf("transfer: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		return written, fmt.Errorf("sync local temp file: %w", err)
	}
	tmpInfo, err := tmpFile.Stat()
	if err != nil {
		return written, fmt.Errorf("stat local temp file: %w", err)
	}
	if tmpInfo.Size() != remoteInfo.Size() {
		return written, fmt.Errorf("local temp size %d does not match remote size %d for %s", tmpInfo.Size(), remoteInfo.Size(), remotePath)
	}
	if err := tmpFile.Close(); err != nil {
		return written, fmt.Errorf("close local temp file: %w", err)
	}
	if err := os.Rename(tmpPath, localPath); err != nil {
		return written, fmt.Errorf("rename local temp file to %s: %w", localPath, err)
	}
	landed = true

	// Exactly one 100% tick, after the destination has been replaced.
	if onProgress != nil {
		onProgress(written, remoteInfo.Size(), time.Since(start))
	}
	return written, nil
}
