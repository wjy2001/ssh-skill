package ssh

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"

	"ssh-skill/internal/types"
)

const (
	// DefaultTimeout is the default timeout for SSH connections and commands.
	DefaultTimeout = 30 * time.Second

	defaultMaxAttempts = 3
	defaultBaseDelay   = 500 * time.Millisecond
	defaultMaxDelay    = 10 * time.Second
)

// RetryConfig configures exponential-backoff connection retries.
// MaxAttempts counts the initial attempt plus retries.
type RetryConfig struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
}

// ConnectOptions customizes a connection attempt.
type ConnectOptions struct {
	// ConnectTimeout bounds dial + handshake (per attempt). Defaults to 30s.
	ConnectTimeout time.Duration
	// KeepAlive configures the keepalive watchdog. Zero values use defaults.
	KeepAlive KeepAliveConfig
	// Retry configures exponential-backoff retries. Zero values use defaults.
	Retry RetryConfig
}

// Client wraps an ssh.Client and owns the lifecycle of any bastion (jump host)
// connection underneath. Callers MUST call Close() when done so that both the
// terminal SSH client and — when present — the bastion client are released.
type Client struct {
	*ssh.Client
	bastion       *ssh.Client // nil for direct connections
	stopKeepAlive func()      // stops the keepalive watchdog; nil when not started

	done     chan struct{}
	doneOnce sync.Once

	errMu sync.Mutex
	err   error
}

// Done is closed once the client is closed or the keepalive watchdog has torn
// the connection down.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err reports the error that killed the connection, if any. A user-initiated
// Close leaves it nil.
func (c *Client) Err() error {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	return c.err
}

// Close closes the underlying ssh.Client and, if present, the bastion client.
// It stops the keepalive watchdog first so a normal close never surfaces as a
// keepalive failure.
func (c *Client) Close() error {
	if c.stopKeepAlive != nil {
		c.stopKeepAlive()
	}
	err := c.closeUnderlying()
	c.doneOnce.Do(func() { close(c.done) })
	return err
}

func (c *Client) closeUnderlying() error {
	var primaryErr error
	if c.Client != nil {
		primaryErr = c.Client.Close()
	}
	if c.bastion != nil {
		_ = c.bastion.Close()
	}
	return primaryErr
}

// fail records err, marks the client done and closes both links. Used by the
// keepalive watchdog.
func (c *Client) fail(err error) {
	c.errMu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.errMu.Unlock()
	c.doneOnce.Do(func() { close(c.done) })
	if c.stopKeepAlive != nil {
		c.stopKeepAlive()
	}
	_ = c.closeUnderlying()
}

func newClient(primary, bastion *ssh.Client, keepAlive KeepAliveConfig) *Client {
	c := &Client{
		Client:  primary,
		bastion: bastion,
		done:    make(chan struct{}),
	}
	// The outermost connection is the one NAT/firewalls watch for idle expiry:
	// probe the bastion when present, otherwise the direct connection.
	watchTarget := primary
	if bastion != nil {
		watchTarget = bastion
	}
	c.stopKeepAlive = StartKeepAliveWatchdog(watchTarget, keepAlive, c.fail)
	return c
}

// defaultHostKeyCallback returns a callback that accepts any host key the
// first time a host is seen, then rejects key changes on subsequent connects.
// New hosts are auto-trusted (no interactive prompt blocks automation) while a
// changed key is a MITM signal and is rejected with ErrHostKeyMismatch.
func defaultHostKeyCallback(khPath string) (ssh.HostKeyCallback, error) {
	if err := ensureKnownHostsFile(khPath); err != nil {
		return nil, err
	}
	// Re-read per handshake so a key appended by an earlier connection is
	// validated instead of being trusted twice.
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		kh, err := knownhosts.New(khPath)
		if err != nil {
			return fmt.Errorf("read known_hosts: %w", err)
		}
		return trustHostKey(khPath, kh, hostname, remote, key)
	}, nil
}

// ensureKnownHostsFile creates the known_hosts file (and its parent directory)
// on first use.
func ensureKnownHostsFile(khPath string) error {
	if _, err := os.Stat(khPath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat known_hosts: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(khPath), 0o700); err != nil {
		return fmt.Errorf("trust host key dir: %w", err)
	}
	if err := os.WriteFile(khPath, nil, 0o600); err != nil {
		return fmt.Errorf("create known_hosts: %w", err)
	}
	return nil
}

// trustHostKey enforces TOFU: accept and pin an unknown key; reject a changed
// or revoked key.
func trustHostKey(khPath string, kh ssh.HostKeyCallback, hostname string, remote net.Addr, key ssh.PublicKey) error {
	err := kh(hostname, remote, key)
	if err == nil {
		return nil
	}

	var revoked *knownhosts.RevokedError
	if errors.As(err, &revoked) {
		return fmt.Errorf("%w: host key for %s is revoked", ErrHostKeyMismatch, hostname)
	}

	var keyErr *knownhosts.KeyError
	if !errors.As(err, &keyErr) {
		// Not a host-key policy error (bad file, IO): surface it unchanged.
		return err
	}
	if len(keyErr.Want) > 0 {
		return fmt.Errorf("%w: host key for %s changed", ErrHostKeyMismatch, hostname)
	}

	line := knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key)
	if appendErr := appendLine(khPath, line); appendErr != nil {
		return fmt.Errorf("trust host key: %w", appendErr)
	}
	return nil
}

// appendLine appends a line to the known_hosts file and flushes it to disk.
func appendLine(path, line string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(line + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// ComputeKnownHostsPath returns the known_hosts path scoped to a vault file.
func ComputeKnownHostsPath(vaultFilePath string) string {
	if vaultFilePath == "" {
		return ""
	}
	return vaultFilePath + ".known_hosts"
}

// ConnectWithDiagnostics connects and always returns a non-nil diagnostic,
// including on failure, so callers can report the failing stage, error kind,
// retry count and timings. This is the single connect entry point.
func ConnectWithDiagnostics(ctx context.Context, cfg *types.ServerConfig, opts ConnectOptions) (client *Client, diag *types.DiagnosticInfo, err error) {
	diag = &types.DiagnosticInfo{Stage: "connect", ErrorKind: types.ErrKindUnknown}
	totalStart := time.Now()
	// One exit fills the failure diagnostic, so every error path reports the
	// same fields (stage, kind, message, total duration).
	defer func() {
		if err == nil {
			return
		}
		kind, _ := ClassifyError(err)
		diag.ErrorKind = kind
		diag.ErrorMessage = err.Error()
		diag.Timings.TotalMs = time.Since(totalStart).Milliseconds()
		client = nil
	}()

	if cfg == nil {
		return nil, diag, fmt.Errorf("%w: nil server config", ErrConfigInvalid)
	}
	if cfg.Bastion != nil && cfg.JumpServer != nil {
		return nil, diag, fmt.Errorf("%w: bastion and jumpserver are mutually exclusive", ErrConfigInvalid)
	}

	sshUser := cfg.User
	if cfg.JumpServer != nil {
		formatted, formatErr := FormatJumpServerUsername(cfg.User, cfg.JumpServer.SystemUser, cfg.JumpServer.Asset)
		if formatErr != nil {
			return nil, diag, formatErr
		}
		sshUser = formatted
	}
	targetAddr, err := buildAddress(cfg.Host, EffectivePort(cfg))
	if err != nil {
		return nil, diag, err
	}
	authMethods, err := buildAuthMethods(&cfg.Auth, "server")
	if err != nil {
		return nil, diag, err
	}
	hostKey, err := resolveHostKeyCallback(cfg)
	if err != nil {
		return nil, diag, err
	}

	connectTimeout := opts.connectTimeout()
	retryCfg := opts.retryConfig()
	targetCfg := &ssh.ClientConfig{
		User:            sshUser,
		Auth:            authMethods,
		HostKeyCallback: hostKey,
		Timeout:         connectTimeout,
	}

	var lastErr error
	for attempt := 1; attempt <= retryCfg.MaxAttempts; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			lastErr = ctxErr
			diag.RetryCount = attempt - 1
			break
		}

		attemptCtx, cancel := context.WithTimeout(ctx, connectTimeout)
		deadline, _ := attemptCtx.Deadline()
		var timings types.StageTimings
		var conn *Client
		if cfg.Bastion != nil {
			conn, lastErr = dialViaBastion(attemptCtx, targetAddr, targetCfg, cfg.Bastion, hostKey, connectTimeout, opts.KeepAlive, deadline, &timings)
		} else {
			var sshClient *ssh.Client
			sshClient, lastErr = dialAndHandshake(attemptCtx, targetAddr, targetCfg, deadline, &timings)
			if lastErr == nil {
				conn = newClient(sshClient, nil, opts.KeepAlive)
			}
		}
		cancel()

		diag.Timings.DialMs, diag.Timings.KexMs, diag.Timings.AuthMs = timings.DialMs, timings.KexMs, timings.AuthMs
		diag.RetryCount = attempt - 1
		if lastErr == nil {
			diag.Stage = "connected"
			diag.ErrorKind = ""
			diag.ErrorMessage = ""
			diag.Timings.TotalMs = time.Since(totalStart).Milliseconds()
			return conn, diag, nil
		}
		if !IsRetryable(lastErr) || ctx.Err() != nil || attempt >= retryCfg.MaxAttempts {
			break
		}

		timer := time.NewTimer(backoffDelay(retryCfg, attempt))
		select {
		case <-ctx.Done():
			timer.Stop()
			lastErr = ctx.Err()
		case <-timer.C:
		}
		if ctx.Err() != nil {
			lastErr = ctx.Err()
			break
		}
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("%w: no connection attempt made", ErrConnectFailed)
	}
	return nil, diag, lastErr
}

func (o ConnectOptions) connectTimeout() time.Duration {
	if o.ConnectTimeout > 0 {
		return o.ConnectTimeout
	}
	return DefaultTimeout
}

func (o ConnectOptions) retryConfig() RetryConfig {
	r := o.Retry
	if r.MaxAttempts <= 0 {
		r.MaxAttempts = defaultMaxAttempts
	}
	if r.BaseDelay <= 0 {
		r.BaseDelay = defaultBaseDelay
	}
	if r.MaxDelay <= 0 {
		r.MaxDelay = defaultMaxDelay
	}
	if r.MaxDelay < r.BaseDelay {
		r.MaxDelay = r.BaseDelay
	}
	return r
}

// backoffDelay returns BaseDelay * 2^(retryIndex-1), capped at MaxDelay, with
// ±25% jitter.
func backoffDelay(cfg RetryConfig, retryIndex int) time.Duration {
	delay := cfg.BaseDelay
	for i := 1; i < retryIndex && delay < cfg.MaxDelay; i++ {
		delay *= 2
	}
	if delay > cfg.MaxDelay {
		delay = cfg.MaxDelay
	}
	jitter := 1.0 + (rand.Float64()*0.5 - 0.25) // [0.75, 1.25)
	return time.Duration(float64(delay) * jitter)
}

// buildAddress validates the host/port pair and joins it safely. Port 0 means
// the default SSH port 22.
func buildAddress(host string, port int) (string, error) {
	host = strings.TrimSpace(host)
	if len(host) >= 2 && strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if host == "" {
		return "", fmt.Errorf("%w: host is empty", ErrConfigInvalid)
	}
	if port < 0 || port > 65535 {
		return "", fmt.Errorf("%w: port %d out of range", ErrConfigInvalid, port)
	}
	if port == 0 {
		port = 22
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

func resolveHostKeyCallback(cfg *types.ServerConfig) (ssh.HostKeyCallback, error) {
	if cfg.KnownHostsPath != "" {
		return defaultHostKeyCallback(cfg.KnownHostsPath)
	}
	return ssh.InsecureIgnoreHostKey(), nil
}

func dialAndHandshake(ctx context.Context, addr string, cfg *ssh.ClientConfig, deadline time.Time, timings *types.StageTimings) (*ssh.Client, error) {
	dialStart := time.Now()
	dialer := &net.Dialer{Deadline: deadline}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		if isTimeoutLike(err) || (ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
			return nil, wrapSentinel(ErrConnectTimeout, err, fmt.Sprintf("dial %s", addr))
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, wrapSentinel(ErrConnectFailed, err, fmt.Sprintf("dial %s", addr))
	}
	timings.DialMs = time.Since(dialStart).Milliseconds()

	return handshakeConn(ctx, conn, addr, cfg, deadline, timings)
}

// handshakeConn runs the SSH handshake on an established conn, splitting
// Kex/Auth timings at the HostKeyCallback boundary. A handshake that fails for
// a non-network reason after the host key was accepted is reported as
// ErrAuthFailed.
func handshakeConn(ctx context.Context, conn net.Conn, addr string, cfg *ssh.ClientConfig, deadline time.Time, timings *types.StageTimings) (*ssh.Client, error) {
	// Best effort: ssh.tcpChan (bastion tunnels) does not support deadlines.
	_ = conn.SetDeadline(deadline)

	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopWatch:
		}
	}()
	defer close(stopWatch)

	kexStart := time.Now()
	var kexAt time.Time

	cfgCopy := *cfg
	innerHostKey := cfg.HostKeyCallback
	cfgCopy.HostKeyCallback = func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		if kexAt.IsZero() {
			kexAt = time.Now()
			timings.KexMs = kexAt.Sub(kexStart).Milliseconds()
		}
		return innerHostKey(hostname, remote, key)
	}

	sshConn, chans, reqs, err := ssh.NewClientConn(conn, addr, &cfgCopy)
	if err != nil {
		_ = conn.Close()
		// Record the phase reached so failure diagnostics are not zeroed.
		if kexAt.IsZero() {
			timings.KexMs = time.Since(kexStart).Milliseconds()
		} else {
			timings.AuthMs = time.Since(kexAt).Milliseconds()
		}
		if isTimeoutLike(err) || (ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
			return nil, wrapSentinel(ErrHandshakeTimeout, err, fmt.Sprintf("handshake %s", addr))
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Past the host key, an otherwise unclassified failure is an auth
		// rejection. Typed failures (host key, network, ctx) keep their kind.
		if !kexAt.IsZero() {
			if kind, _ := ClassifyError(err); kind == types.ErrKindUnknown {
				return nil, wrapSentinel(ErrAuthFailed, err, fmt.Sprintf("handshake %s", addr))
			}
		}
		return nil, wrapSentinel(ErrConnectFailed, err, fmt.Sprintf("handshake %s", addr))
	}

	if kexAt.IsZero() {
		timings.AuthMs = time.Since(kexStart).Milliseconds()
	} else {
		timings.AuthMs = time.Since(kexAt).Milliseconds()
	}
	_ = conn.SetDeadline(time.Time{})

	return ssh.NewClient(sshConn, chans, reqs), nil
}

func dialViaBastion(ctx context.Context, targetAddr string, targetCfg *ssh.ClientConfig, bastion *types.BastionConfig, hostKey ssh.HostKeyCallback, connectTimeout time.Duration, keepAlive KeepAliveConfig, deadline time.Time, timings *types.StageTimings) (*Client, error) {
	bastionAuth, err := buildAuthMethods(&bastion.Auth, "bastion")
	if err != nil {
		return nil, fmt.Errorf("bastion auth: %w", err)
	}
	bastionAddr, err := buildAddress(bastion.Host, bastion.Port)
	if err != nil {
		return nil, fmt.Errorf("bastion: %w", err)
	}

	bastionCfg := &ssh.ClientConfig{
		User:            bastion.User,
		Auth:            bastionAuth,
		HostKeyCallback: hostKey,
		Timeout:         connectTimeout,
	}
	var bastionTimings types.StageTimings
	bastionClient, err := dialAndHandshake(ctx, bastionAddr, bastionCfg, deadline, &bastionTimings)
	if err != nil {
		timings.DialMs = bastionTimings.DialMs
		timings.KexMs = bastionTimings.KexMs
		timings.AuthMs = bastionTimings.AuthMs
		return nil, fmt.Errorf("bastion: %w", err)
	}
	timings.DialMs = bastionTimings.DialMs

	type dialResult struct {
		conn net.Conn
		err  error
	}
	tunnelStart := time.Now()
	resultCh := make(chan dialResult, 1)
	go func() {
		conn, dialErr := bastionClient.Dial("tcp", targetAddr)
		resultCh <- dialResult{conn: conn, err: dialErr}
	}()

	var tunnel net.Conn
	select {
	case <-ctx.Done():
		timings.DialMs += time.Since(tunnelStart).Milliseconds()
		_ = bastionClient.Close()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, wrapSentinel(ErrConnectTimeout, ctx.Err(), fmt.Sprintf("dial via bastion %s", targetAddr))
		}
		return nil, ctx.Err()
	case result := <-resultCh:
		timings.DialMs += time.Since(tunnelStart).Milliseconds()
		if result.err != nil {
			_ = bastionClient.Close()
			return nil, wrapSentinel(ErrConnectFailed, result.err, fmt.Sprintf("dial via bastion %s", targetAddr))
		}
		tunnel = result.conn
	}

	primary, err := handshakeConn(ctx, tunnel, targetAddr, targetCfg, deadline, timings)
	if err != nil {
		_ = bastionClient.Close()
		return nil, fmt.Errorf("via bastion: %w", err)
	}

	return newClient(primary, bastionClient, keepAlive), nil
}

func isTimeoutLike(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// buildAuthMethods constructs the SSH authentication method list from auth.
// auth.EncryptedPassword MUST already hold the decrypted plaintext password —
// decryption is the caller's responsibility (cli layer).
func buildAuthMethods(auth *types.AuthConfig, label string) ([]ssh.AuthMethod, error) {
	switch auth.Method {
	case types.AuthPassword:
		if auth.EncryptedPassword == "" {
			return nil, fmt.Errorf("%w: %s password is empty", ErrAuthNotConfigured, label)
		}
		return []ssh.AuthMethod{ssh.Password(auth.EncryptedPassword)}, nil
	case types.AuthKey:
		if auth.PrivateKeyPath == "" {
			return nil, fmt.Errorf("%w: %s private key path is empty", ErrAuthNotConfigured, label)
		}
		return buildKeyAuth(auth.PrivateKeyPath, auth.EncryptedPassphrase)
	case types.AuthAgent:
		return buildAgentAuth()
	default:
		return nil, fmt.Errorf("%w: unknown %s auth method %s", ErrAuthNotConfigured, label, auth.Method)
	}
}

func buildKeyAuth(keyPath, encryptedPassphrase string) ([]ssh.AuthMethod, error) {
	expandedPath := os.ExpandEnv(keyPath)
	if expandedPath == "" {
		return nil, fmt.Errorf("%w: private key path is empty after expansion", ErrAuthNotConfigured)
	}
	// Expand ~/ and ~\ prefixes to the user's home directory.
	if strings.HasPrefix(expandedPath, "~/") || strings.HasPrefix(expandedPath, "~\\") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve home dir: %w", err)
		}
		expandedPath = home + expandedPath[1:]
	}

	keyBytes, err := os.ReadFile(expandedPath)
	if err != nil {
		return nil, fmt.Errorf("read key file %s: %w", expandedPath, err)
	}

	var signer ssh.Signer
	if encryptedPassphrase != "" {
		signer, err = ssh.ParsePrivateKeyWithPassphrase(keyBytes, []byte(encryptedPassphrase))
	} else {
		signer, err = ssh.ParsePrivateKey(keyBytes)
	}
	if err != nil {
		return nil, wrapSentinel(ErrConfigInvalid, err, fmt.Sprintf("parse key %s", expandedPath))
	}

	return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
}

func buildAgentAuth() ([]ssh.AuthMethod, error) {
	socket := os.Getenv("SSH_AUTH_SOCK")
	if socket == "" {
		return nil, fmt.Errorf("%w: SSH_AUTH_SOCK not set", ErrAuthNotConfigured)
	}

	conn, err := net.Dial("unix", socket)
	if err != nil {
		return nil, fmt.Errorf("connect to ssh-agent %s: %w", socket, err)
	}

	agentClient := agent.NewClient(conn)
	return []ssh.AuthMethod{ssh.PublicKeysCallback(agentClient.Signers)}, nil
}
