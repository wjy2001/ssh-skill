// Package types defines the shared data structures used across all internal packages.
// It is the bottom layer of the architecture (Types → Config → Repo → Service → Runtime → UI).
package types

import "time"

// AuthMethod represents the SSH authentication method.
type AuthMethod string

const (
	AuthPassword AuthMethod = "password"
	AuthKey      AuthMethod = "key"
	AuthAgent    AuthMethod = "agent"
)

// AuthConfig holds the authentication configuration for a server.
// Only one method is active at a time, determined by the Method field.
type AuthConfig struct {
	Method              AuthMethod `json:"method"`
	EncryptedPassword   string     `json:"encrypted_password,omitempty"`
	PrivateKeyPath      string     `json:"private_key_path,omitempty"`
	EncryptedPassphrase string     `json:"encrypted_passphrase,omitempty"`
}

// BastionConfig holds the jump host (bastion) configuration.
type BastionConfig struct {
	Host string     `json:"host"`
	Port int        `json:"port"`
	User string     `json:"user"`
	Auth AuthConfig `json:"auth"`
}

// JumpServerConfig describes a JumpServer SSH gateway (KoKo) direct-login target.
type JumpServerConfig struct {
	Asset      string `json:"asset"`
	SystemUser string `json:"system_user"`
}

// JumpServerEntry stores a gateway login without binding it to an asset.
type JumpServerEntry struct {
	APIURL string     `json:"api_url,omitempty"`
	ID     string     `json:"id"`
	Name   string     `json:"name"`
	Host   string     `json:"host"`
	Port   int        `json:"port"`
	User   string     `json:"user"`
	Auth   AuthConfig `json:"auth"`
}

// ServerConfig represents a configured remote server.
// This is the persistent entity stored in the encrypted vault.
type ServerConfig struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Host       string            `json:"host"`
	Port       int               `json:"port"`
	User       string            `json:"user"`
	Auth       AuthConfig        `json:"auth"`
	Bastion    *BastionConfig    `json:"bastion,omitempty"`
	JumpServer *JumpServerConfig `json:"jumpserver,omitempty"`
	Tags       []string          `json:"tags,omitempty"`

	// KnownHostsPath, when set, pins this server's host key to the given
	// known_hosts file (auto-trust on first connect, reject changes after).
	// Empty means "accept any host key" (legacy behaviour). It is never
	// serialized into the vault.
	KnownHostsPath string `json:"-"`
}

// ErrorKind classifies an SSH-related failure for diagnostics and retry policy.
type ErrorKind string

const (
	ErrKindNetworkTimeout      ErrorKind = "network_timeout"
	ErrKindNetworkDisconnected ErrorKind = "network_disconnected"
	ErrKindAuthFailed          ErrorKind = "auth_failed"
	ErrKindHostKeyMismatch     ErrorKind = "host_key_mismatch"
	ErrKindConfigInvalid       ErrorKind = "config_invalid"
	ErrKindProtocol            ErrorKind = "protocol_error"
	ErrKindCanceled            ErrorKind = "canceled"
	ErrKindUnknown             ErrorKind = "unknown"
)

// StageTimings records per-stage latency (milliseconds) for a connection or
// operation, used by --verbose/--json diagnostics and audit records.
type StageTimings struct {
	DialMs    int64 `json:"dial_ms,omitempty"`
	KexMs     int64 `json:"kex_ms,omitempty"`
	AuthMs    int64 `json:"auth_ms,omitempty"`
	SessionMs int64 `json:"session_ms,omitempty"`
	TotalMs   int64 `json:"total_ms,omitempty"`
}

// DiagnosticInfo is the structured failure/success diagnostic attached to
// results and returned alongside connection attempts.
type DiagnosticInfo struct {
	Stage        string       `json:"stage,omitempty"`
	ErrorKind    ErrorKind    `json:"error_kind,omitempty"`
	ErrorMessage string       `json:"error_message,omitempty"`
	RetryCount   int          `json:"retry_count,omitempty"`
	Timings      StageTimings `json:"timings"`
}

// ModeJumpServer is the TestResult.Mode value for JumpServer gateway entries.
const ModeJumpServer = "jumpserver"

// TestResult is the structured result of a connection test. Mode,
// TargetAsset and TargetSystemUser are only set for JumpServer entries.
type TestResult struct {
	ServerID         string          `json:"server_id"`
	Host             string          `json:"host"`
	Port             int             `json:"port"`
	User             string          `json:"user"`
	OK               bool            `json:"ok"`
	DurationMs       int64           `json:"duration_ms"`
	Mode             string          `json:"mode,omitempty"`
	TargetAsset      string          `json:"target_asset,omitempty"`
	TargetSystemUser string          `json:"target_system_user,omitempty"`
	Diagnostics      *DiagnosticInfo `json:"diagnostics,omitempty"`
}

// Vault is the encrypted storage container holding all server configurations.
type Vault struct {
	Version     int               `json:"version"`
	Servers     []ServerConfig    `json:"servers"`
	JumpServers []JumpServerEntry `json:"jumpservers,omitempty"`
}

// ExecResult is the result of executing a command on a remote server.
type ExecResult struct {
	ServerID    string          `json:"server_id"`
	Command     string          `json:"command"`
	Stdout      string          `json:"stdout"`
	Stderr      string          `json:"stderr"`
	ExitCode    int             `json:"exit_code"`
	DurationMs  int64           `json:"duration_ms"`
	Diagnostics *DiagnosticInfo `json:"diagnostics,omitempty"`
}

// FileTransferResult is the result of uploading or downloading a file.
type FileTransferResult struct {
	ServerID    string          `json:"server_id"`
	Path        string          `json:"path"`
	SizeBytes   int64           `json:"size_bytes"`
	DurationMs  int64           `json:"duration_ms"`
	Diagnostics *DiagnosticInfo `json:"diagnostics,omitempty"`
}

// ProgressCallback is called during file transfers to report progress.
// bytesTransferred: bytes copied so far
// totalBytes: total file size (may be 0 if unknown)
// elapsed: time since transfer started
type ProgressCallback func(bytesTransferred, totalBytes int64, elapsed time.Duration)

// AuditEntry represents a single command execution audit record.
// Stored as JSONL in ~/.ssh-skill/audit.log.
type AuditEntry struct {
	Timestamp    string    `json:"timestamp"`
	ServerID     string    `json:"server_id"`
	ServerHost   string    `json:"server_host"`
	Command      string    `json:"command"`
	Path         string    `json:"path,omitempty"`
	ExitCode     int       `json:"exit_code"`
	StdoutLen    int       `json:"stdout_len"`
	StderrLen    int       `json:"stderr_len"`
	DurationMs   int64     `json:"duration_ms"`
	Action       string    `json:"action,omitempty"`
	ErrorKind    ErrorKind `json:"error_kind,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
	RetryCount   int       `json:"retry_count,omitempty"`
}
