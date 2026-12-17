package ssh

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"ssh-skill/internal/types"
)

// DefaultJumpServerPort is the default SSH port of the JumpServer KoKo gateway.
const DefaultJumpServerPort = 2222

// EffectivePort returns the SSH port used to connect for cfg. A JumpServer
// config with Port 0 resolves to DefaultJumpServerPort; nil is safe and
// returns 0.
func EffectivePort(cfg *types.ServerConfig) int {
	if cfg == nil {
		return 0
	}
	if cfg.JumpServer != nil && cfg.Port == 0 {
		return DefaultJumpServerPort
	}
	return cfg.Port
}

const (
	jumpServerNonceBytes   = 16
	jumpServerNonceHexLen  = jumpServerNonceBytes * 2
	jumpServerPtyTerm      = "xterm"
	jumpServerPtyRows      = 40
	jumpServerPtyCols      = 120
	jumpServerProbeCommand = ":"
	// jumpServerMaxWrapperLineBytes is a conservative per-line cap for the PTY
	// wrapper. Real PTY canonical input failed near 4096 bytes; 3584 leaves
	// margin for gateway prompt/terminal processing.
	jumpServerMaxWrapperLineBytes = 3584
)

// FormatJumpServerUsername builds the KoKo direct-login SSH username
// "loginUser@systemUser@asset" (or '#'-separated when '@' cannot be used).
func FormatJumpServerUsername(loginUser, systemUser, asset string) (string, error) {
	loginUser = strings.TrimSpace(loginUser)
	systemUser = strings.TrimSpace(systemUser)
	asset = strings.TrimSpace(asset)
	if loginUser == "" || systemUser == "" || asset == "" {
		return "", fmt.Errorf("%w: jumpserver login user, system user and asset must all be non-empty", ErrConfigInvalid)
	}

	delim := ""
	switch {
	case !strings.Contains(loginUser, "@") && !strings.Contains(systemUser, "@") && !strings.Contains(asset, "@"):
		delim = "@"
	case !strings.Contains(loginUser, "#") && !strings.Contains(systemUser, "#") && !strings.Contains(asset, "#"):
		delim = "#"
	default:
		return "", fmt.Errorf("%w: jumpserver login user, system user and asset contain both '@' and '#'", ErrConfigInvalid)
	}
	return loginUser + delim + systemUser + delim + asset, nil
}

// quotePOSIXShell single-quotes s for a POSIX shell.
func quotePOSIXShell(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// newJumpServerNonce returns a random hex nonce that makes the wrapper markers
// effectively collision-free with command output.
func newJumpServerNonce() (string, error) {
	b := make([]byte, jumpServerNonceBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate jumpserver nonce: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func jumpServerMarker(kind, nonce string) string {
	return "__SSH_SKILL_" + kind + "_" + nonce + "__"
}

// jumpServerControlClass names a rejected control byte without echoing the
// surrounding command text.
func jumpServerControlClass(b byte) string {
	switch b {
	case '\t':
		return "TAB (0x09)"
	case '\r':
		return "carriage return (0x0d)"
	case 0x03:
		return "control character ETX (0x03)"
	case 0x04:
		return "control character EOT (0x04)"
	case 0x1b:
		return "control character ESC (0x1b)"
	case 0x7f:
		return "DEL (0x7f)"
	case 0x00:
		return "NUL (0x00)"
	default:
		return fmt.Sprintf("control character (0x%02x)", b)
	}
}

// validateJumpServerCommand rejects control bytes the JumpServer PTY line
// discipline would swallow or rewrite, and checks every physical line of the
// generated wrapper against the conservative PTY input limit. It never dials
// or executes anything; command text is not included in errors.
func validateJumpServerCommand(command string) error {
	for i := 0; i < len(command); i++ {
		b := command[i]
		if b == '\n' {
			continue
		}
		if b < 0x20 || b == 0x7f {
			return fmt.Errorf("%w: jumpserver command contains unsupported %s at byte offset %d", ErrConfigInvalid, jumpServerControlClass(b), i)
		}
	}
	placeholder := strings.Repeat("0", jumpServerNonceHexLen)
	wrapper := buildJumpServerExecWrapper(command, placeholder)
	for i, line := range strings.Split(wrapper, "\n") {
		if len(line) > jumpServerMaxWrapperLineBytes {
			return fmt.Errorf("%w: jumpserver wrapper line %d is %d bytes, exceeds the %d-byte PTY line limit; split the command into shorter commands", ErrConfigInvalid, i+1, len(line), jumpServerMaxWrapperLineBytes)
		}
	}
	return nil
}

// buildJumpServerExecWrapper builds the POSIX shell wrapper sent to a
// JumpServer PTY shell. The temporary stderr file path is prepared first; only
// when that succeeds does it emit BEGIN, run the command in a subshell and
// emit OUT_END/ERR_BEGIN/DONE. If preparation fails it never executes the user
// command and emits PREP_FAIL followed by DONE. Marker literals are split by
// printf so the echoed command line never contains a complete marker.
func buildJumpServerExecWrapper(command, nonce string) string {
	qNonce := quotePOSIXShell(nonce)
	qCommand := quotePOSIXShell(command)
	return "__ssh_skill_err=$(umask 077; mktemp /tmp/ssh-skill.XXXXXX 2>/dev/null || { p=/tmp/ssh-skill-$$.err; (set -C; : >\"$p\") 2>/dev/null && printf '%s\\n' \"$p\"; }); " +
		"if [ -n \"$__ssh_skill_err\" ]; then " +
		"printf '\\n__SSH_SKILL_BEGIN_%s__\\n' " + qNonce + "; " +
		"( eval " + qCommand + " ) 2>\"$__ssh_skill_err\"; " +
		"__ssh_skill_rc=$?; " +
		"printf '\\n__SSH_SKILL_OUT_END_%s__:%s\\n' " + qNonce + " \"$__ssh_skill_rc\"; " +
		"printf '\\n__SSH_SKILL_ERR_BEGIN_%s__\\n' " + qNonce + "; " +
		"cat \"$__ssh_skill_err\"; rm -f \"$__ssh_skill_err\"; " +
		"printf '\\n__SSH_SKILL_DONE_%s__\\n' " + qNonce + "; " +
		"else " +
		"printf '\\n__SSH_SKILL_PREP_FAIL_%s__\\n' " + qNonce + "; " +
		"printf '\\n__SSH_SKILL_DONE_%s__\\n' " + qNonce + "; " +
		"fi"
}

type jumpServerExecResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

func trimOneLeadingNewline(s string) string {
	if strings.HasPrefix(s, "\n") {
		return s[1:]
	}
	return s
}

func trimOneTrailingNewline(s string) string {
	if strings.HasSuffix(s, "\n") {
		return s[:len(s)-1]
	}
	return s
}

type jumpServerParseStatus int

const (
	jumpServerParseInvalid jumpServerParseStatus = iota
	jumpServerParseOK
	jumpServerParsePrepFail
)

// parseJumpServerExecOutput extracts stdout, stderr and the remote exit code
// from raw PTY output. A complete PREP_FAIL marker (prep failure followed by
// DONE) reports jumpServerParsePrepFail; missing DONE or malformed markers
// report jumpServerParseInvalid.
func parseJumpServerExecOutput(raw []byte, nonce string) (jumpServerExecResult, jumpServerParseStatus) {
	var res jumpServerExecResult
	if nonce == "" {
		return res, jumpServerParseInvalid
	}
	s := strings.ReplaceAll(string(raw), "\r\n", "\n")

	prepFail := jumpServerMarker("PREP_FAIL", nonce)
	done := jumpServerMarker("DONE", nonce)
	if prepIdx := strings.Index(s, prepFail); prepIdx >= 0 {
		if doneIdx := strings.Index(s, done); doneIdx > prepIdx {
			return res, jumpServerParsePrepFail
		}
		return res, jumpServerParseInvalid
	}

	begin := jumpServerMarker("BEGIN", nonce)
	outEnd := jumpServerMarker("OUT_END", nonce)
	errBegin := jumpServerMarker("ERR_BEGIN", nonce)

	beginIdx := strings.Index(s, begin)
	if beginIdx < 0 {
		return res, jumpServerParseInvalid
	}
	afterBegin := s[beginIdx+len(begin):]

	outIdx := strings.Index(afterBegin, outEnd)
	if outIdx < 0 {
		return res, jumpServerParseInvalid
	}
	stdout := afterBegin[:outIdx]
	stdout = trimOneLeadingNewline(stdout)
	stdout = trimOneTrailingNewline(stdout)

	afterOut := afterBegin[outIdx+len(outEnd):]
	if !strings.HasPrefix(afterOut, ":") {
		return res, jumpServerParseInvalid
	}
	afterOut = afterOut[1:]
	codeEnd := 0
	for codeEnd < len(afterOut) && afterOut[codeEnd] >= '0' && afterOut[codeEnd] <= '9' {
		codeEnd++
	}
	if codeEnd == 0 {
		return res, jumpServerParseInvalid
	}
	exitCode, err := strconv.Atoi(afterOut[:codeEnd])
	if err != nil {
		return res, jumpServerParseInvalid
	}

	afterCode := afterOut[codeEnd:]
	afterCode = trimOneLeadingNewline(afterCode)

	errIdx := strings.Index(afterCode, errBegin)
	if errIdx < 0 {
		return res, jumpServerParseInvalid
	}
	afterErrBegin := afterCode[errIdx+len(errBegin):]

	doneIdx := strings.Index(afterErrBegin, done)
	if doneIdx < 0 {
		return res, jumpServerParseInvalid
	}
	stderr := afterErrBegin[:doneIdx]
	stderr = trimOneLeadingNewline(stderr)
	stderr = trimOneTrailingNewline(stderr)

	res.Stdout = stdout
	res.Stderr = stderr
	res.ExitCode = exitCode
	return res, jumpServerParseOK
}

type jumpServerReadOutcome struct {
	raw      []byte
	complete bool
	err      error
}

// jumpServerOutputSummary renders only safe metadata about captured PTY
// output (byte count and marker presence) so errors never include remote
// output characters or command echoes.
func jumpServerOutputSummary(raw []byte, nonce string) string {
	s := strings.ReplaceAll(string(raw), "\r\n", "\n")
	hasMarker := func(kind string) bool {
		if nonce == "" {
			return false
		}
		return strings.Contains(s, jumpServerMarker(kind, nonce))
	}
	return fmt.Sprintf("bytes_read=%d markers=begin:%t,out_end:%t,err_begin:%t,done:%t,prep_fail:%t",
		len(raw), hasMarker("BEGIN"), hasMarker("OUT_END"), hasMarker("ERR_BEGIN"), hasMarker("DONE"), hasMarker("PREP_FAIL"))
}

// execJumpServerSession runs command through an interactive PTY shell on the
// JumpServer KoKo gateway and parses the marker-delimited output.
func execJumpServerSession(execCtx, parentCtx context.Context, client *Client, command string, result *types.ExecResult, totalStart time.Time) error {
	sessionStart := time.Now()

	fail := func(err error) error {
		result.DurationMs = time.Since(totalStart).Milliseconds()
		result.Diagnostics.Timings.SessionMs = time.Since(sessionStart).Milliseconds()
		result.Diagnostics.Timings.TotalMs = result.DurationMs
		result.Diagnostics.Stage = "session"
		setDiagnosticError(result.Diagnostics, err)
		return err
	}

	nonce, err := newJumpServerNonce()
	if err != nil {
		return fail(err)
	}

	guard := newSessionGuard(execCtx, client)
	session, err := client.NewSession()
	guard.release()
	if err != nil {
		if cause := guardCause(parentCtx, execCtx, ErrCommandTimeout, "command "+command, client); cause != nil {
			err = cause
		} else {
			err = fmt.Errorf("create session: %w", err)
		}
		return fail(err)
	}
	defer session.Close()

	guard = newSessionGuard(execCtx, client)
	err = session.RequestPty(jumpServerPtyTerm, jumpServerPtyRows, jumpServerPtyCols, ssh.TerminalModes{})
	guard.release()
	if err != nil {
		if cause := guardCause(parentCtx, execCtx, ErrCommandTimeout, "command "+command, client); cause != nil {
			err = cause
		} else {
			err = fmt.Errorf("request pty: %w", err)
		}
		return fail(err)
	}

	stdin, err := session.StdinPipe()
	if err != nil {
		return fail(fmt.Errorf("open stdin: %w", err))
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		return fail(fmt.Errorf("open stdout: %w", err))
	}

	guard = newSessionGuard(execCtx, client)
	err = session.Shell()
	guard.release()
	if err != nil {
		if cause := guardCause(parentCtx, execCtx, ErrCommandTimeout, "command "+command, client); cause != nil {
			err = cause
		} else {
			err = fmt.Errorf("start shell: %w", err)
		}
		return fail(err)
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- session.Wait()
	}()

	readCh := make(chan jumpServerReadOutcome, 1)
	doneMarker := []byte(jumpServerMarker("DONE", nonce))
	go func() {
		var buf bytes.Buffer
		tmp := make([]byte, 4096)
		searchFrom := 0
		for {
			n, readErr := stdout.Read(tmp)
			if n > 0 {
				buf.Write(tmp[:n])
				if idx := bytes.Index(buf.Bytes()[searchFrom:], doneMarker); idx >= 0 {
					readCh <- jumpServerReadOutcome{raw: append([]byte(nil), buf.Bytes()...), complete: true}
					return
				}
				if next := buf.Len() - (len(doneMarker) - 1); next > searchFrom {
					searchFrom = next
				}
			}
			if readErr != nil {
				readCh <- jumpServerReadOutcome{raw: append([]byte(nil), buf.Bytes()...), err: readErr}
				return
			}
		}
	}()

	wrapper := buildJumpServerExecWrapper(command, nonce) + "\n"
	guard = newSessionGuard(execCtx, client)
	_, err = io.WriteString(stdin, wrapper)
	guard.release()
	if err != nil {
		if cause := guardCause(parentCtx, execCtx, ErrCommandTimeout, "command "+command, client); cause != nil {
			err = cause
		} else {
			err = fmt.Errorf("write command: %w", err)
		}
		return fail(err)
	}

	var outcome jumpServerReadOutcome
	var runErr error
	select {
	case outcome = <-readCh:
	case <-execCtx.Done():
		runErr = contextCause(parentCtx, execCtx, ErrCommandTimeout, "command "+command)
		abortExecSession(session, client, waitCh)
	case <-client.Done():
		runErr = client.Err()
		if runErr == nil {
			runErr = fmt.Errorf("%w: connection closed during command", ErrConnectFailed)
		}
		abortExecSession(session, client, waitCh)
	}

	if runErr != nil {
		return fail(runErr)
	}

	if !outcome.complete {
		if clientErr := client.Err(); clientErr != nil {
			return fail(clientErr)
		}
		meta := jumpServerOutputSummary(outcome.raw, nonce)
		if outcome.err != nil && !errors.Is(outcome.err, io.EOF) {
			runErr = fmt.Errorf("read shell output: %w (%s)", outcome.err, meta)
		} else {
			runErr = fmt.Errorf("%w (%s)", ErrSessionClosed, meta)
		}
		return fail(runErr)
	}

	parsed, status := parseJumpServerExecOutput(outcome.raw, nonce)
	switch status {
	case jumpServerParsePrepFail:
		return fail(fmt.Errorf("%w: target shell could not prepare a temporary stderr file; command was not executed", ErrJumpServerPrepare))
	case jumpServerParseOK:
		// continue below
	default:
		return fail(fmt.Errorf("%w (%s)", ErrSessionClosed, jumpServerOutputSummary(outcome.raw, nonce)))
	}

	result.Stdout = parsed.Stdout
	result.Stderr = parsed.Stderr
	result.ExitCode = parsed.ExitCode
	result.DurationMs = time.Since(totalStart).Milliseconds()
	result.Diagnostics.Timings.SessionMs = time.Since(sessionStart).Milliseconds()
	result.Diagnostics.Timings.TotalMs = result.DurationMs
	result.Diagnostics.Stage = "completed"
	clearDiagnosticError(result.Diagnostics)
	return nil
}

// JumpServerTestOptions configures TestJumpServer.
type JumpServerTestOptions struct {
	// Timeout is the total budget for the whole test (connect retries plus
	// shell probe). Zero means no total budget; the probe after connecting is
	// still bounded by ProbeTimeout (default DefaultTimeout).
	Timeout time.Duration
	// ProbeTimeout bounds the shell probe after a successful connection when
	// Timeout is zero (or <= 0). Zero falls back to DefaultTimeout.
	ProbeTimeout time.Duration
	Connect      ConnectOptions
}

// TestJumpServer verifies a JumpServer target by connecting to the gateway and
// running the POSIX no-op probe command through the same PTY marker protocol
// as exec. It returns a non-nil TestResult (carrying Mode/TargetAsset/
// TargetSystemUser) and error.
func TestJumpServer(ctx context.Context, cfg *types.ServerConfig, opts JumpServerTestOptions) (*types.TestResult, error) {
	result := &types.TestResult{
		Mode:        types.ModeJumpServer,
		Diagnostics: &types.DiagnosticInfo{Stage: "connect", ErrorKind: types.ErrKindUnknown},
	}
	if cfg != nil {
		result.ServerID = cfg.ID
		result.Host = cfg.Host
		result.Port = EffectivePort(cfg)
		result.User = cfg.User
		if cfg.JumpServer != nil {
			result.TargetAsset = cfg.JumpServer.Asset
			result.TargetSystemUser = cfg.JumpServer.SystemUser
		}
	}

	totalStart := time.Now()
	fail := func(err error) (*types.TestResult, error) {
		result.OK = false
		result.DurationMs = time.Since(totalStart).Milliseconds()
		result.Diagnostics.Timings.TotalMs = result.DurationMs
		return result, err
	}

	if cfg == nil || cfg.JumpServer == nil {
		err := fmt.Errorf("%w: jumpserver test requires a jumpserver server config", ErrConfigInvalid)
		setDiagnosticError(result.Diagnostics, err)
		return fail(err)
	}

	testCtx := ctx
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		testCtx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	client, connectDiag, err := ConnectWithDiagnostics(testCtx, cfg, opts.Connect)
	if connectDiag != nil {
		result.Diagnostics = connectDiag
	}
	if err != nil {
		result.Diagnostics.Stage = "connect"
		setDiagnosticError(result.Diagnostics, err)
		return fail(err)
	}
	defer client.Close()

	probeCtx := testCtx
	if opts.Timeout <= 0 {
		probeTimeout := opts.ProbeTimeout
		if probeTimeout <= 0 {
			probeTimeout = DefaultTimeout
		}
		var cancel context.CancelFunc
		probeCtx, cancel = context.WithTimeout(testCtx, probeTimeout)
		defer cancel()
	}

	execResult := &types.ExecResult{
		ServerID:    result.ServerID,
		Command:     jumpServerProbeCommand,
		ExitCode:    -1,
		Diagnostics: result.Diagnostics,
	}
	err = execJumpServerSession(probeCtx, ctx, client, jumpServerProbeCommand, execResult, totalStart)
	result.Diagnostics = execResult.Diagnostics
	if err != nil {
		return fail(err)
	}
	if execResult.ExitCode != 0 {
		probeErr := fmt.Errorf("%w: probe command exited with code %d", ErrJumpServerProbe, execResult.ExitCode)
		result.Diagnostics.Stage = "session"
		setDiagnosticError(result.Diagnostics, probeErr)
		return fail(probeErr)
	}

	result.OK = true
	result.DurationMs = time.Since(totalStart).Milliseconds()
	result.Diagnostics.Timings.TotalMs = result.DurationMs
	return result, nil
}
