package ssh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"ssh-skill/internal/types"
)

func TestFindServer(t *testing.T) {
	vault := &types.Vault{
		Servers: []types.ServerConfig{
			{ID: "prod", Name: "Production", Host: "10.0.0.1"},
			{ID: "staging", Name: "Staging", Host: "10.0.0.2"},
		},
	}

	// Found.
	srv, err := FindServer(vault, "prod")
	if err != nil {
		t.Fatalf("FindServer prod: %v", err)
	}
	if srv.Name != "Production" {
		t.Fatalf("expected Production, got %s", srv.Name)
	}

	// Not found.
	_, err = FindServer(vault, "nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent server")
	}
}

func TestFindServerEmptyVault(t *testing.T) {
	vault := &types.Vault{Servers: []types.ServerConfig{}}
	_, err := FindServer(vault, "any")
	if err == nil {
		t.Fatal("expected error for empty vault")
	}
}

func TestBuildAuthMethodsPassword(t *testing.T) {
	cfg := &types.ServerConfig{
		User: "root",
		Auth: types.AuthConfig{
			Method:            types.AuthPassword,
			EncryptedPassword: "test-password",
		},
	}
	methods, err := buildAuthMethods(&cfg.Auth, "server")
	if err != nil {
		t.Fatalf("buildAuthMethods password: %v", err)
	}
	if len(methods) != 1 {
		t.Fatalf("expected 1 auth method, got %d", len(methods))
	}
}

func TestBuildAuthMethodsPasswordEmpty(t *testing.T) {
	cfg := &types.ServerConfig{
		User: "root",
		Auth: types.AuthConfig{
			Method:            types.AuthPassword,
			EncryptedPassword: "",
		},
	}
	_, err := buildAuthMethods(&cfg.Auth, "server")
	if err == nil {
		t.Fatal("expected error for empty password")
	}
}

func TestBuildAuthMethodsKeyMissingPath(t *testing.T) {
	cfg := &types.ServerConfig{
		User: "root",
		Auth: types.AuthConfig{
			Method:         types.AuthKey,
			PrivateKeyPath: "",
		},
	}
	_, err := buildAuthMethods(&cfg.Auth, "server")
	if err == nil {
		t.Fatal("expected error for empty key path")
	}
}

func TestBuildAuthMethodsUnknownMethod(t *testing.T) {
	cfg := &types.ServerConfig{
		User: "root",
		Auth: types.AuthConfig{
			Method: "unknown",
		},
	}
	_, err := buildAuthMethods(&cfg.Auth, "server")
	if err == nil {
		t.Fatal("expected error for unknown auth method")
	}
}

func TestBuildAuthMethodsAgentNoSocket(t *testing.T) {
	// Ensure SSH_AUTH_SOCK is not set in test environment.
	t.Setenv("SSH_AUTH_SOCK", "")

	cfg := &types.ServerConfig{
		User: "root",
		Auth: types.AuthConfig{
			Method: types.AuthAgent,
		},
	}
	_, err := buildAuthMethods(&cfg.Auth, "server")
	if err == nil {
		t.Fatal("expected error when SSH_AUTH_SOCK not set")
	}
}

func genTestKey(t *testing.T) ssh.Signer {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("wrap ed25519 signer: %v", err)
	}
	// Sanity: the generated public key must match what the signer exposes.
	kp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("wrap public key: %v", err)
	}
	if string(signer.PublicKey().Marshal()) != string(kp.Marshal()) {
		t.Fatal("public key mismatch")
	}
	return signer
}

func TestComputeKnownHostsPath(t *testing.T) {
	if got := ComputeKnownHostsPath(""); got != "" {
		t.Fatalf("empty vault path should return empty, got %q", got)
	}
	got := ComputeKnownHostsPath(`C:\Users\me\.ssh-skill\servers.json`)
	if !strings.Contains(got, "servers.json.known_hosts") {
		t.Fatalf("expected known_hosts path ending with .known_hosts, got %q", got)
	}
}

func TestDefaultHostKeyCallbackAutoTrust(t *testing.T) {
	dir := t.TempDir()
	// knownhosts.New needs an existing file for a path — pass a path that does
	// NOT exist yet, which is the common first-connect case, and ensure the
	// callback creates it lazily.
	khPath := filepath.Join(dir, "kh")
	cb, err := defaultHostKeyCallback(khPath)
	if err != nil {
		t.Fatalf("defaultHostKeyCallback with missing file should lazily create it: %v", err)
	}
	if cb == nil {
		t.Fatal("expected a non-nil callback")
	}

	addr := &net.TCPAddr{IP: net.ParseIP("203.0.113.9"), Port: 22}

	// A real ed25519 key should succeed the first time and be pinned.
	k := genTestKey(t)
	if err := cb("newhost:22", addr, k.PublicKey()); err != nil {
		t.Fatalf("auto-trust should accept new host key, got %v", err)
	}
	data, _ := os.ReadFile(khPath)
	if !strings.Contains(string(data), "newhost") {
		t.Fatalf("expected newhost pinned in known_hosts, got: %s", data)
	}
}

// ===========================================================================
// U1 TDD tests (B1 / B3 / B4 / B5).
//
// These tests are written before the production implementation. They reference
// the agreed surface (ConnectOptions/ConnectWithDiagnostics, Client.Done/Err,
// ClassifyError and structured sentinel errors) so a first run fails (RED)
// until the implementation exists.
// ===========================================================================

// --- B1: types layer must stay protocol-free ------------------------------

// TestTypesNoCryptoImport enforces the layering rule that the shared types
// package depends only on the standard library. SSH protocol types belong to
// internal/ssh, otherwise vault/audit/CLI would transitively depend on
// golang.org/x/crypto/ssh.
func TestTypesNoCryptoImport(t *testing.T) {
	dir := filepath.Join("..", "types")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read types dir %s: %v", dir, err)
	}

	checked := 0
	fset := token.NewFileSet()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		checked++
		for _, imp := range file.Imports {
			importPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			if strings.HasPrefix(importPath, "golang.org/x/crypto/") {
				t.Errorf("%s imports %q; the types layer must depend only on the standard library", path, importPath)
			}
		}
	}
	if checked == 0 {
		t.Fatalf("no .go files found in %s; layering check did not run", dir)
	}
}

// --- B1: TOFU + strict key-change rejection -------------------------------

func TestHostKeyMismatchRejected(t *testing.T) {
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	cb, err := defaultHostKeyCallback(khPath)
	if err != nil {
		t.Fatalf("defaultHostKeyCallback: %v", err)
	}

	const host = "mismatch.example:22"
	addr := &net.TCPAddr{IP: net.ParseIP("203.0.113.10"), Port: 22}
	key1 := genTestKey(t)
	key2 := genTestKey(t)

	// First contact: unknown host must be auto-trusted and pinned exactly once.
	if err := cb(host, addr, key1.PublicKey()); err != nil {
		t.Fatalf("first-trust of new host should succeed: %v", err)
	}
	if got := countKnownHostsLines(t, khPath); got != 1 {
		t.Fatalf("known_hosts lines after first trust = %d, want 1", got)
	}

	// Same key again: must keep working and must not duplicate the entry.
	if err := cb(host, addr, key1.PublicKey()); err != nil {
		t.Fatalf("re-validating the pinned key should succeed: %v", err)
	}
	if got := countKnownHostsLines(t, khPath); got != 1 {
		t.Fatalf("known_hosts lines after re-validation = %d, want 1 (no duplicate)", got)
	}

	// A different key for the same host is the MITM / key-rotation signal: the
	// connection must be rejected and the conflicting key must NOT be appended.
	err = cb(host, addr, key2.PublicKey())
	if err == nil {
		t.Fatal("host key change was accepted; MITM protection missing")
	}
	if !errors.Is(err, ErrHostKeyMismatch) {
		t.Fatalf("host key change error = %v, want errors.Is(err, ErrHostKeyMismatch)", err)
	}
	kind, retryable := ClassifyError(err)
	if kind != types.ErrKindHostKeyMismatch {
		t.Errorf("ClassifyError(host key change) kind = %q, want %q", kind, types.ErrKindHostKeyMismatch)
	}
	if retryable {
		t.Error("host key mismatch must not be retryable")
	}
	if got := countKnownHostsLines(t, khPath); got != 1 {
		t.Fatalf("known_hosts lines after mismatch = %d, want 1 (no conflicting append): %s", got, readFileOrEmpty(khPath))
	}
}

// TestBastionHostKeyVerified proves the jump host is validated against the same
// known_hosts policy as the target (no more InsecureIgnoreHostKey). The bastion
// stays on one address but presents a different host key on the second
// connection, which must be rejected without appending the new key.
func TestBastionHostKeyVerified(t *testing.T) {
	targetAddr, stopTarget := startTestSSHServer(t)
	defer stopTarget()

	key1 := genTestKey(t)
	key2 := genTestKey(t)
	bastion := startConfigurableSSHServer(t, testSSHServerOpts{
		directTCPIP: true,
		hostKeyFor: func(connIndex int) ssh.Signer {
			if connIndex == 0 {
				return key1
			}
			return key2
		},
	})

	khPath := filepath.Join(t.TempDir(), "known_hosts")
	cfg := &types.ServerConfig{
		ID:   "bastion-target",
		Host: "127.0.0.1",
		Port: portFromAddr(targetAddr),
		User: "testuser",
		Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
		Bastion: &types.BastionConfig{
			Host: "127.0.0.1",
			Port: portFromAddr(bastion.Addr),
			User: "testuser",
			Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
		},
		KnownHostsPath: khPath,
	}
	opts := ConnectOptions{
		ConnectTimeout: 3 * time.Second,
		Retry:          RetryConfig{MaxAttempts: 3, BaseDelay: 10 * time.Millisecond, MaxDelay: 50 * time.Millisecond},
	}

	first, _, err := ConnectWithDiagnostics(context.Background(), cfg, opts)
	if err != nil {
		t.Fatalf("first connect through bastion should auto-trust the bastion key: %v", err)
	}
	_ = first.Close()
	if got := countKnownHostsLines(t, khPath); got == 0 {
		t.Fatal("first connect through bastion wrote no known_hosts entry")
	}
	linesAfterFirst := countKnownHostsLines(t, khPath)

	second, _, err := ConnectWithDiagnostics(context.Background(), cfg, opts)
	if err == nil {
		_ = second.Close()
		t.Fatal("bastion host key change was accepted; jump host is not verified")
	}
	if !errors.Is(err, ErrHostKeyMismatch) {
		t.Fatalf("bastion host key change error = %v, want errors.Is(err, ErrHostKeyMismatch)", err)
	}
	kind, retryable := ClassifyError(err)
	if kind != types.ErrKindHostKeyMismatch {
		t.Errorf("ClassifyError(bastion mismatch) kind = %q, want %q", kind, types.ErrKindHostKeyMismatch)
	}
	if retryable {
		t.Error("bastion host key mismatch must not be retryable")
	}
	if got := countKnownHostsLines(t, khPath); got != linesAfterFirst {
		t.Fatalf("known_hosts lines changed after bastion mismatch: got %d, want %d (no conflicting append)", got, linesAfterFirst)
	}
	if got := bastion.AcceptCount(); got != 2 {
		t.Errorf("bastion accepted %d connections, want 2 (no retry on host key mismatch)", got)
	}
}

// --- B3: handshake deadline and IPv6 ------------------------------------

// TestHandshakeDeadline covers a peer that accepts TCP but never sends an SSH
// banner. Both the direct path and the jump-host path must abort at
// ConnectTimeout and surface a network_timeout classification.
func TestHandshakeDeadline(t *testing.T) {
	t.Run("direct", func(t *testing.T) {
		targetAddr := startBannerlessListener(t)
		cfg := &types.ServerConfig{
			Host: "127.0.0.1",
			Port: portFromAddr(targetAddr),
			User: "testuser",
			Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
		}
		opts := ConnectOptions{
			ConnectTimeout: 150 * time.Millisecond,
			Retry:          RetryConfig{MaxAttempts: 1},
		}

		started := time.Now()
		client, _, err := ConnectWithDiagnostics(context.Background(), cfg, opts)
		elapsed := time.Since(started)
		if client != nil {
			_ = client.Close()
		}
		if err == nil {
			t.Fatal("banner-less peer: expected handshake timeout, got a connection")
		}
		if elapsed > time.Second {
			t.Fatalf("handshake timeout not enforced: ConnectWithDiagnostics took %s (ConnectTimeout 150ms)", elapsed)
		}
		kind, _ := ClassifyError(err)
		if kind != types.ErrKindNetworkTimeout {
			t.Fatalf("ClassifyError(%v) kind = %q, want %q", err, kind, types.ErrKindNetworkTimeout)
		}
	})

	t.Run("via bastion", func(t *testing.T) {
		targetAddr := startBannerlessListener(t)
		bastion := startConfigurableSSHServer(t, testSSHServerOpts{directTCPIP: true})
		cfg := &types.ServerConfig{
			Host: "127.0.0.1",
			Port: portFromAddr(targetAddr),
			User: "testuser",
			Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
			Bastion: &types.BastionConfig{
				Host: "127.0.0.1",
				Port: portFromAddr(bastion.Addr),
				User: "testuser",
				Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
			},
		}
		opts := ConnectOptions{
			ConnectTimeout: 150 * time.Millisecond,
			Retry:          RetryConfig{MaxAttempts: 1},
		}

		started := time.Now()
		client, _, err := ConnectWithDiagnostics(context.Background(), cfg, opts)
		elapsed := time.Since(started)
		if client != nil {
			_ = client.Close()
		}
		if err == nil {
			t.Fatal("banner-less peer behind bastion: expected handshake timeout, got a connection")
		}
		if elapsed > 2*time.Second {
			t.Fatalf("bastion handshake timeout not enforced: ConnectWithDiagnostics took %s (ConnectTimeout 150ms)", elapsed)
		}
		kind, _ := ClassifyError(err)
		if kind != types.ErrKindNetworkTimeout {
			t.Fatalf("ClassifyError(%v) kind = %q, want %q", err, kind, types.ErrKindNetworkTimeout)
		}
	})
}

// TestIPv6Address dials an IPv6 loopback server using an unbracketed Host
// ("::1") to prove address formatting uses net.JoinHostPort, and checks the
// pinned known_hosts entry uses the bracketed form.
func TestIPv6Address(t *testing.T) {
	khPath := filepath.Join(t.TempDir(), "known_hosts")

	ln6, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		// IPv6 loopback is unavailable in this environment. Still verify that
		// known_hosts normalization handles a bracketed IPv6 host.
		t.Logf("IPv6 loopback unavailable (%v); checking known_hosts normalization only", err)
		cb, cbErr := defaultHostKeyCallback(khPath)
		if cbErr != nil {
			t.Fatalf("defaultHostKeyCallback: %v", cbErr)
		}
		key := genTestKey(t)
		addr := &net.TCPAddr{IP: net.IPv6loopback, Port: 2222}
		if cbErr := cb("[::1]:2222", addr, key.PublicKey()); cbErr != nil {
			t.Fatalf("knownhosts normalization rejected IPv6 host: %v", cbErr)
		}
		if data := readFileOrEmpty(khPath); !strings.Contains(data, "[::1]:2222") {
			t.Fatalf("known_hosts should record bracketed IPv6 host, got: %s", data)
		}
		t.Skip("IPv6 loopback not available on this host")
	}

	srv := startConfigurableSSHServer(t, testSSHServerOpts{listener: ln6})
	host, portStr, err := net.SplitHostPort(srv.Addr)
	if err != nil {
		t.Fatalf("split listen address %q: %v", srv.Addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parse port %q: %v", portStr, err)
	}

	cfg := &types.ServerConfig{
		Host:           host, // "::1" without brackets on purpose
		Port:           port,
		User:           "testuser",
		Auth:           types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
		KnownHostsPath: khPath,
	}
	client, _, err := ConnectWithDiagnostics(context.Background(), cfg, ConnectOptions{
		ConnectTimeout: 3 * time.Second,
		Retry:          RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("connect to IPv6 loopback %s via Host=%q failed: %v", srv.Addr, host, err)
	}
	defer client.Close()

	wantHost := "[" + host + "]:" + portStr
	if data := readFileOrEmpty(khPath); !strings.Contains(data, wantHost) {
		t.Fatalf("known_hosts should record IPv6 host %q, got: %s", wantHost, data)
	}
}

// --- B4: keepalive watchdog ---------------------------------------------

func TestKeepAliveWatchdogTimeoutAndRecovery(t *testing.T) {
	t.Run("consecutive timeouts disconnect", func(t *testing.T) {
		srv := startConfigurableSSHServer(t, testSSHServerOpts{
			keepAliveFunc: func(attempt int) bool { return false }, // never reply -> timeouts
		})
		cfg := &types.ServerConfig{
			Host: "127.0.0.1",
			Port: portFromAddr(srv.Addr),
			User: "testuser",
			Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
		}
		client, _, err := ConnectWithDiagnostics(context.Background(), cfg, ConnectOptions{
			ConnectTimeout: 3 * time.Second,
			Retry:          RetryConfig{MaxAttempts: 1},
			KeepAlive: KeepAliveConfig{
				Interval:    40 * time.Millisecond,
				Timeout:     40 * time.Millisecond,
				MaxFailures: 3,
			},
		})
		if err != nil {
			t.Fatalf("ConnectWithDiagnostics: %v", err)
		}
		defer client.Close()

		started := time.Now()
		select {
		case <-client.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("client.Done() did not close after 3 consecutive keepalive timeouts")
		}
		elapsed := time.Since(started)
		if elapsed < 80*time.Millisecond {
			t.Fatalf("watchdog disconnected after %s; expected consecutive failures (MaxFailures=3)", elapsed)
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("watchdog took %s to disconnect; expected a bounded number of keepalive cycles", elapsed)
		}
		if err := client.Err(); !errors.Is(err, ErrKeepAliveTimeout) {
			t.Fatalf("client.Err() = %v, want errors.Is(err, ErrKeepAliveTimeout)", err)
		}
		select {
		case <-srv.FirstConnClosed():
		case <-time.After(time.Second):
			t.Fatal("underlying connection was not closed by the keepalive watchdog")
		}
	})

	t.Run("single failure recovers", func(t *testing.T) {
		srv := startConfigurableSSHServer(t, testSSHServerOpts{
			// Every probe is answered, but attempts 1 and 3 are answered only
			// after 70ms (> Timeout 40ms). Each therefore contributes exactly
			// one timeout failure, while attempt 2 arrives in time and must
			// reset the consecutive-failure counter.
			keepAliveFunc: func(attempt int) bool { return true },
			keepAliveDelayFunc: func(attempt int) time.Duration {
				if attempt == 1 || attempt == 3 {
					return 70 * time.Millisecond
				}
				return 0
			},
		})
		cfg := &types.ServerConfig{
			Host: "127.0.0.1",
			Port: portFromAddr(srv.Addr),
			User: "testuser",
			Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
		}
		client, _, err := ConnectWithDiagnostics(context.Background(), cfg, ConnectOptions{
			ConnectTimeout: 3 * time.Second,
			Retry:          RetryConfig{MaxAttempts: 1},
			KeepAlive: KeepAliveConfig{
				Interval:    50 * time.Millisecond,
				Timeout:     40 * time.Millisecond,
				MaxFailures: 2,
			},
		})
		if err != nil {
			t.Fatalf("ConnectWithDiagnostics: %v", err)
		}
		defer client.Close()

		// Timeline: probe#1 at t50 is answered after 70ms (> Timeout), so it
		// contributes one timeout failure around t90 and its late reply resets
		// the counter; probe#2 is answered immediately; probe#3 is again
		// answered after 70ms, contributing exactly one more timeout. With
		// MaxFailures=2 the connection must survive, proving both that a
		// timeout is counted and that a later success resets the counter.
		select {
		case <-client.Done():
			t.Fatalf("client disconnected although each timeout was followed by a successful probe: %v", client.Err())
		case <-time.After(450 * time.Millisecond):
		}
		if err := client.Err(); err != nil {
			t.Fatalf("client.Err() = %v after recovery, want nil", err)
		}
		if got := srv.KeepAliveCount(); got < 3 {
			t.Fatalf("server saw %d keepalive probes, want >= 3 (one timed out, one succeeded, one timed out again)", got)
		}

		// The connection must still be usable.
		reqErr := make(chan error, 1)
		go func() {
			_, _, sendErr := client.SendRequest("keepalive@openssh.com", true, nil)
			reqErr <- sendErr
		}()
		select {
		case err := <-reqErr:
			if err != nil {
				t.Fatalf("connection is not usable after recovery: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("keepalive request did not complete; connection appears stuck")
		}
	})

	t.Run("via bastion", func(t *testing.T) {
		targetAddr, stopTarget := startTestSSHServer(t)
		defer stopTarget()
		// The bastion black-holes keepalive requests while the target is healthy,
		// proving the watchdog is attached to the outermost (jump) connection.
		bastion := startConfigurableSSHServer(t, testSSHServerOpts{
			directTCPIP:   true,
			keepAliveFunc: func(attempt int) bool { return false },
		})
		cfg := &types.ServerConfig{
			Host: "127.0.0.1",
			Port: portFromAddr(targetAddr),
			User: "testuser",
			Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
			Bastion: &types.BastionConfig{
				Host: "127.0.0.1",
				Port: portFromAddr(bastion.Addr),
				User: "testuser",
				Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
			},
		}
		client, _, err := ConnectWithDiagnostics(context.Background(), cfg, ConnectOptions{
			ConnectTimeout: 3 * time.Second,
			Retry:          RetryConfig{MaxAttempts: 1},
			KeepAlive: KeepAliveConfig{
				Interval:    40 * time.Millisecond,
				Timeout:     40 * time.Millisecond,
				MaxFailures: 3,
			},
		})
		if err != nil {
			t.Fatalf("ConnectWithDiagnostics via bastion: %v", err)
		}
		defer client.Close()

		started := time.Now()
		select {
		case <-client.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("client.Done() did not close after the bastion black-holed 3 keepalives")
		}
		elapsed := time.Since(started)
		if elapsed < 80*time.Millisecond {
			t.Fatalf("watchdog disconnected after %s; expected consecutive failures (MaxFailures=3)", elapsed)
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("watchdog took %s to disconnect via bastion; expected a bounded number of keepalive cycles", elapsed)
		}
		if err := client.Err(); !errors.Is(err, ErrKeepAliveTimeout) {
			t.Fatalf("client.Err() = %v, want errors.Is(err, ErrKeepAliveTimeout)", err)
		}
		select {
		case <-bastion.FirstConnClosed():
		case <-time.After(time.Second):
			t.Fatal("bastion underlying connection was not closed by the keepalive watchdog")
		}
	})
}

// --- B5: error classification and retry policy ---------------------------

func TestClassifyError(t *testing.T) {
	signer := genTestKey(t)
	mismatchKeyErr := &knownhosts.KeyError{
		Want: []knownhosts.KnownKey{{Key: signer.PublicKey(), Filename: "known_hosts", Line: 1}},
	}

	cases := []struct {
		name          string
		err           error
		wantKind      types.ErrorKind
		wantRetryable bool
	}{
		{"host key mismatch sentinel", fmt.Errorf("connect: %w", ErrHostKeyMismatch), types.ErrKindHostKeyMismatch, false},
		{"knownhosts key error with wanted keys", mismatchKeyErr, types.ErrKindHostKeyMismatch, false},
		{"auth failed sentinel", fmt.Errorf("connect: %w", ErrAuthFailed), types.ErrKindAuthFailed, false},
		{"auth not configured sentinel", fmt.Errorf("connect: %w", ErrAuthNotConfigured), types.ErrKindAuthFailed, false},
		{"config invalid sentinel", fmt.Errorf("%w: bad port", ErrConfigInvalid), types.ErrKindConfigInvalid, false},
		{"server not found sentinel", fmt.Errorf("%w: nope", ErrServerNotFound), types.ErrKindConfigInvalid, false},
		{"sftp bad message", &sftp.StatusError{Code: uint32(sftp.ErrSSHFxBadMessage)}, types.ErrKindProtocol, false},
		{"sftp op unsupported", &sftp.StatusError{Code: uint32(sftp.ErrSSHFxOpUnsupported)}, types.ErrKindProtocol, false},
		{"ssh open channel rejected", &ssh.OpenChannelError{Reason: ssh.UnknownChannelType, Message: "nope"}, types.ErrKindProtocol, false},
		{"connect timeout sentinel", fmt.Errorf("dial: %w", ErrConnectTimeout), types.ErrKindNetworkTimeout, true},
		{"handshake timeout sentinel", fmt.Errorf("handshake: %w", ErrHandshakeTimeout), types.ErrKindNetworkTimeout, true},
		{"keepalive timeout sentinel", fmt.Errorf("keepalive: %w", ErrKeepAliveTimeout), types.ErrKindNetworkTimeout, true},
		{"context canceled", context.Canceled, types.ErrKindCanceled, false},
		// A caller-imposed deadline is not a transient link failure; retrying it
		// would only consume the already-expired budget.
		{"context deadline exceeded", context.DeadlineExceeded, types.ErrKindNetworkTimeout, false},
		{"io.EOF", io.EOF, types.ErrKindNetworkDisconnected, true},
		// Typed net.Error timeout (no error-string matching): dial errors that
		// implement Timeout() must be classified as retryable network timeouts.
		{"net.Error timeout", &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "i/o timeout", Name: "example.com", IsTimeout: true}}, types.ErrKindNetworkTimeout, true},
		{"connection reset", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, types.ErrKindNetworkDisconnected, true},
		{"connection refused", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, types.ErrKindNetworkDisconnected, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, retryable := ClassifyError(tc.err)
			if kind != tc.wantKind {
				t.Errorf("ClassifyError(%v) kind = %q, want %q", tc.err, kind, tc.wantKind)
			}
			if retryable != tc.wantRetryable {
				t.Errorf("ClassifyError(%v) retryable = %v, want %v", tc.err, retryable, tc.wantRetryable)
			}
		})
	}
}

// TestConnectRetryDirectAndBastion covers the typed exponential-backoff retry
// policy: transient dial/handshake failures are retried (direct and via a jump
// host) while permanent failures are attempted exactly once.
func TestConnectRetryDirectAndBastion(t *testing.T) {
	t.Run("direct transient handshake failure retried", func(t *testing.T) {
		srv := startConfigurableSSHServer(t, testSSHServerOpts{
			failFirst:    1,                     // first accepted connection dies before the handshake
			preHandshake: 30 * time.Millisecond, // makes KexMs measurable
		})
		cfg := &types.ServerConfig{
			Host: "127.0.0.1",
			Port: portFromAddr(srv.Addr),
			User: "testuser",
			Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
		}
		client, diag, err := ConnectWithDiagnostics(context.Background(), cfg, ConnectOptions{
			ConnectTimeout: 3 * time.Second,
			Retry:          RetryConfig{MaxAttempts: 3, BaseDelay: 20 * time.Millisecond, MaxDelay: 100 * time.Millisecond},
		})
		if err != nil {
			t.Fatalf("expected retry to recover from a transient handshake failure: %v", err)
		}
		defer client.Close()

		if diag.RetryCount < 1 {
			t.Errorf("Diagnostics().RetryCount = %d, want >= 1", diag.RetryCount)
		}
		if diag.Timings.TotalMs <= 0 {
			t.Errorf("Timings.TotalMs = %d, want > 0", diag.Timings.TotalMs)
		}
		if diag.Timings.KexMs <= 0 {
			t.Errorf("Timings.KexMs = %d, want > 0 (server delayed the handshake 30ms)", diag.Timings.KexMs)
		}
		if diag.Timings.DialMs < 0 || diag.Timings.AuthMs < 0 {
			t.Errorf("timings must be non-negative, got %+v", diag.Timings)
		}
		if got := srv.AcceptCount(); got != 2 {
			t.Errorf("server accepted %d connections, want 2 (1 failed + 1 successful)", got)
		}
	})

	t.Run("exponential backoff across two transient failures", func(t *testing.T) {
		srv := startConfigurableSSHServer(t, testSSHServerOpts{failFirst: 2})
		cfg := &types.ServerConfig{
			Host: "127.0.0.1",
			Port: portFromAddr(srv.Addr),
			User: "testuser",
			Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
		}
		started := time.Now()
		client, diag, err := ConnectWithDiagnostics(context.Background(), cfg, ConnectOptions{
			ConnectTimeout: 3 * time.Second,
			Retry: RetryConfig{
				MaxAttempts: 3,
				BaseDelay:   40 * time.Millisecond,
				MaxDelay:    500 * time.Millisecond,
			},
		})
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("expected the third attempt to succeed after two transient failures: %v", err)
		}
		defer client.Close()

		if diag.RetryCount != 2 {
			t.Errorf("Diagnostics().RetryCount = %d, want exactly 2 (two retries)", diag.RetryCount)
		}
		// Exponential backoff with ±25% jitter: the first delay is at least
		// 40ms*0.75 = 30ms and the second at least 80ms*0.75 = 60ms, so the
		// accumulated wait cannot be below 90ms. Keep an 85ms floor for
		// scheduler/timer granularity.
		if elapsed < 85*time.Millisecond {
			t.Errorf("connection succeeded after %s; exponential backoff should have accumulated >= 85ms (40ms then 80ms, ±25%% jitter)", elapsed)
		}
		if got := srv.AcceptCount(); got != 3 {
			t.Errorf("server accepted %d connections, want 3 (2 failed + 1 successful)", got)
		}
	})

	t.Run("bastion transient failure retried", func(t *testing.T) {
		targetAddr, stopTarget := startTestSSHServer(t)
		defer stopTarget()
		bastion := startConfigurableSSHServer(t, testSSHServerOpts{
			directTCPIP: true,
			failFirst:   1, // first bastion connection dies before its handshake completes
		})
		cfg := &types.ServerConfig{
			Host: "127.0.0.1",
			Port: portFromAddr(targetAddr),
			User: "testuser",
			Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
			Bastion: &types.BastionConfig{
				Host: "127.0.0.1",
				Port: portFromAddr(bastion.Addr),
				User: "testuser",
				Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
			},
		}
		client, diag, err := ConnectWithDiagnostics(context.Background(), cfg, ConnectOptions{
			ConnectTimeout: 3 * time.Second,
			Retry:          RetryConfig{MaxAttempts: 3, BaseDelay: 20 * time.Millisecond, MaxDelay: 100 * time.Millisecond},
		})
		if err != nil {
			t.Fatalf("expected retry to recover from a transient bastion failure: %v", err)
		}
		defer client.Close()
		if diag.RetryCount < 1 {
			t.Errorf("Diagnostics().RetryCount = %d, want >= 1", diag.RetryCount)
		}
		if got := bastion.AcceptCount(); got != 2 {
			t.Errorf("bastion accepted %d connections, want 2 (1 failed + 1 successful)", got)
		}
	})

	t.Run("auth failure not retried", func(t *testing.T) {
		srv := startConfigurableSSHServer(t, testSSHServerOpts{})
		cfg := &types.ServerConfig{
			Host: "127.0.0.1",
			Port: portFromAddr(srv.Addr),
			User: "testuser",
			Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "wrong-password"},
		}
		_, _, err := ConnectWithDiagnostics(context.Background(), cfg, ConnectOptions{
			ConnectTimeout: 3 * time.Second,
			Retry:          RetryConfig{MaxAttempts: 3, BaseDelay: 20 * time.Millisecond, MaxDelay: 100 * time.Millisecond},
		})
		if err == nil {
			t.Fatal("expected authentication failure")
		}
		if !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("error = %v, want errors.Is(err, ErrAuthFailed)", err)
		}
		if got := srv.AcceptCount(); got != 1 {
			t.Errorf("server accepted %d connections, want 1 (auth failure must not be retried)", got)
		}
	})

	t.Run("config error not retried", func(t *testing.T) {
		cfg := &types.ServerConfig{
			Host: "127.0.0.1",
			Port: 22,
			User: "testuser",
			Auth: types.AuthConfig{
				Method:         types.AuthKey,
				PrivateKeyPath: "", // missing key path -> ErrAuthNotConfigured before any dial
			},
		}
		started := time.Now()
		client, diag, err := ConnectWithDiagnostics(context.Background(), cfg, ConnectOptions{
			ConnectTimeout: 3 * time.Second,
			// BaseDelay is far above the assertion window: any retry would exceed it.
			Retry: RetryConfig{MaxAttempts: 3, BaseDelay: 200 * time.Millisecond, MaxDelay: 200 * time.Millisecond},
		})
		elapsed := time.Since(started)
		if client != nil {
			_ = client.Close()
			t.Fatal("configuration error must not return a live client")
		}
		if err == nil {
			t.Fatal("expected a configuration error for an empty private key path")
		}
		if !errors.Is(err, ErrAuthNotConfigured) {
			t.Fatalf("error = %v, want errors.Is(err, ErrAuthNotConfigured)", err)
		}
		if _, retryable := ClassifyError(err); retryable {
			t.Error("configuration error must not be retryable")
		}
		if diag == nil {
			t.Fatal("ConnectWithDiagnostics must return diagnostics even when configuration is invalid")
		}
		if diag.RetryCount != 0 {
			t.Errorf("Diagnostics().RetryCount = %d, want 0", diag.RetryCount)
		}
		if elapsed >= 150*time.Millisecond {
			t.Errorf("config error took %s; a retry would wait BaseDelay=200ms, so this indicates retrying a permanent error", elapsed)
		}
	})

	t.Run("host key mismatch not retried", func(t *testing.T) {
		key1 := genTestKey(t)
		key2 := genTestKey(t)
		srv := startConfigurableSSHServer(t, testSSHServerOpts{
			hostKeyFor: func(int) ssh.Signer { return key2 },
		})
		khPath := filepath.Join(t.TempDir(), "known_hosts")
		line := knownhosts.Line([]string{srv.Addr}, key1.PublicKey())
		if err := os.WriteFile(khPath, []byte(line+"\n"), 0o600); err != nil {
			t.Fatalf("seed known_hosts: %v", err)
		}
		cfg := &types.ServerConfig{
			Host:           "127.0.0.1",
			Port:           portFromAddr(srv.Addr),
			User:           "testuser",
			Auth:           types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
			KnownHostsPath: khPath,
		}
		_, _, err := ConnectWithDiagnostics(context.Background(), cfg, ConnectOptions{
			ConnectTimeout: 3 * time.Second,
			Retry:          RetryConfig{MaxAttempts: 3, BaseDelay: 20 * time.Millisecond, MaxDelay: 100 * time.Millisecond},
		})
		if err == nil {
			t.Fatal("expected host key mismatch rejection")
		}
		if !errors.Is(err, ErrHostKeyMismatch) {
			t.Fatalf("error = %v, want errors.Is(err, ErrHostKeyMismatch)", err)
		}
		if got := srv.AcceptCount(); got != 1 {
			t.Errorf("server accepted %d connections, want 1 (host key mismatch must not be retried)", got)
		}
	})

	t.Run("connection refused not retried", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("reserve port: %v", err)
		}
		refusedAddr := ln.Addr().String()
		_ = ln.Close()

		cfg := &types.ServerConfig{
			Host: "127.0.0.1",
			Port: portFromAddr(refusedAddr),
			User: "testuser",
			Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
		}
		started := time.Now()
		_, _, err = ConnectWithDiagnostics(context.Background(), cfg, ConnectOptions{
			ConnectTimeout: 500 * time.Millisecond,
			// A BaseDelay far above the assertion window proves no retry happened.
			Retry: RetryConfig{MaxAttempts: 3, BaseDelay: 200 * time.Millisecond, MaxDelay: 200 * time.Millisecond},
		})
		elapsed := time.Since(started)
		if err == nil {
			t.Fatal("expected connection refused error")
		}
		kind, retryable := ClassifyError(err)
		if kind != types.ErrKindNetworkDisconnected {
			t.Errorf("ClassifyError(refused) kind = %q, want %q", kind, types.ErrKindNetworkDisconnected)
		}
		if retryable {
			t.Error("connection refused must not be retryable")
		}
		if elapsed >= 150*time.Millisecond {
			t.Errorf("connection refused took %s; a retry would wait BaseDelay=200ms, so this indicates retrying a permanent error", elapsed)
		}
	})
}

// TestWrapSentinelPreservesBothCauses verifies the Go 1.18-compatible wrapper:
// errors.Is must match both the sentinel and the cause, and errors.As must see
// through to the cause type.
func TestWrapSentinelPreservesBothCauses(t *testing.T) {
	cause := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	err := wrapSentinel(ErrConnectTimeout, cause, "dial example.com:22")

	if !errors.Is(err, ErrConnectTimeout) {
		t.Errorf("errors.Is(err, ErrConnectTimeout) = false, want true")
	}
	if !errors.Is(err, cause) {
		t.Errorf("errors.Is(err, cause) = false, want true")
	}
	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		t.Errorf("errors.As(err, *net.OpError) = false, want true")
	}
	if !strings.Contains(err.Error(), "dial example.com:22") {
		t.Errorf("error text %q does not include the context prefix", err.Error())
	}
	if !strings.Contains(err.Error(), cause.Error()) {
		t.Errorf("error text %q does not include the cause %q", err.Error(), cause.Error())
	}
	kind, retryable := ClassifyError(err)
	if kind != types.ErrKindNetworkTimeout || !retryable {
		t.Errorf("ClassifyError = (%q, %v), want (%q, true)", kind, retryable, types.ErrKindNetworkTimeout)
	}
}

// TestBastionDiagnosticsDialTiming proves the bastion handshake dial time and
// the tunneled dial time are accumulated into DialMs (previously always 0).
func TestBastionDiagnosticsDialTiming(t *testing.T) {
	targetAddr, stopTarget := startTestSSHServer(t)
	defer stopTarget()
	bastion := startConfigurableSSHServer(t, testSSHServerOpts{
		directTCPIP:     true,
		directDialDelay: 60 * time.Millisecond,
	})
	cfg := &types.ServerConfig{
		Host: "127.0.0.1",
		Port: portFromAddr(targetAddr),
		User: "testuser",
		Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
		Bastion: &types.BastionConfig{
			Host: "127.0.0.1",
			Port: portFromAddr(bastion.Addr),
			User: "testuser",
			Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
		},
	}
	client, diag, err := ConnectWithDiagnostics(context.Background(), cfg, ConnectOptions{
		ConnectTimeout: 3 * time.Second,
		Retry:          RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("ConnectWithDiagnostics via bastion: %v", err)
	}
	defer client.Close()

	if got := diag.Timings.DialMs; got < 50 {
		t.Fatalf("Timings.DialMs = %d, want >= 50 (bastion dial + tunneled dial must be accumulated)", got)
	}
}

// TestConnectFailureDiagnosticsAuthTiming proves AuthMs is recorded on the
// failure path when the handshake fails after the host key callback.
func TestConnectFailureDiagnosticsAuthTiming(t *testing.T) {
	srv := startConfigurableSSHServer(t, testSSHServerOpts{authDelay: 60 * time.Millisecond})
	cfg := &types.ServerConfig{
		Host: "127.0.0.1",
		Port: portFromAddr(srv.Addr),
		User: "testuser",
		Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "wrong-password"},
	}
	client, diag, err := ConnectWithDiagnostics(context.Background(), cfg, ConnectOptions{
		ConnectTimeout: 3 * time.Second,
		Retry:          RetryConfig{MaxAttempts: 1},
	})
	if client != nil {
		_ = client.Close()
		t.Fatal("failed connection returned a live client")
	}
	if err == nil {
		t.Fatal("expected an authentication error")
	}
	if !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("error = %v, want errors.Is(err, ErrAuthFailed)", err)
	}
	if diag == nil {
		t.Fatal("failed connection returned nil diagnostics")
	}
	if diag.ErrorKind != types.ErrKindAuthFailed {
		t.Errorf("Diagnostics().ErrorKind = %q, want %q", diag.ErrorKind, types.ErrKindAuthFailed)
	}
	if diag.Timings.AuthMs < 50 {
		t.Fatalf("Timings.AuthMs = %d, want >= 50 (server delayed auth by 60ms)", diag.Timings.AuthMs)
	}
}

func TestBuildAuthMethodsValidatesBastionCredentials(t *testing.T) {
	_, err := buildAuthMethods(&types.AuthConfig{Method: types.AuthPassword}, "bastion")
	if !errors.Is(err, ErrAuthNotConfigured) {
		t.Errorf("empty bastion password error = %v, want ErrAuthNotConfigured", err)
	}

	_, err = buildAuthMethods(&types.AuthConfig{Method: types.AuthKey}, "bastion")
	if !errors.Is(err, ErrAuthNotConfigured) {
		t.Errorf("empty bastion key path error = %v, want ErrAuthNotConfigured", err)
	}
}

// --- test helpers ---------------------------------------------------------

// testSSHServerOpts configures the in-process SSH server used by the U1 tests.
type testSSHServerOpts struct {
	// listener overrides the default listener (default 127.0.0.1:0).
	listener net.Listener
	// hostKeyFor returns the host key for the n-th accepted connection
	// (0-based). Defaults to one stable generated key.
	hostKeyFor func(connIndex int) ssh.Signer
	// failFirst closes the first N accepted TCP connections before the SSH
	// handshake, simulating a transient link failure.
	failFirst int
	// preHandshake delays the server-side handshake, making KexMs measurable.
	preHandshake time.Duration
	// directTCPIP enables the "direct-tcpip" channel used for jump-host tests.
	directTCPIP bool
	// keepAliveFunc decides whether the n-th (1-based) keepalive request is
	// answered. nil means always answer.
	keepAliveFunc func(attempt int) bool
	// keepAliveDelayFunc optionally delays the reply to the n-th (1-based)
	// keepalive request, simulating a slow reply that exceeds the client's
	// per-probe timeout but still arrives later.
	keepAliveDelayFunc func(attempt int) time.Duration
	// directDialDelay delays the bastion's tunnel dial to the target, making
	// the client-side tunnel dial time measurable.
	directDialDelay time.Duration
	// authDelay delays every password authentication attempt (success or
	// rejection), making AuthMs measurable in failure diagnostics.
	authDelay time.Duration
}

type testSSHServer struct {
	Addr string

	listener    net.Listener
	accepts     int32
	keepAlives  int32
	firstClosed chan struct{}
	closeOnce   sync.Once
	stopOnce    sync.Once

	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func startConfigurableSSHServer(t *testing.T, opts testSSHServerOpts) *testSSHServer {
	t.Helper()
	if opts.hostKeyFor == nil {
		key := genTestKey(t)
		opts.hostKeyFor = func(int) ssh.Signer { return key }
	}
	ln := opts.listener
	if ln == nil {
		var err error
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
	}
	s := &testSSHServer{
		Addr:        ln.Addr().String(),
		listener:    ln,
		firstClosed: make(chan struct{}),
		conns:       make(map[net.Conn]struct{}),
	}
	go s.acceptLoop(opts)
	t.Cleanup(s.stop)
	return s
}

func (s *testSSHServer) AcceptCount() int {
	return int(atomic.LoadInt32(&s.accepts))
}

func (s *testSSHServer) KeepAliveCount() int {
	return int(atomic.LoadInt32(&s.keepAlives))
}

func (s *testSSHServer) FirstConnClosed() <-chan struct{} {
	return s.firstClosed
}

func (s *testSSHServer) acceptLoop(opts testSSHServerOpts) {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		n := int(atomic.AddInt32(&s.accepts, 1))
		if n <= opts.failFirst {
			_ = conn.Close()
			continue
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		go s.handleConn(conn, n-1, opts)
	}
}

func (s *testSSHServer) handleConn(conn net.Conn, connIndex int, opts testSSHServerOpts) {
	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		s.closeOnce.Do(func() { close(s.firstClosed) })
	}()

	if opts.preHandshake > 0 {
		time.Sleep(opts.preHandshake)
	}

	serverConfig := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if opts.authDelay > 0 {
				time.Sleep(opts.authDelay)
			}
			if c.User() == "testuser" && string(pass) == "testpass" {
				return nil, nil
			}
			return nil, fmt.Errorf("password rejected for %q", c.User())
		},
	}
	serverConfig.AddHostKey(opts.hostKeyFor(connIndex))

	sconn, chans, reqs, err := ssh.NewServerConn(conn, serverConfig)
	if err != nil {
		return
	}
	defer sconn.Close()

	go s.serveGlobalRequests(reqs, opts)

	for newChannel := range chans {
		switch newChannel.ChannelType() {
		case "direct-tcpip":
			if !opts.directTCPIP {
				_ = newChannel.Reject(ssh.UnknownChannelType, "direct-tcpip disabled")
				continue
			}
			s.forwardDirectTCPIP(newChannel, opts.directDialDelay)
		default:
			_ = newChannel.Reject(ssh.UnknownChannelType, "unsupported channel: "+newChannel.ChannelType())
		}
	}
}

func (s *testSSHServer) serveGlobalRequests(reqs <-chan *ssh.Request, opts testSSHServerOpts) {
	for req := range reqs {
		if req.Type == "keepalive@openssh.com" {
			attempt := int(atomic.AddInt32(&s.keepAlives, 1))
			reply := true
			if opts.keepAliveFunc != nil {
				reply = opts.keepAliveFunc(attempt)
			}
			if reply {
				if opts.keepAliveDelayFunc != nil {
					if delay := opts.keepAliveDelayFunc(attempt); delay > 0 {
						time.Sleep(delay)
					}
				}
				if req.WantReply {
					_ = req.Reply(true, nil)
				}
			}
			// When reply is false the request is intentionally left unanswered
			// so the client-side per-probe timeout fires.
			continue
		}
		if req.WantReply {
			_ = req.Reply(false, nil)
		}
	}
}

func (s *testSSHServer) forwardDirectTCPIP(newChannel ssh.NewChannel, dialDelay time.Duration) {
	payload := struct {
		Host       string
		Port       uint32
		OriginHost string
		OriginPort uint32
	}{}
	if err := ssh.Unmarshal(newChannel.ExtraData(), &payload); err != nil {
		_ = newChannel.Reject(ssh.ConnectionFailed, "bad direct-tcpip payload")
		return
	}
	if dialDelay > 0 {
		time.Sleep(dialDelay)
	}
	targetAddr := net.JoinHostPort(payload.Host, strconv.FormatUint(uint64(payload.Port), 10))
	upstream, err := net.Dial("tcp", targetAddr)
	if err != nil {
		_ = newChannel.Reject(ssh.ConnectionFailed, err.Error())
		return
	}
	ch, chReqs, err := newChannel.Accept()
	if err != nil {
		_ = upstream.Close()
		return
	}
	go ssh.DiscardRequests(chReqs)
	go func() {
		defer ch.Close()
		_, _ = io.Copy(ch, upstream)
	}()
	go func() {
		defer upstream.Close()
		_, _ = io.Copy(upstream, ch)
	}()
}

func (s *testSSHServer) stop() {
	s.stopOnce.Do(func() {
		_ = s.listener.Close()
		s.mu.Lock()
		for conn := range s.conns {
			_ = conn.Close()
		}
		s.mu.Unlock()
	})
}

// startBannerlessListener accepts TCP connections but never speaks the SSH
// protocol, simulating a black-holed peer that stalls the handshake. It returns
// the listen address; connections are cleaned up when the test ends.
func startBannerlessListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	var mu sync.Mutex
	conns := make(map[net.Conn]struct{})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns[conn] = struct{}{}
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for conn := range conns {
			_ = conn.Close()
		}
		mu.Unlock()
	})
	return ln.Addr().String()
}

func countKnownHostsLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read known_hosts %s: %v", path, err)
	}
	count := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	return count
}

func readFileOrEmpty(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}
