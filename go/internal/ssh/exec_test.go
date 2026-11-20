package ssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"ssh-skill/internal/types"
)

// shellCommand returns an *exec.Cmd that runs the given shell command string
// on the local OS. Windows uses cmd.exe /c; POSIX uses /bin/sh -c. Both
// support `echo` and `exit N` semantics identically for the assertions used
// in these tests.
func shellCommand(cmdLine string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.Command("cmd.exe", "/c", cmdLine)
	}
	return exec.Command("/bin/sh", "-c", cmdLine)
}

// startTestSSHServer starts an in-process SSH server that authenticates with
// password "testpass" and runs each requested command via /bin/sh -c.
// Returns the listen address and a stop function. The server accepts one
// session at a time; tests are short-lived.
//
// This avoids any external Docker dependency while exercising the full
// SSH handshake, session.Run, stdout/stderr capture and ExitError path.
func startTestSSHServer(t *testing.T) (addr string, stop func()) {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate ed25519 host key: %v", err)
	}
	_ = pub

	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}

	config := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == "testuser" && string(pass) == "testpass" {
				return nil, nil
			}
			return nil, fmt.Errorf("password rejected for %q", c.User())
		},
	}
	config.AddHostKey(signer)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	done := make(chan struct{})
	go func() {
		for {
			nConn, err := listener.Accept()
			if err != nil {
				return // listener closed
			}
			go func(conn net.Conn) {
				defer conn.Close()
				sconn, chans, reqs, err := ssh.NewServerConn(conn, config)
				if err != nil {
					return
				}
				defer sconn.Close()
				go ssh.DiscardRequests(reqs)
				for newChannel := range chans {
					if newChannel.ChannelType() != "session" {
						_ = newChannel.Reject(ssh.UnknownChannelType, "only session")
						continue
					}
					channel, requests, err := newChannel.Accept()
					if err != nil {
						continue
					}
					go func(ch ssh.Channel, reqs <-chan *ssh.Request) {
						defer ch.Close()
						for req := range reqs {
							if req.Type == "exec" {
								// SSH exec request payload format: uint32 big-endian
								// command length, followed by command bytes.
								if len(req.Payload) < 4 {
									_ = req.Reply(false, nil)
									continue
								}
								cmdLen := int(req.Payload[0])<<24 | int(req.Payload[1])<<16 | int(req.Payload[2])<<8 | int(req.Payload[3])
								if 4+cmdLen > len(req.Payload) {
									_ = req.Reply(false, nil)
									continue
								}
								cmdBytes := req.Payload[4 : 4+cmdLen]
								_ = req.Reply(true, nil)

								// Run the requested command on the test host OS.
								// Bound to 127.0.0.1; commands come from the test itself.
								cmd := shellCommand(string(cmdBytes))
								var stdoutBuf, stderrBuf bytes.Buffer
								cmd.Stdout = &stdoutBuf
								cmd.Stderr = &stderrBuf
								err := cmd.Run()
								_, _ = ch.Write(stdoutBuf.Bytes())
								_, _ = ch.Stderr().Write(stderrBuf.Bytes())
								exitCode := 0
								if err != nil {
									if exitErr, ok := err.(*exec.ExitError); ok {
										exitCode = exitErr.ExitCode()
									} else {
										exitCode = 1
									}
								}
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{uint32(exitCode)}))
								return
							}
							_ = req.Reply(false, nil)
						}
					}(channel, requests)
				}
			}(nConn)
		}
	}()

	stopFn := func() {
		_ = listener.Close()
		close(done)
	}
	return listener.Addr().String(), stopFn
}

func TestExecPasswordAuthSuccess(t *testing.T) {
	addr, stop := startTestSSHServer(t)
	defer stop()

	cfg := &types.ServerConfig{
		ID:   "test",
		Host: "127.0.0.1",
		Port: portFromAddr(addr),
		User: "testuser",
		Auth: types.AuthConfig{
			Method:            types.AuthPassword,
			EncryptedPassword: "testpass", // already-decrypted plaintext (cli layer responsibility)
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Happy path: command succeeds with stdout.
	result, err := Exec(ctx, cfg, "echo hello-ssh-skill", 5*time.Second)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if result.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0; stderr=%q", result.ExitCode, result.Stderr)
	}
	if result.Stdout != "hello-ssh-skill\n" && result.Stdout != "hello-ssh-skill\r\n" {
		t.Errorf("Stdout = %q, want \"hello-ssh-skill\\n\"", result.Stdout)
	}
}

func TestExecExitCodePropagation(t *testing.T) {
	addr, stop := startTestSSHServer(t)
	defer stop()

	cfg := &types.ServerConfig{
		ID:   "test",
		Host: "127.0.0.1",
		Port: portFromAddr(addr),
		User: "testuser",
		Auth: types.AuthConfig{
			Method:            types.AuthPassword,
			EncryptedPassword: "testpass",
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Command exits with non-zero code; we must NOT treat this as a Go error
	// and ExitCode must equal the remote exit status.
	result, err := Exec(ctx, cfg, "exit 42", 5*time.Second)
	if err != nil {
		t.Fatalf("Exec returned err for non-zero exit: %v (should be nil; caller inspects ExitCode)", err)
	}
	if result.ExitCode != 42 {
		t.Errorf("ExitCode = %d, want 42 (regression: previously -1 due to wrong type assertion)", result.ExitCode)
	}
}

func TestExecAuthFailureReturnsError(t *testing.T) {
	addr, stop := startTestSSHServer(t)
	defer stop()

	cfg := &types.ServerConfig{
		ID:   "test",
		Host: "127.0.0.1",
		Port: portFromAddr(addr),
		User: "testuser",
		Auth: types.AuthConfig{
			Method:            types.AuthPassword,
			EncryptedPassword: "wrong-password",
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	result, err := Exec(ctx, cfg, "echo should-not-run", 5*time.Second)
	if err == nil {
		t.Fatal("expected error for wrong password, got nil")
	}
	if result == nil {
		t.Fatal("expected non-nil result even on auth failure")
	}
	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1 on auth failure", result.ExitCode)
	}
}

func TestExecNilCfgServerIDPreserved(t *testing.T) {
	// Defensive: even if Connect fails, ServerID/Command must be set on result
	// so the audit log is still writable. Tests the I3 nil-guard indirectly.
	cfg := &types.ServerConfig{
		ID:   "unreachable",
		Host: "127.0.0.1",
		Port: 1, // unroutable port
		User: "x",
		Auth: types.AuthConfig{
			Method:            types.AuthPassword,
			EncryptedPassword: "x",
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	result, err := Exec(ctx, cfg, "uptime", 1*time.Second)
	if err == nil {
		t.Fatal("expected error for unroutable host")
	}
	if result == nil {
		t.Fatal("result must not be nil even on Connect failure")
	}
	if result.ServerID != "unreachable" || result.Command != "uptime" {
		t.Errorf("result identity fields not preserved: %+v", result)
	}
	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1 on connect failure", result.ExitCode)
	}
}

func portFromAddr(addr string) int {
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	var port int
	_, err = fmt.Sscanf(portStr, "%d", &port)
	if err != nil {
		return 0
	}
	return port
}

// ===========================================================================
// U2 TDD tests (B2 / B3 / B4).
//
// These tests are written before the U2 production implementation. They use
// the agreed U2 surface (ExecOptions/ExecWithOptions, TransferOptions,
// UploadWithOptions/DownloadWithOptions and the SFTP defaults) so the first
// run fails (RED) until U2 is implemented. Production code is intentionally
// untouched here: only tests and test helpers are added.
// ===========================================================================

// scriptedExecServerOpts configures an in-process SSH server whose exec
// handling is driven by the test. It differs from startTestSSHServer in that
// the handler owns the channel and decides whether to send an exit status,
// which is required to reproduce transport failures that are not
// *ssh.ExitError.
type scriptedExecServerOpts struct {
	// handle runs once the exec request has been accepted. The server closes
	// the channel after handle returns. When nil a local shell runs the
	// command and an exit status is sent (matching startTestSSHServer).
	handle func(ch ssh.Channel, command string)
	// ignoreKeepAlive leaves keepalive@openssh.com requests unanswered,
	// simulating a black-holed peer.
	ignoreKeepAlive bool
	// blockUntilClosed keeps the session busy until the client closes the
	// channel (or the whole connection), instead of sleeping a fixed amount.
	// onChannelClosed is then called only when that closure really arrived
	// within waitClosedTimeout, so a test can prove the client released the
	// remote channel instead of running out a timer.
	blockUntilClosed bool
	onChannelClosed  func()
}

type scriptedExecServer struct {
	Addr string

	listener  net.Listener
	accepts   int32
	sessions  int32
	keepAlive int32
	stopOnce  sync.Once

	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func startScriptedExecServer(t *testing.T, opts scriptedExecServerOpts) *scriptedExecServer {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate ed25519 host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}

	serverCfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == "testuser" && string(pass) == "testpass" {
				return nil, nil
			}
			return nil, fmt.Errorf("password rejected for %q", c.User())
		},
	}
	serverCfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	s := &scriptedExecServer{
		Addr:     ln.Addr().String(),
		listener: ln,
		conns:    make(map[net.Conn]struct{}),
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			atomic.AddInt32(&s.accepts, 1)
			s.mu.Lock()
			s.conns[conn] = struct{}{}
			s.mu.Unlock()
			go s.handleConn(conn, serverCfg, opts)
		}
	}()
	t.Cleanup(s.stop)
	return s
}

func (s *scriptedExecServer) AcceptCount() int    { return int(atomic.LoadInt32(&s.accepts)) }
func (s *scriptedExecServer) SessionCount() int   { return int(atomic.LoadInt32(&s.sessions)) }
func (s *scriptedExecServer) KeepAliveCount() int { return int(atomic.LoadInt32(&s.keepAlive)) }

func (s *scriptedExecServer) stop() {
	s.stopOnce.Do(func() {
		_ = s.listener.Close()
		s.mu.Lock()
		for conn := range s.conns {
			_ = conn.Close()
		}
		s.mu.Unlock()
	})
}

func (s *scriptedExecServer) handleConn(conn net.Conn, cfg *ssh.ServerConfig, opts scriptedExecServerOpts) {
	connClosed := make(chan struct{})
	defer func() {
		close(connClosed)
		_ = conn.Close()
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
	}()

	sconn, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	defer sconn.Close()

	go s.serveGlobalRequests(reqs, opts)

	for newChannel := range chans {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(ssh.UnknownChannelType, "only session")
			continue
		}
		ch, chReqs, err := newChannel.Accept()
		if err != nil {
			continue
		}
		go s.serveSession(ch, chReqs, connClosed, opts)
	}
}

func (s *scriptedExecServer) serveGlobalRequests(reqs <-chan *ssh.Request, opts scriptedExecServerOpts) {
	for req := range reqs {
		if req.Type == "keepalive@openssh.com" {
			atomic.AddInt32(&s.keepAlive, 1)
			if opts.ignoreKeepAlive {
				// Black hole: leave the request unanswered so the client's
				// per-probe timeout fires.
				continue
			}
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
			continue
		}
		if req.WantReply {
			_ = req.Reply(false, nil)
		}
	}
}

func (s *scriptedExecServer) serveSession(ch ssh.Channel, reqs <-chan *ssh.Request, connClosed <-chan struct{}, opts scriptedExecServerOpts) {
	defer ch.Close()
	for req := range reqs {
		if req.Type != "exec" {
			_ = req.Reply(false, nil)
			continue
		}
		command, ok := parseExecRequest(req.Payload)
		if !ok {
			_ = req.Reply(false, nil)
			continue
		}
		_ = req.Reply(true, nil)
		atomic.AddInt32(&s.sessions, 1)
		if opts.handle != nil {
			opts.handle(ch, command)
		}
		if opts.blockUntilClosed {
			if waitChannelClosed(reqs, connClosed) && opts.onChannelClosed != nil {
				opts.onChannelClosed()
			}
			return
		}
		if opts.handle == nil {
			s.runShellCommand(ch, command)
		}
		return
	}
}

// waitClosedTimeout bounds waitChannelClosed so a production bug that never
// releases the channel fails the assertion instead of hanging the package.
const waitClosedTimeout = 2 * time.Second

// waitChannelClosed blocks until the peer closes the session channel (its
// request channel is closed) or the whole connection goes away. It reports
// whether the closure was observed before waitClosedTimeout.
func waitChannelClosed(reqs <-chan *ssh.Request, connClosed <-chan struct{}) bool {
	drained := make(chan struct{})
	go func() {
		for range reqs {
		}
		close(drained)
	}()
	select {
	case <-drained:
		return true
	case <-connClosed:
		return true
	case <-time.After(waitClosedTimeout):
		return false
	}
}

func (s *scriptedExecServer) runShellCommand(ch ssh.Channel, command string) {
	cmd := shellCommand(command)
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	err := cmd.Run()
	_, _ = ch.Write(stdoutBuf.Bytes())
	_, _ = ch.Stderr().Write(stderrBuf.Bytes())
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}
	_ = sendExitStatus(ch, uint32(exitCode))
}

func parseExecRequest(payload []byte) (string, bool) {
	if len(payload) < 4 {
		return "", false
	}
	cmdLen := int(payload[0])<<24 | int(payload[1])<<16 | int(payload[2])<<8 | int(payload[3])
	if 4+cmdLen > len(payload) {
		return "", false
	}
	return string(payload[4 : 4+cmdLen]), true
}

func sendExitStatus(ch ssh.Channel, code uint32) error {
	_, err := ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{code}))
	return err
}

func execConfig(addr string) *types.ServerConfig {
	return &types.ServerConfig{
		ID:   "test",
		Host: "127.0.0.1",
		Port: portFromAddr(addr),
		User: "testuser",
		Auth: types.AuthConfig{
			Method:            types.AuthPassword,
			EncryptedPassword: "testpass",
		},
	}
}

type execCallResult struct {
	result *types.ExecResult
	err    error
}

// execWithGuard runs fn on a goroutine so a production bug that never aborts a
// blocked session fails the test instead of hanging the whole package.
func execWithGuard(t *testing.T, limit time.Duration, fn func() (*types.ExecResult, error)) (*types.ExecResult, error) {
	t.Helper()
	ch := make(chan execCallResult, 1)
	go func() {
		res, err := fn()
		ch <- execCallResult{result: res, err: err}
	}()
	select {
	case out := <-ch:
		return out.result, out.err
	case <-time.After(limit):
		t.Fatalf("operation did not return within %s", limit)
		return nil, nil
	}
}

// TestExecNoStderrAppend is B2: a transport-level failure (not an
// *ssh.ExitError) must not append the library's own diagnostic text to
// result.Stderr. Stderr must contain only what the remote process wrote.
func TestExecNoStderrAppend(t *testing.T) {
	srv := startScriptedExecServer(t, scriptedExecServerOpts{
		handle: func(ch ssh.Channel, command string) {
			_, _ = ch.Stderr().Write([]byte("remote-err-line\n"))
			// Returning without an exit-status closes the channel and makes
			// session.Run fail with a non-ExitError (ExitMissingError).
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := execWithGuard(t, 3*time.Second, func() (*types.ExecResult, error) {
		return Exec(ctx, execConfig(srv.Addr), "report-error", 2*time.Second)
	})
	if err == nil {
		t.Fatal("expected a transport error when the server closes the channel without an exit status")
	}
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		t.Fatalf("test setup invalid: error is *ssh.ExitError (%v); the no-append contract only covers non-ExitError failures", err)
	}
	if result == nil {
		t.Fatal("result must not be nil")
	}
	if got := strings.TrimSpace(result.Stderr); got != "remote-err-line" {
		t.Fatalf("Stderr = %q, want only the remote stderr %q (library text must not be appended)", result.Stderr, "remote-err-line")
	}
	if strings.Contains(result.Stderr, "[ssh-skill]") {
		t.Fatalf("Stderr = %q contains the appended library diagnostic; the caller receives the error separately", result.Stderr)
	}
}

func assertDiagnosticsCommon(t *testing.T, diag *types.DiagnosticInfo) {
	t.Helper()
	if diag == nil {
		t.Fatal("Diagnostics must be non-nil")
	}
	timings := diag.Timings
	if timings.DialMs < 0 || timings.KexMs < 0 || timings.AuthMs < 0 ||
		timings.SessionMs < 0 || timings.TotalMs < 0 {
		t.Errorf("timings must be non-negative, got %+v", timings)
	}
	if diag.RetryCount < 0 {
		t.Errorf("RetryCount = %d, want >= 0", diag.RetryCount)
	}
}

// assertDiagnosticsSuccess requires positive wall-clock timings. Every caller
// injects a >=20ms delay on the server side, so a zero TotalMs/SessionMs means
// the stage was not measured at all.
func assertDiagnosticsSuccess(t *testing.T, diag *types.DiagnosticInfo) {
	t.Helper()
	assertDiagnosticsCommon(t, diag)
	if diag.Timings.TotalMs <= 0 {
		t.Errorf("Timings.TotalMs = %d, want > 0 (server-side delay makes the duration measurable)", diag.Timings.TotalMs)
	}
	if diag.Timings.SessionMs <= 0 {
		t.Errorf("Timings.SessionMs = %d, want > 0 (server-side delay makes the session stage measurable)", diag.Timings.SessionMs)
	}
}

func assertDiagnosticsFailure(t *testing.T, diag *types.DiagnosticInfo) {
	t.Helper()
	assertDiagnosticsCommon(t, diag)
	if diag.Stage == "" {
		t.Error("Diagnostics.Stage must name the failing stage")
	}
	if diag.ErrorKind == "" {
		t.Error("Diagnostics.ErrorKind must be a typed ErrorKind on failure")
	}
	if diag.Timings.TotalMs < 0 {
		t.Errorf("Timings.TotalMs = %d, want >= 0 on failure", diag.Timings.TotalMs)
	}
}

// TestExecAndTransferDiagnostics is B2: every exec and transfer entry point
// returns a non-nil diagnostic with stage timings on success and with a stage
// plus typed error kind on failure.
func TestExecAndTransferDiagnostics(t *testing.T) {
	// A command that takes long enough for TotalMs/SessionMs to be positive.
	delayedOK := func(ch ssh.Channel, command string) {
		time.Sleep(30 * time.Millisecond)
		_, _ = ch.Write([]byte("diag-ok\n"))
		_ = sendExitStatus(ch, 0)
	}

	t.Run("Exec success", func(t *testing.T) {
		srv := startScriptedExecServer(t, scriptedExecServerOpts{handle: delayedOK})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		result, err := execWithGuard(t, 3*time.Second, func() (*types.ExecResult, error) {
			return Exec(ctx, execConfig(srv.Addr), "ok", 2*time.Second)
		})
		if err != nil {
			t.Fatalf("Exec: %v", err)
		}
		assertDiagnosticsSuccess(t, result.Diagnostics)
	})

	t.Run("Exec failure", func(t *testing.T) {
		srv := startScriptedExecServer(t, scriptedExecServerOpts{
			handle: func(ch ssh.Channel, command string) {
				// Close without exit status: a non-ExitError transport failure.
			},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		result, err := execWithGuard(t, 3*time.Second, func() (*types.ExecResult, error) {
			return Exec(ctx, execConfig(srv.Addr), "fail", 2*time.Second)
		})
		if err == nil {
			t.Fatal("expected Exec to fail")
		}
		assertDiagnosticsFailure(t, result.Diagnostics)
	})

	t.Run("ExecWithOptions success", func(t *testing.T) {
		srv := startScriptedExecServer(t, scriptedExecServerOpts{handle: delayedOK})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		result, err := execWithGuard(t, 3*time.Second, func() (*types.ExecResult, error) {
			return ExecWithOptions(ctx, execConfig(srv.Addr), "ok", ExecOptions{
				Timeout: 2 * time.Second,
				Connect: ConnectOptions{
					ConnectTimeout: 2 * time.Second,
					Retry:          RetryConfig{MaxAttempts: 1},
				},
			})
		})
		if err != nil {
			t.Fatalf("ExecWithOptions: %v", err)
		}
		assertDiagnosticsSuccess(t, result.Diagnostics)
	})

	t.Run("ExecWithOptions failure", func(t *testing.T) {
		srv := startScriptedExecServer(t, scriptedExecServerOpts{
			handle: func(ch ssh.Channel, command string) {},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		result, err := execWithGuard(t, 3*time.Second, func() (*types.ExecResult, error) {
			return ExecWithOptions(ctx, execConfig(srv.Addr), "fail", ExecOptions{
				Timeout: 2 * time.Second,
				Connect: ConnectOptions{
					ConnectTimeout: 2 * time.Second,
					Retry:          RetryConfig{MaxAttempts: 1},
				},
			})
		})
		if err == nil {
			t.Fatal("expected ExecWithOptions to fail")
		}
		assertDiagnosticsFailure(t, result.Diagnostics)
	})

	t.Run("UploadWithOptions success and failure", func(t *testing.T) {
		fs := newMemFS()
		fs.mkdirAll("/transfer")
		// A small write delay makes the transfer/session stage measurable.
		fs.writeDelay = 30 * time.Millisecond
		srv := startSFTPTestServer(t, fs)
		cfg := execConfig(srv.Addr)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		local := writeLocalFile(t, t.TempDir(), "up.bin", []byte("diagnostics-upload"))
		opts := TransferOptions{
			Timeout: 5 * time.Second,
			Connect: ConnectOptions{ConnectTimeout: 2 * time.Second, Retry: RetryConfig{MaxAttempts: 1}},
		}
		res, err := UploadWithOptions(ctx, cfg, local, "/transfer/up.bin", opts, nil)
		if err != nil {
			t.Fatalf("UploadWithOptions success case: %v", err)
		}
		assertDiagnosticsSuccess(t, res.Diagnostics)

		res, err = UploadWithOptions(ctx, cfg, local+"-missing", "/transfer/nope.bin", opts, nil)
		if err == nil {
			t.Fatal("expected UploadWithOptions to fail for a missing local file")
		}
		if res == nil {
			t.Fatal("UploadWithOptions must return a non-nil result on failure so diagnostics can be reported")
		}
		assertDiagnosticsFailure(t, res.Diagnostics)
		if res.Diagnostics.ErrorKind != types.ErrKindConfigInvalid {
			t.Errorf("ErrorKind = %q, want %q", res.Diagnostics.ErrorKind, types.ErrKindConfigInvalid)
		}
	})

	t.Run("DownloadWithOptions success and failure", func(t *testing.T) {
		fs := newMemFS()
		fs.put("/transfer/down.bin", []byte("diagnostics-download"))
		// A small read delay makes the transfer/session stage measurable.
		fs.readDelay = 30 * time.Millisecond
		srv := startSFTPTestServer(t, fs)
		cfg := execConfig(srv.Addr)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		dir := t.TempDir()
		opts := TransferOptions{
			Timeout: 5 * time.Second,
			Connect: ConnectOptions{ConnectTimeout: 2 * time.Second, Retry: RetryConfig{MaxAttempts: 1}},
		}
		res, err := DownloadWithOptions(ctx, cfg, "/transfer/down.bin", filepath.Join(dir, "down.bin"), opts, nil)
		if err != nil {
			t.Fatalf("DownloadWithOptions success case: %v", err)
		}
		assertDiagnosticsSuccess(t, res.Diagnostics)

		res, err = DownloadWithOptions(ctx, cfg, "/transfer/absent.bin", filepath.Join(dir, "absent.bin"), opts, nil)
		if err == nil {
			t.Fatal("expected DownloadWithOptions to fail for a missing remote file")
		}
		if res == nil {
			t.Fatal("DownloadWithOptions must return a non-nil result on failure so diagnostics can be reported")
		}
		assertDiagnosticsFailure(t, res.Diagnostics)
		if res.Diagnostics.ErrorKind != types.ErrKindConfigInvalid {
			t.Errorf("ErrorKind = %q, want %q", res.Diagnostics.ErrorKind, types.ErrKindConfigInvalid)
		}
		assertNoBackslashPaths(t, fs)
	})
}

// TestExecSessionTimeout is B3: the command timeout must bound the whole
// session, abort a remote command that never finishes, and release the
// session/client so the server observes the channel closing.
func TestExecSessionTimeout(t *testing.T) {
	sessionDone := make(chan struct{})
	srv := startScriptedExecServer(t, scriptedExecServerOpts{
		// Keep the session open until the client aborts it: the command never
		// finishes on its own, so only a real channel/connection teardown can
		// close sessionDone.
		blockUntilClosed: true,
		onChannelClosed:  func() { close(sessionDone) },
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	started := time.Now()
	_, err := execWithGuard(t, 2*time.Second, func() (*types.ExecResult, error) {
		return Exec(ctx, execConfig(srv.Addr), "hang", 150*time.Millisecond)
	})
	elapsed := time.Since(started)

	if err == nil {
		t.Fatal("expected a timeout error for a hanging remote command")
	}
	if elapsed < 100*time.Millisecond || elapsed > 600*time.Millisecond {
		t.Fatalf("Exec returned after %s, want the 150ms command timeout to fire within 100..600ms", elapsed)
	}
	if kind, _ := ClassifyError(err); kind != types.ErrKindNetworkTimeout {
		t.Fatalf("ClassifyError(%v) kind = %q, want %q", err, kind, types.ErrKindNetworkTimeout)
	}

	select {
	case <-sessionDone:
	case <-time.After(time.Second):
		t.Fatal("remote session channel was not released after the timeout")
	}
}

// TestExecTimeoutFallbackContract pins the two distinct contracts: Exec treats
// a non-positive timeout as "use the 30s default", while ExecWithOptions treats
// zero as "no extra session timeout" (only the caller's ctx bounds the work).
func TestExecTimeoutFallbackContract(t *testing.T) {
	if got := execTimeout(0); got != DefaultTimeout {
		t.Errorf("execTimeout(0) = %s, want %s", got, DefaultTimeout)
	}
	if got := execTimeout(-time.Second); got != DefaultTimeout {
		t.Errorf("execTimeout(-1s) = %s, want %s", got, DefaultTimeout)
	}
	if got := execTimeout(2 * time.Second); got != 2*time.Second {
		t.Errorf("execTimeout(2s) = %s, want 2s", got)
	}
}

// TestExecTimeoutZero is B3: a zero ExecOptions timeout means "no extra command
// timeout" (the caller's ctx bounds the work). ConnectTimeout must only bound
// connection setup, not the command duration.
func TestExecTimeoutZero(t *testing.T) {
	t.Run("ExecWithOptions Timeout zero ignores ConnectTimeout for the session", func(t *testing.T) {
		srv := startScriptedExecServer(t, scriptedExecServerOpts{
			handle: func(ch ssh.Channel, command string) {
				// 220ms is deliberately longer than ConnectTimeout=100ms: the
				// connection timeout must not bound the command itself.
				time.Sleep(220 * time.Millisecond)
				_, _ = ch.Write([]byte("slow-done\n"))
				_ = sendExitStatus(ch, 0)
			},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		started := time.Now()
		result, err := execWithGuard(t, 3*time.Second, func() (*types.ExecResult, error) {
			return ExecWithOptions(ctx, execConfig(srv.Addr), "slow", ExecOptions{
				Timeout: 0,
				Connect: ConnectOptions{
					ConnectTimeout: 100 * time.Millisecond,
					Retry:          RetryConfig{MaxAttempts: 1},
				},
			})
		})
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("ExecWithOptions with Timeout 0 must not apply ConnectTimeout to the session: %v", err)
		}
		if !strings.Contains(result.Stdout, "slow-done") {
			t.Errorf("Stdout = %q, want slow-done", result.Stdout)
		}
		if result.ExitCode != 0 {
			t.Errorf("ExitCode = %d, want 0", result.ExitCode)
		}
		if elapsed < 200*time.Millisecond {
			t.Fatalf("returned after %s; the remote command takes 220ms, so it was killed by ConnectTimeout=100ms", elapsed)
		}
	})

	t.Run("Exec falls back to the default timeout but the caller ctx still wins", func(t *testing.T) {
		sessionDone := make(chan struct{})
		srv := startScriptedExecServer(t, scriptedExecServerOpts{
			// The command never finishes on its own; only the caller's deadline
			// can tear the channel down and close sessionDone.
			blockUntilClosed: true,
			onChannelClosed:  func() { close(sessionDone) },
		})

		// The command would run far longer than the caller's 120ms deadline.
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()

		started := time.Now()
		_, err := execWithGuard(t, 3*time.Second, func() (*types.ExecResult, error) {
			return Exec(ctx, execConfig(srv.Addr), "slow-forever", 0)
		})
		elapsed := time.Since(started)
		if err == nil {
			t.Fatal("expected the caller ctx deadline to abort the zero-timeout exec")
		}
		if kind, _ := ClassifyError(err); kind != types.ErrKindNetworkTimeout {
			t.Fatalf("ClassifyError(%v) kind = %q, want %q", err, kind, types.ErrKindNetworkTimeout)
		}
		// The key assertion: the caller's ~120ms budget aborts it well before
		// any 30s fallback could fire.
		if elapsed < 80*time.Millisecond || elapsed > time.Second {
			t.Fatalf("Exec with timeout 0 returned after %s, want it bounded by the caller ctx (~120ms), not 30s", elapsed)
		}

		select {
		case <-sessionDone:
		case <-time.After(time.Second):
			t.Fatal("remote session channel was not released when the caller ctx expired")
		}
	})
}

// TestExecAbortsOnKeepAliveWatchdog is B4: the keepalive watchdog must
// interrupt an in-flight blocking session and the exec must surface
// ErrKeepAliveTimeout.
func TestExecAbortsOnKeepAliveWatchdog(t *testing.T) {
	sessionDone := make(chan struct{})
	srv := startScriptedExecServer(t, scriptedExecServerOpts{
		ignoreKeepAlive: true,
		// The command never returns on its own: only the watchdog closing the
		// connection can release the remote channel.
		blockUntilClosed: true,
		onChannelClosed:  func() { close(sessionDone) },
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	started := time.Now()
	_, err := execWithGuard(t, 2*time.Second, func() (*types.ExecResult, error) {
		return ExecWithOptions(ctx, execConfig(srv.Addr), "block", ExecOptions{
			Timeout: 0,
			Connect: ConnectOptions{
				ConnectTimeout: 2 * time.Second,
				Retry:          RetryConfig{MaxAttempts: 1},
				KeepAlive: KeepAliveConfig{
					Interval:    40 * time.Millisecond,
					Timeout:     40 * time.Millisecond,
					MaxFailures: 2,
				},
			},
		})
	})
	elapsed := time.Since(started)

	if err == nil {
		t.Fatal("expected the keepalive watchdog to abort the blocked exec")
	}
	if !errors.Is(err, ErrKeepAliveTimeout) {
		t.Fatalf("Exec error = %v, want errors.Is(err, ErrKeepAliveTimeout)", err)
	}
	if elapsed < 60*time.Millisecond || elapsed > 800*time.Millisecond {
		t.Fatalf("exec aborted after %s, want the watchdog (2 x 40ms) to fire within 60..800ms", elapsed)
	}
	if got := srv.KeepAliveCount(); got < 1 {
		t.Errorf("server saw %d keepalive probes, want >= 1", got)
	}

	select {
	case <-sessionDone:
	case <-time.After(time.Second):
		t.Fatal("session was not released after the keepalive watchdog fired")
	}
}
