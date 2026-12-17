package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"time"

	"ssh-skill/internal/ssh"
	"ssh-skill/internal/types"
)

func prepareRemote(serverID string, out outputOptions) (*App, *types.ServerConfig, error) {
	app, err := Load()
	if err != nil {
		return nil, nil, err
	}
	cfg, err := resolveServer(app, serverID)
	if err != nil {
		err = reportFailure(os.Stdout, fmt.Errorf("server '%s': %w", serverID, err), out)
		return nil, nil, err
	}
	return app, cfg, nil
}

// serverIndex returns the first server with the given ID, or -1 if absent.
func (a *App) serverIndex(id string) int {
	for i := range a.Vault.Servers {
		if a.Vault.Servers[i].ID == id {
			return i
		}
	}
	return -1
}

// resolveServer finds a server by ID, decrypts its password (and the bastion
// password) on a deep copy, and wires the vault's known_hosts into the config.
// The vault objects are never mutated: every command gets its own config, so a
// decrypted password cannot leak back into app.Vault.Servers.
func resolveServer(app *App, serverID string) (*types.ServerConfig, error) {
	i := app.serverIndex(serverID)
	if i < 0 {
		return nil, fmt.Errorf("%w: %s", ssh.ErrServerNotFound, serverID)
	}

	cfg := cloneServerConfig(&app.Vault.Servers[i])

	if err := decryptAuth(app.VaultKey, &cfg.Auth); err != nil {
		return nil, fmt.Errorf("decrypt password: %w", err)
	}
	if cfg.Bastion != nil {
		if err := decryptAuth(app.VaultKey, &cfg.Bastion.Auth); err != nil {
			return nil, fmt.Errorf("decrypt bastion password: %w", err)
		}
	}

	cfg.KnownHostsPath = ssh.ComputeKnownHostsPath(app.VaultPath)
	return cfg, nil
}

// cloneServerConfig copies the mutable parts of a stored server config so the
// caller can rewrite decrypted fields in place without touching the vault.
func cloneServerConfig(src *types.ServerConfig) *types.ServerConfig {
	cfg := *src
	cfg.Tags = append([]string(nil), src.Tags...)
	if src.Bastion != nil {
		bastion := *src.Bastion
		cfg.Bastion = &bastion
	}
	if src.JumpServer != nil {
		jumpServer := *src.JumpServer
		cfg.JumpServer = &jumpServer
	}
	return &cfg
}

// decryptAuth replaces an encrypted password with its plaintext in place. It is
// a no-op unless the method is password and a ciphertext is present.
func decryptAuth(vaultKey []byte, auth *types.AuthConfig) error {
	if auth.Method != types.AuthPassword || auth.EncryptedPassword == "" {
		return nil
	}
	plaintext, err := decryptField(vaultKey, auth.EncryptedPassword)
	if err != nil {
		return err
	}
	auth.EncryptedPassword = plaintext
	return nil
}

// hostPort formats host:port for display and audit records. IPv6 literals are
// bracketed so "::1" never renders as the ambiguous "::1:22".
func hostPort(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// newFlagSet returns a subcommand FlagSet that never exits the process: help
// and parse errors are reported through parseSubcommandFlags, so a mistyped
// command can be unit-tested and can never fall through to a write.
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// usageText renders the usage header, every registered flag and the implicit
// help flag.
func usageText(fs *flag.FlagSet, usage string) string {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "Usage: ssh-skill %s\n\nFlags:\n", usage)
	fs.SetOutput(&buf)
	fs.PrintDefaults()
	fs.SetOutput(io.Discard)
	buf.WriteString("  -h, --help\n    \tshow this help and exit\n")
	return buf.String()
}

// parseSubcommandFlags parses one subcommand's args. help reports that usage
// was printed to stdout, so the caller returns nil without touching the vault,
// the network or the audit log. Unknown flags and leftover positional
// arguments are errors: "vault init --help" and "vault init --typo" must never
// initialize anything.
func parseSubcommandFlags(fs *flag.FlagSet, usage string, args []string) (help bool, err error) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stdout, usageText(fs, usage))
			return true, nil
		}
		return false, fmt.Errorf("%v (see 'ssh-skill %s --help')", err, fs.Name())
	}
	if fs.NArg() > 0 {
		return false, fmt.Errorf("unexpected argument %q (see 'ssh-skill %s --help')", fs.Arg(0), fs.Name())
	}
	return false, nil
}

// outputOptions carries the flags that change how a command reports results.
type outputOptions struct {
	Verbose       bool
	JSON          bool
	dynamicTarget bool
}

// jsonEnvelope is the single JSON object printed by --json. Result holds the
// command-specific payload (exec/test/transfer result struct).
type jsonEnvelope struct {
	OK          bool                  `json:"ok"`
	Error       string                `json:"error,omitempty"`
	ErrorKind   types.ErrorKind       `json:"error_kind,omitempty"`
	Diagnostics *types.DiagnosticInfo `json:"diagnostics,omitempty"`
	Result      interface{}           `json:"result,omitempty"`
}

// writeJSON prints env as one JSON document followed by a newline.
func writeJSON(w io.Writer, env jsonEnvelope) {
	data, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return
	}
	fmt.Fprintf(w, "%s\n", data)
}

// reportResult prints one JSON envelope for a command result and marks a
// failure as already reported.
func reportResult(w io.Writer, result interface{}, diag *types.DiagnosticInfo, err error) error {
	env := jsonEnvelope{OK: err == nil, Result: result}
	if err != nil {
		env.Error = err.Error()
		env.ErrorKind = kindOf(diag, err)
		env.Diagnostics = diag
	}
	writeJSON(w, env)
	return reported(err)
}

// logStageTimings writes the --verbose diagnostics line to stderr, keeping
// stdout reserved for command output and --json documents.
func logStageTimings(w io.Writer, action string, diag *types.DiagnosticInfo) {
	if diag == nil {
		return
	}
	t := diag.Timings
	fmt.Fprintf(w, "[ssh-skill] %s stage=%s dial=%dms kex=%dms auth=%dms session=%dms total=%dms retries=%d error_kind=%s\n",
		action, diag.Stage, t.DialMs, t.KexMs, t.AuthMs, t.SessionMs, t.TotalMs, diag.RetryCount, diag.ErrorKind)
}

// kindOf returns the diagnostic error kind, falling back to classifying err so
// an interrupted-before-diagnostics failure still reports a typed kind.
func kindOf(diag *types.DiagnosticInfo, err error) types.ErrorKind {
	if diag != nil && diag.ErrorKind != "" {
		return diag.ErrorKind
	}
	if err == nil {
		return ""
	}
	kind, _ := ssh.ClassifyError(err)
	return kind
}

// messageOf returns the diagnostic error text, falling back to err itself.
func messageOf(diag *types.DiagnosticInfo, err error) string {
	if diag != nil && diag.ErrorMessage != "" {
		return diag.ErrorMessage
	}
	if err == nil {
		return ""
	}
	return err.Error()
}

func remoteAuditEntry(action string, cfg *types.ServerConfig, serverID string, durationMs int64, diag *types.DiagnosticInfo, err error) *types.AuditEntry {
	entry := &types.AuditEntry{
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
		Action:       action,
		ServerID:     serverID,
		ServerHost:   hostPort(cfg.Host, ssh.EffectivePort(cfg)),
		DurationMs:   durationMs,
		ErrorKind:    kindOf(diag, err),
		ErrorMessage: messageOf(diag, err),
	}
	if diag != nil {
		entry.RetryCount = diag.RetryCount
	}
	return entry
}

// reportFailure handles a failure that happens before any result exists (an
// unknown server id, a vault lookup error). In --json mode it prints a valid
// envelope so consumers always get JSON; otherwise the error is returned
// unmarked for main.go to print once.
func reportFailure(w io.Writer, err error, opts outputOptions) error {
	if err == nil || !opts.JSON {
		return err
	}
	return reportResult(w, nil, nil, err)
}

// reportExec prints a command result in text or JSON form and returns the error
// the caller must propagate. A plain-text failure is returned unmarked so
// main.go prints it exactly once; a --json failure is printed as a structured
// document and marked as reported.
func reportExec(stdout, stderr io.Writer, result *types.ExecResult, execErr error, opts outputOptions) error {
	if opts.JSON {
		return reportResult(stdout, result, result.Diagnostics, execErr)
	}

	if opts.Verbose {
		logStageTimings(stderr, "exec", result.Diagnostics)
	}
	if result.Stdout != "" {
		fmt.Fprint(stdout, result.Stdout)
	}
	if result.Stderr != "" {
		fmt.Fprint(stderr, result.Stderr)
	}
	return execErr
}

// reportTest prints a connection test result in text or JSON form.
func reportTest(stdout, stderr io.Writer, result *types.TestResult, testErr error, opts outputOptions) error {
	if opts.JSON {
		return reportResult(stdout, result, result.Diagnostics, testErr)
	}

	if opts.Verbose {
		logStageTimings(stderr, "test", result.Diagnostics)
	}
	target := fmt.Sprintf("%s (%s@%s)", result.ServerID, result.User, hostPort(result.Host, result.Port))
	if result.Mode == types.ModeJumpServer && !(opts.dynamicTarget && testErr != nil) {
		target = fmt.Sprintf("%s (jumpserver %s@%s -> asset=%s, system_user=%s)", result.ServerID, result.User, hostPort(result.Host, result.Port), result.TargetAsset, result.TargetSystemUser)
	}
	if testErr != nil {
		fmt.Fprintf(stderr, "Connection to %s FAILED: %v\n", target, testErr)
		return reported(testErr)
	}
	fmt.Fprintf(stdout, "Connection to %s OK — %dms\n", target, result.DurationMs)
	return nil
}

// reportTransfer prints a transfer result in text or JSON form. summary is the
// plain-text completion line ("Uploaded 12 bytes to ...").
func reportTransfer(stdout, stderr io.Writer, label, summary string, result *types.FileTransferResult, transferErr error, opts outputOptions) error {
	if opts.JSON {
		return reportResult(stdout, result, result.Diagnostics, transferErr)
	}

	if opts.Verbose {
		logStageTimings(stderr, label, result.Diagnostics)
	}
	if transferErr != nil {
		return transferErr
	}
	fmt.Fprintln(stdout, summary)
	return nil
}

// transferFlags holds the flags shared by upload and download.
type transferFlags struct {
	connectTimeout *int
	timeout        *int
	verbose        *bool
	json           *bool
}

// bindTransferFlags registers the shared transfer flags on fs and returns the
// holder used to build the options after parsing.
func bindTransferFlags(fs *flag.FlagSet) transferFlags {
	return transferFlags{
		connectTimeout: fs.Int("connect-timeout", 30, "Connection timeout in seconds"),
		timeout:        fs.Int("timeout", 0, "Total transfer timeout in seconds (0 = no extra timeout)"),
		verbose:        fs.Bool("verbose", false, "Print stage timings and retries to stderr"),
		json:           fs.Bool("json", false, "Print a single JSON object to stdout"),
	}
}

// options validates the flags and turns them into transfer options. Invalid
// values are rejected before any connection is opened.
func (f transferFlags) options() (ssh.TransferOptions, outputOptions, error) {
	if *f.connectTimeout < 0 {
		return ssh.TransferOptions{}, outputOptions{}, fmt.Errorf("invalid --connect-timeout %d: must be >= 0", *f.connectTimeout)
	}
	if *f.timeout < 0 {
		return ssh.TransferOptions{}, outputOptions{}, fmt.Errorf("invalid --timeout %d: must be >= 0", *f.timeout)
	}

	opts := ssh.TransferOptions{
		Timeout: time.Duration(*f.timeout) * time.Second,
		Connect: ssh.ConnectOptions{
			ConnectTimeout: time.Duration(*f.connectTimeout) * time.Second,
		},
	}
	return opts, outputOptions{Verbose: *f.verbose, JSON: *f.json}, nil
}
