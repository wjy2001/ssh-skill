package ssh

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"syscall"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"ssh-skill/internal/types"
)

// Structured sentinel errors. Callers compare with errors.Is so that wrapping
// at the call site preserves the classification.
var (
	ErrServerNotFound    = errors.New("ssh: server not found in configuration")
	ErrAuthNotConfigured = errors.New("ssh: no valid authentication method configured")
	ErrConnectFailed     = errors.New("ssh: connection failed")

	ErrConnectTimeout   = errors.New("ssh: connect timeout")
	ErrHandshakeTimeout = errors.New("ssh: handshake timeout")
	ErrCommandTimeout   = errors.New("ssh: command timeout")
	ErrTransferTimeout  = errors.New("ssh: transfer timeout")
	ErrTransferStall    = errors.New("ssh: transfer stalled")
	ErrKeepAliveTimeout = errors.New("ssh: keepalive timeout")
	ErrHostKeyMismatch  = errors.New("ssh: host key mismatch")
	ErrAuthFailed       = errors.New("ssh: authentication failed")
	ErrConfigInvalid    = errors.New("ssh: invalid configuration")
	ErrSessionClosed    = errors.New("ssh: session closed before command completed")

	ErrJumpServerPrepare = errors.New("ssh: jumpserver session preparation failed")
	ErrJumpServerProbe   = errors.New("ssh: jumpserver shell probe failed")
)

// sftpFxInvalidFilename is draft-ietf-secsh-filexfer-13 status code 20.
// pkg/sftp v1.13.5 does not export a named constant for it.
const sftpFxInvalidFilename uint32 = 20

// Windows Winsock error codes. Go's syscall package exposes invented Errno
// values for the portable names (ECONNRESET et al.), so a real socket failure
// carries a different numeric code that errors.Is cannot match.
const (
	wsaECONNABORTED syscall.Errno = 10053
	wsaECONNRESET   syscall.Errno = 10054
	wsaETIMEDOUT    syscall.Errno = 10060
	wsaECONNREFUSED syscall.Errno = 10061
	wsaEHOSTUNREACH syscall.Errno = 10065
	wsaENETUNREACH  syscall.Errno = 10051
)

func hasErrno(err error, codes ...syscall.Errno) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	for _, code := range codes {
		if errno == code {
			return true
		}
	}
	return false
}

// sentinelError attaches an additional sentinel to a cause without using
// multiple %w verbs (unsupported by Go 1.18's fmt.Errorf). errors.Is matches
// both the sentinel and anything reachable through cause; errors.As traverses
// cause as usual.
type sentinelError struct {
	sentinel error
	cause    error
	prefix   string
}

func (e *sentinelError) Error() string {
	if e.cause == nil {
		return e.prefix
	}
	return e.prefix + ": " + e.cause.Error()
}

func (e *sentinelError) Unwrap() error { return e.cause }

func (e *sentinelError) Is(target error) bool { return target == e.sentinel }

func wrapSentinel(sentinel, cause error, prefix string) error {
	return &sentinelError{sentinel: sentinel, cause: cause, prefix: prefix}
}

// ClassifyError maps an error to a typed ErrorKind plus whether the failure is
// safe to retry. It is entirely type-driven: no error-string matching.
func ClassifyError(err error) (types.ErrorKind, bool) {
	if err == nil {
		return types.ErrKindUnknown, false
	}

	// Caller-cancelled work must never be retried.
	if errors.Is(err, context.Canceled) {
		return types.ErrKindCanceled, false
	}

	// Host key pinning failures (MITM signals).
	if errors.Is(err, ErrHostKeyMismatch) {
		return types.ErrKindHostKeyMismatch, false
	}
	var keyErr *knownhosts.KeyError
	if errors.As(err, &keyErr) {
		if len(keyErr.Want) > 0 {
			return types.ErrKindHostKeyMismatch, false
		}
		// Unknown host: no pinned key to conflict with.
		return types.ErrKindUnknown, false
	}
	var revoked *knownhosts.RevokedError
	if errors.As(err, &revoked) {
		return types.ErrKindHostKeyMismatch, false
	}

	// Authentication and configuration problems are permanent.
	if errors.Is(err, ErrAuthFailed) || errors.Is(err, ErrAuthNotConfigured) {
		return types.ErrKindAuthFailed, false
	}
	if errors.Is(err, ErrConfigInvalid) || errors.Is(err, ErrServerNotFound) {
		return types.ErrKindConfigInvalid, false
	}

	// SFTP status failures: connection loss is retryable, the rest permanent.
	// Executable/unsupported operations are protocol errors, not config.
	var statusErr *sftp.StatusError
	if errors.As(err, &statusErr) {
		switch statusErr.Code {
		case uint32(sftp.ErrSSHFxConnectionLost), uint32(sftp.ErrSSHFxNoConnection):
			return types.ErrKindNetworkDisconnected, true
		case uint32(sftp.ErrSSHFxBadMessage), uint32(sftp.ErrSSHFxOpUnsupported):
			return types.ErrKindProtocol, false
		case uint32(sftp.ErrSSHFxNoSuchFile),
			uint32(sftp.ErrSSHFxPermissionDenied),
			sftpFxInvalidFilename:
			return types.ErrKindConfigInvalid, false
		}
	}
	if errors.Is(err, sftp.ErrSSHFxConnectionLost) || errors.Is(err, sftp.ErrSSHFxNoConnection) {
		return types.ErrKindNetworkDisconnected, true
	}

	var openErr *ssh.OpenChannelError
	if errors.As(err, &openErr) {
		return types.ErrKindProtocol, false
	}
	if errors.Is(err, ErrSessionClosed) || errors.Is(err, ErrJumpServerPrepare) || errors.Is(err, ErrJumpServerProbe) {
		return types.ErrKindProtocol, false
	}

	// Permanent local filesystem failures. pkg/sftp normalizes remote status
	// codes to bare os.ErrNotExist/os.ErrPermission, and *os.PathError unwraps
	// to the same sentinels, so match both shapes without requiring a wrapper.
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) ||
		errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
		return types.ErrKindConfigInvalid, false
	}

	// A stalled transfer already consumed its attempt's progress budget:
	// retrying it would only repeat the wait.
	if errors.Is(err, ErrTransferStall) {
		return types.ErrKindNetworkTimeout, false
	}

	// Explicit timeout sentinels are retryable.
	if errors.Is(err, ErrConnectTimeout) || errors.Is(err, ErrHandshakeTimeout) ||
		errors.Is(err, ErrCommandTimeout) || errors.Is(err, ErrTransferTimeout) ||
		errors.Is(err, ErrKeepAliveTimeout) {
		return types.ErrKindNetworkTimeout, true
	}

	// A caller-imposed deadline has already consumed the budget: no retry.
	if errors.Is(err, context.DeadlineExceeded) {
		return types.ErrKindNetworkTimeout, false
	}
	if hasErrno(err, wsaETIMEDOUT) {
		return types.ErrKindNetworkTimeout, true
	}

	// Typed network timeouts (covers dial/handshake deadlines).
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return types.ErrKindNetworkTimeout, true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && (dnsErr.IsTimeout || dnsErr.IsTemporary) {
		return types.ErrKindNetworkTimeout, true
	}

	// Refused connections are permanent until the remote listener recovers.
	if errors.Is(err, syscall.ECONNREFUSED) || hasErrno(err, wsaECONNREFUSED) {
		return types.ErrKindNetworkDisconnected, false
	}

	// Reconnectable transport failures.
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ETIMEDOUT) ||
		errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) {
		return types.ErrKindNetworkDisconnected, true
	}
	if hasErrno(err, wsaECONNRESET, wsaECONNABORTED, wsaETIMEDOUT, wsaENETUNREACH, wsaEHOSTUNREACH) {
		return types.ErrKindNetworkDisconnected, true
	}

	return types.ErrKindUnknown, false
}

// IsRetryable reports whether err is a transient failure worth retrying.
func IsRetryable(err error) bool {
	_, retryable := ClassifyError(err)
	return retryable
}
