package ssh

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"ssh-skill/internal/types"
)

type cliRunResult struct {
	stdout   string
	stderr   string
	exitCode int
}

// buildTestCLI compiles the real ssh-skill binary from the module root so the
// integration test exercises real process boundaries, flags and vault files.
func buildTestCLI(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	moduleRoot := filepath.Dir(filepath.Dir(filepath.Dir(file))) // go/
	bin := filepath.Join(t.TempDir(), "ssh-skill")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/ssh-skill")
	cmd.Dir = moduleRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build CLI: %v\n%s", err, out)
	}
	return bin
}

func runTestCLI(t *testing.T, bin, configDir, stdin string, args ...string) cliRunResult {
	t.Helper()
	cmd := exec.Command(bin, args...)
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "SSH_SKILL_CONFIG_DIR=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "SSH_SKILL_CONFIG_DIR="+configDir)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("run %v: %v", args, err)
		}
		code = exitErr.ExitCode()
	}
	return cliRunResult{stdout: stdout.String(), stderr: stderr.String(), exitCode: code}
}

func TestCLIJumpServerPasswordStdinEndToEnd(t *testing.T) {
	const (
		loginUser  = "alice"
		systemUser = "sysuser-placeholder-01"
		asset      = "asset-placeholder-01"
		secret     = "Synthetic-JS-Pass-7f3a"
		badSecret  = "Synthetic-Wrong-Pass-1111"
	)
	var (
		mu       sync.Mutex
		wrappers []string
	)
	srv := startFakeJumpServer(t, fakeJumpServerOpts{
		expectedUser: loginUser + "@" + systemUser + "@" + asset,
		password:     secret,
		respond: func(wrapper string) string {
			mu.Lock()
			wrappers = append(wrappers, wrapper)
			mu.Unlock()
			nonce := extractFakeJumpServerNonce(wrapper)
			switch {
			case strings.Contains(wrapper, "CLI_OK"):
				return fakePTYOutput(nonce, "CLI_OK\n", "cli-err\n", 7)
			case strings.Contains(wrapper, "trigger-leak"):
				// Early session close with sensitive raw PTY output and no markers.
				return "\r\nTOP_SECRET_OUTPUT\r\nAsset not found or no permission\r\n"
			default:
				return fakePTYOutput(nonce, "", "", 0)
			}
		},
	})
	port := portFromAddr(srv.addr)
	configDir := t.TempDir()
	auditPath := filepath.Join(configDir, "audit.log")
	vaultPath := filepath.Join(configDir, "servers.json.age")
	bin := buildTestCLI(t)

	assertNoSecret := func(t *testing.T, label, text string, secrets ...string) {
		t.Helper()
		for _, s := range secrets {
			if strings.Contains(text, s) {
				t.Errorf("%s leaked secret %q: %q", label, s, text)
			}
		}
	}
	assertNoSecretsInFile := func(t *testing.T, path string, secrets ...string) {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		assertNoSecret(t, path, string(raw), secrets...)
	}
	readAuditLines := func(t *testing.T) []types.AuditEntry {
		t.Helper()
		raw, err := os.ReadFile(auditPath)
		if err != nil {
			t.Fatalf("read audit.log: %v", err)
		}
		var entries []types.AuditEntry
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var entry types.AuditEntry
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatalf("invalid audit line %q: %v", line, err)
			}
			entries = append(entries, entry)
		}
		return entries
	}

	res := runTestCLI(t, bin, configDir, "", "vault", "init")
	if res.exitCode != 0 {
		t.Fatalf("vault init exit=%d stdout=%q stderr=%q", res.exitCode, res.stdout, res.stderr)
	}

	// Add via --password-stdin in a fresh process.
	res = runTestCLI(t, bin, configDir, secret+"\n",
		"add", "--id", "js",
		"--host", "127.0.0.1", "--port", strconv.Itoa(port),
		"--user", loginUser, "--auth-type", "password", "--password-stdin",
		"--jumpserver-asset", asset, "--jumpserver-system-user", systemUser,
	)
	if res.exitCode != 0 {
		t.Fatalf("add exit=%d stdout=%q stderr=%q", res.exitCode, res.stdout, res.stderr)
	}
	assertNoSecret(t, "add stdout", res.stdout, secret)
	assertNoSecret(t, "add stderr", res.stderr, secret)
	assertNoSecretsInFile(t, vaultPath, secret)

	// New process: test (JumpServer probe via PTY shell).
	res = runTestCLI(t, bin, configDir, "", "test", "--server", "js", "--timeout", "5")
	if res.exitCode != 0 {
		t.Fatalf("test exit=%d stdout=%q stderr=%q", res.exitCode, res.stdout, res.stderr)
	}
	wantTarget := "js (jumpserver " + loginUser + "@127.0.0.1:" + strconv.Itoa(port) + " -> asset=" + asset + ", system_user=" + systemUser + ")"
	if !strings.Contains(res.stdout, "Connection to "+wantTarget+" OK") {
		t.Errorf("test stdout = %q, want target %q", res.stdout, wantTarget)
	}
	assertNoSecret(t, "test stdout", res.stdout, secret)
	assertNoSecret(t, "test stderr", res.stderr, secret)

	// New process: exec with real stdout/stderr/exit code.
	res = runTestCLI(t, bin, configDir, "",
		"exec", "--server", "js", "--command", "echo CLI_OK; printf cli-err >&2; exit 7",
		"--timeout", "5",
	)
	if res.exitCode != 0 {
		t.Fatalf("exec exit=%d stdout=%q stderr=%q", res.exitCode, res.stdout, res.stderr)
	}
	if res.stdout != "CLI_OK\n" || res.stderr != "cli-err\n" {
		t.Errorf("exec stdout=%q stderr=%q, want CLI_OK/cli-err", res.stdout, res.stderr)
	}
	assertNoSecret(t, "exec stdout", res.stdout, secret)
	assertNoSecret(t, "exec stderr", res.stderr, secret)
	entries := readAuditLines(t)
	if len(entries) < 2 {
		t.Fatalf("audit entries = %d, want test+exec entries", len(entries))
	}
	execEntry := entries[len(entries)-1]
	wantHost := "127.0.0.1:" + strconv.Itoa(port)
	if execEntry.Action != "exec" || execEntry.ServerID != "js" || execEntry.ServerHost != wantHost || execEntry.ExitCode != 7 {
		t.Errorf("exec audit entry = %+v, want exec/js/host/exit 7", execEntry)
	}
	assertNoSecretsInFile(t, auditPath, secret, asset, systemUser)

	// The mock received the formatted username and the synthetic password.
	srv.mu.Lock()
	users := append([]string(nil), srv.users...)
	passwords := append([]string(nil), srv.passwords...)
	srv.mu.Unlock()
	wantUser := loginUser + "@" + systemUser + "@" + asset
	foundUser, foundPass := false, false
	for _, u := range users {
		if u == wantUser {
			foundUser = true
		}
	}
	for _, p := range passwords {
		if p == secret {
			foundPass = true
		}
	}
	if !foundUser || !foundPass {
		t.Fatalf("mock auth users=%v passwordsAccepted=%v, want user %q and synthetic password", users, passwords, wantUser)
	}

	// Early session close/parse failure must never leak raw PTY output into
	// stdout/stderr/JSON/diagnostics/audit.log.
	res = runTestCLI(t, bin, configDir, "", "exec", "--server", "js", "--command", "trigger-leak", "--timeout", "5", "--json")
	if res.exitCode != 1 {
		t.Fatalf("leak exec exit=%d stdout=%q stderr=%q", res.exitCode, res.stdout, res.stderr)
	}
	assertNoSecret(t, "leak exec stdout", res.stdout, "TOP_SECRET_OUTPUT", secret)
	assertNoSecret(t, "leak exec stderr", res.stderr, "TOP_SECRET_OUTPUT", secret)
	var leakEnv struct {
		OK          bool                  `json:"ok"`
		Error       string                `json:"error"`
		ErrorKind   types.ErrorKind       `json:"error_kind"`
		Diagnostics *types.DiagnosticInfo `json:"diagnostics"`
		Result      *types.ExecResult     `json:"result"`
	}
	if err := json.Unmarshal([]byte(res.stdout), &leakEnv); err != nil {
		t.Fatalf("leak exec stdout is not JSON: %v\n%s", err, res.stdout)
	}
	if leakEnv.OK || leakEnv.ErrorKind != types.ErrKindProtocol {
		t.Errorf("leak envelope = %+v, want ok=false protocol_error", leakEnv)
	}
	if !strings.Contains(leakEnv.Error, "bytes_read=") || !strings.Contains(leakEnv.Error, "markers=") {
		t.Errorf("leak error = %q, want safe metadata", leakEnv.Error)
	}
	if leakEnv.Diagnostics == nil || leakEnv.Diagnostics.Stage != "session" || leakEnv.Diagnostics.ErrorKind != types.ErrKindProtocol ||
		!strings.Contains(leakEnv.Diagnostics.ErrorMessage, "bytes_read=") {
		t.Errorf("leak diagnostics = %+v, want stage session, protocol_error and metadata", leakEnv.Diagnostics)
	}
	if leakEnv.Result != nil && (leakEnv.Result.Stdout != "" || leakEnv.Result.Stderr != "") {
		t.Errorf("leak result output = %+v, want empty stdout/stderr", leakEnv.Result)
	}
	assertNoSecretsInFile(t, auditPath, secret, "TOP_SECRET_OUTPUT", asset, systemUser)

	// Wrong password in a new process: test and exec fail auth_failed and the
	// mock receives no shell/PTY request or command wrapper.
	res = runTestCLI(t, bin, configDir, badSecret+"\n",
		"add", "--id", "js-bad",
		"--host", "127.0.0.1", "--port", strconv.Itoa(port),
		"--user", loginUser, "--auth-type", "password", "--password-stdin",
		"--jumpserver-asset", asset, "--jumpserver-system-user", systemUser,
	)
	if res.exitCode != 0 {
		t.Fatalf("add js-bad exit=%d stdout=%q stderr=%q", res.exitCode, res.stdout, res.stderr)
	}
	ptyBefore := atomic.LoadInt32(&srv.ptyReqs)
	shellBefore := atomic.LoadInt32(&srv.shellReqs)
	mu.Lock()
	wrappersBefore := len(wrappers)
	mu.Unlock()

	res = runTestCLI(t, bin, configDir, "", "test", "--server", "js-bad", "--timeout", "5", "--json")
	if res.exitCode != 1 {
		t.Fatalf("bad test exit=%d stdout=%q stderr=%q", res.exitCode, res.stdout, res.stderr)
	}
	assertNoSecret(t, "bad test stdout", res.stdout, badSecret, secret)
	assertNoSecret(t, "bad test stderr", res.stderr, badSecret, secret)
	var badTestEnv struct {
		OK        bool            `json:"ok"`
		ErrorKind types.ErrorKind `json:"error_kind"`
	}
	if err := json.Unmarshal([]byte(res.stdout), &badTestEnv); err != nil {
		t.Fatalf("bad test stdout is not JSON: %v\n%s", err, res.stdout)
	}
	if badTestEnv.OK || badTestEnv.ErrorKind != types.ErrKindAuthFailed {
		t.Errorf("bad test envelope = %+v, want ok=false auth_failed", badTestEnv)
	}

	res = runTestCLI(t, bin, configDir, "", "exec", "--server", "js-bad", "--command", "echo SHOULD_NOT_RUN", "--timeout", "5", "--json")
	if res.exitCode != 1 {
		t.Fatalf("bad exec exit=%d stdout=%q stderr=%q", res.exitCode, res.stdout, res.stderr)
	}
	assertNoSecret(t, "bad exec stdout", res.stdout, badSecret, secret)
	assertNoSecret(t, "bad exec stderr", res.stderr, badSecret, secret)
	var badExecEnv struct {
		OK        bool            `json:"ok"`
		ErrorKind types.ErrorKind `json:"error_kind"`
	}
	if err := json.Unmarshal([]byte(res.stdout), &badExecEnv); err != nil {
		t.Fatalf("bad exec stdout is not JSON: %v\n%s", err, res.stdout)
	}
	if badExecEnv.OK || badExecEnv.ErrorKind != types.ErrKindAuthFailed {
		t.Errorf("bad exec envelope = %+v, want ok=false auth_failed", badExecEnv)
	}
	if got := atomic.LoadInt32(&srv.ptyReqs); got != ptyBefore {
		t.Errorf("pty requests after bad auth = %d, want %d", got, ptyBefore)
	}
	if got := atomic.LoadInt32(&srv.shellReqs); got != shellBefore {
		t.Errorf("shell requests after bad auth = %d, want %d", got, shellBefore)
	}
	mu.Lock()
	wrappersAfter := len(wrappers)
	mu.Unlock()
	if wrappersAfter != wrappersBefore {
		t.Errorf("command wrappers after bad auth = %d, want %d (no command sent)", wrappersAfter, wrappersBefore)
	}
	assertNoSecretsInFile(t, auditPath, secret, badSecret, asset, systemUser)
	assertNoSecretsInFile(t, vaultPath, secret, badSecret)

	// Legacy --password flag still works.
	res = runTestCLI(t, bin, configDir, "",
		"add", "--id", "js-old",
		"--host", "127.0.0.1", "--port", strconv.Itoa(port),
		"--user", loginUser, "--auth-type", "password", "--password", secret,
		"--jumpserver-asset", asset, "--jumpserver-system-user", systemUser,
	)
	if res.exitCode != 0 {
		t.Fatalf("add js-old exit=%d stdout=%q stderr=%q", res.exitCode, res.stdout, res.stderr)
	}
	res = runTestCLI(t, bin, configDir, "", "test", "--server", "js-old", "--timeout", "5")
	if res.exitCode != 0 {
		t.Fatalf("test js-old exit=%d stdout=%q stderr=%q", res.exitCode, res.stdout, res.stderr)
	}
	wantOldTarget := "js-old (jumpserver " + loginUser + "@127.0.0.1:" + strconv.Itoa(port) + " -> asset=" + asset + ", system_user=" + systemUser + ")"
	if !strings.Contains(res.stdout, "Connection to "+wantOldTarget+" OK") {
		t.Errorf("js-old test stdout = %q, want OK for target %q", res.stdout, wantOldTarget)
	}
	assertNoSecret(t, "js-old test stdout", res.stdout, secret)
	assertNoSecret(t, "js-old test stderr", res.stderr, secret)
	assertNoSecretsInFile(t, auditPath, secret, badSecret, asset, systemUser)
	assertNoSecretsInFile(t, vaultPath, secret, badSecret)

	// Sanity: audit.log contains only gateway host and expires no target fields.
	if raw, err := os.ReadFile(auditPath); err == nil {
		if strings.Contains(string(raw), `"target_asset"`) || strings.Contains(string(raw), `"target_system_user"`) {
			t.Errorf("audit.log unexpectedly includes target display fields: %s", raw)
		}
	}
}
