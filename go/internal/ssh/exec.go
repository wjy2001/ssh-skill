package ssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/crypto/ssh"

	"ssh-skill/internal/types"
)

// ExecOptions customizes a command execution.
type ExecOptions struct {
	// Timeout bounds the whole Connect + Session pipeline. Zero or negative
	// means "no extra timeout": only the caller's ctx can cancel the work.
	Timeout time.Duration
	// Connect configures dial/handshake/keepalive/retry behaviour.
	Connect ConnectOptions
}

// Exec runs a command on the remote server described by cfg and returns the
// result. The cfg.Auth field MUST already contain decrypted credentials —
// password decryption is the caller's responsibility (cli layer). This avoids
// a double lookup against the raw (still-encrypted) vault.
//
// A timeout <= 0 falls back to DefaultTimeout. Callers that want no session
// timeout (only the caller's ctx bounds the work) use ExecWithOptions with
// Timeout 0.
func Exec(ctx context.Context, cfg *types.ServerConfig, command string, timeout time.Duration) (*types.ExecResult, error) {
	return ExecWithOptions(ctx, cfg, command, ExecOptions{Timeout: execTimeout(timeout)})
}

// execTimeout preserves the historical Exec contract: a non-positive timeout
// falls back to DefaultTimeout instead of silently meaning "no timeout".
func execTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return DefaultTimeout
	}
	return timeout
}

// ExecWithOptions runs command with explicit options. It always returns a
// non-nil result with non-nil diagnostics, including on connect/session
// failures, so callers can report the failing stage.
//
// ExitCode handling: a non-zero remote exit produces *ssh.ExitError from
// session.Wait(); we surface its ExitStatus() and still return the captured
// stdout/stderr with a nil error. Other errors (connection, session creation,
// keepalive watchdog, timeout) leave ExitCode at -1 and are returned via err.
func ExecWithOptions(ctx context.Context, cfg *types.ServerConfig, command string, opts ExecOptions) (*types.ExecResult, error) {
	serverID := ""
	if cfg != nil {
		serverID = cfg.ID
	}
	result := &types.ExecResult{
		ServerID:    serverID,
		Command:     command,
		ExitCode:    -1,
		Diagnostics: &types.DiagnosticInfo{Stage: "connect", ErrorKind: types.ErrKindUnknown},
	}

	totalStart := time.Now()

	if cfg != nil && cfg.JumpServer != nil {
		if err := validateJumpServerCommand(command); err != nil {
			result.DurationMs = time.Since(totalStart).Milliseconds()
			result.Diagnostics.Stage = "session"
			setDiagnosticError(result.Diagnostics, err)
			result.Diagnostics.Timings.TotalMs = result.DurationMs
			return result, err
		}
	}

	execCtx := ctx
	if opts.Timeout > 0 {
		timeoutCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
		execCtx = timeoutCtx
	}

	client, connectDiag, err := ConnectWithDiagnostics(execCtx, cfg, opts.Connect)
	if connectDiag != nil {
		result.Diagnostics = connectDiag
	}
	if err != nil {
		result.DurationMs = time.Since(totalStart).Milliseconds()
		result.Diagnostics.Stage = "connect"
		setDiagnosticError(result.Diagnostics, err)
		result.Diagnostics.Timings.TotalMs = result.DurationMs
		return result, err
	}
	defer client.Close()

	if cfg.JumpServer != nil {
		err := execJumpServerSession(execCtx, ctx, client, command, result, totalStart)
		return result, err
	}

	sessionStart := time.Now()
	guard := newSessionGuard(execCtx, client)
	session, err := client.NewSession()
	guard.release()
	if err != nil {
		if cause := guardCause(ctx, execCtx, ErrCommandTimeout, "command "+command, client); cause != nil {
			err = cause
		} else {
			err = fmt.Errorf("create session: %w", err)
		}
		result.DurationMs = time.Since(totalStart).Milliseconds()
		result.Diagnostics.Stage = "session"
		setDiagnosticError(result.Diagnostics, err)
		result.Diagnostics.Timings.SessionMs = time.Since(sessionStart).Milliseconds()
		result.Diagnostics.Timings.TotalMs = result.DurationMs
		return result, err
	}
	defer session.Close()

	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr

	guard = newSessionGuard(execCtx, client)
	err = session.Start(command)
	guard.release()
	if err != nil {
		if cause := guardCause(ctx, execCtx, ErrCommandTimeout, "command "+command, client); cause != nil {
			err = cause
		} else {
			err = fmt.Errorf("start command: %w", err)
		}
		result.DurationMs = time.Since(totalStart).Milliseconds()
		result.Diagnostics.Stage = "session"
		setDiagnosticError(result.Diagnostics, err)
		result.Diagnostics.Timings.SessionMs = time.Since(sessionStart).Milliseconds()
		result.Diagnostics.Timings.TotalMs = result.DurationMs
		return result, err
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- session.Wait()
	}()

	var runErr error
	select {
	case runErr = <-waitCh:
	case <-execCtx.Done():
		runErr = contextCause(ctx, execCtx, ErrCommandTimeout, "command "+command)
		abortExecSession(session, client, waitCh)
	case <-client.Done():
		// The keepalive watchdog (or a transport failure) tore the
		// connection down while the command was running.
		runErr = client.Err()
		if runErr == nil {
			runErr = fmt.Errorf("%w: connection closed during command", ErrConnectFailed)
		}
		abortExecSession(session, client, waitCh)
	}

	// Only remote output belongs in Stdout/Stderr. The returned error already
	// carries the library-side detail, so never append "[ssh-skill]" here.
	result.Stdout = stdout.String()
	result.Stderr = stderr.String()
	result.DurationMs = time.Since(totalStart).Milliseconds()
	result.Diagnostics.Timings.SessionMs = time.Since(sessionStart).Milliseconds()
	result.Diagnostics.Timings.TotalMs = result.DurationMs

	// Non-zero remote exit: surface the real exit code and do not treat it as
	// a Go-side error — the caller inspects ExitCode.
	var exitErr *ssh.ExitError
	if errors.As(runErr, &exitErr) {
		result.ExitCode = exitErr.ExitStatus()
		result.Diagnostics.Stage = "completed"
		clearDiagnosticError(result.Diagnostics)
		return result, nil
	}

	if runErr != nil {
		result.Diagnostics.Stage = "session"
		setDiagnosticError(result.Diagnostics, runErr)
		return result, runErr
	}

	// Clean success.
	result.ExitCode = 0
	result.Diagnostics.Stage = "completed"
	clearDiagnosticError(result.Diagnostics)
	return result, nil
}

// contextCause distinguishes a caller-ctx cancellation from an internal
// stage timeout so diagnostics and retry policy stay accurate.
func contextCause(parent, scoped context.Context, timeoutErr error, action string) error {
	if err := parent.Err(); err != nil {
		return err
	}
	if errors.Is(scoped.Err(), context.DeadlineExceeded) {
		return wrapSentinel(timeoutErr, scoped.Err(), action)
	}
	if err := scoped.Err(); err != nil {
		return err
	}
	return context.Canceled
}

// guardCause reports why a guarded setup step was interrupted: the caller
// ctx, the stage timeout, or the connection teardown. nil means the step
// failed on its own.
func guardCause(parent, scoped context.Context, timeoutErr error, action string, client *Client) error {
	if parent.Err() != nil || scoped.Err() != nil {
		return contextCause(parent, scoped, timeoutErr, action)
	}
	return client.Err()
}

// sessionGuard closes the client as soon as the command budget expires or the
// connection is torn down, so blocking setup calls (client.NewSession,
// session.Start, sftp.NewClient) cannot outlive the deadline.
type sessionGuard struct {
	stop chan struct{}
	done chan struct{}
}

func newSessionGuard(ctx context.Context, client *Client) *sessionGuard {
	g := &sessionGuard{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(g.done)
		select {
		case <-g.stop:
		case <-ctx.Done():
			_ = client.Close()
		case <-client.Done():
			_ = client.Close()
		}
	}()
	return g
}

// release stops the guard and waits for it to return, so a later ctx expiry
// cannot tear the connection down behind the caller's back.
func (g *sessionGuard) release() {
	close(g.stop)
	<-g.done
}

// abortExecSession releases a session whose command is still running.
// client.Close() unblocks the pending session.Wait().
func abortExecSession(session *ssh.Session, client *Client, waitCh <-chan error) {
	_ = session.Signal(ssh.SIGKILL)
	_ = client.Close()
	_ = session.Close()
	<-waitCh
}

func setDiagnosticError(diag *types.DiagnosticInfo, err error) {
	if diag == nil {
		return
	}
	kind, _ := ClassifyError(err)
	if kind == "" {
		kind = types.ErrKindUnknown
	}
	diag.ErrorKind = kind
	diag.ErrorMessage = err.Error()
}

func clearDiagnosticError(diag *types.DiagnosticInfo) {
	if diag == nil {
		return
	}
	diag.ErrorKind = ""
	diag.ErrorMessage = ""
}
