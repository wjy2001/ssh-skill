package cli

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"ssh-skill/internal/ssh"
	"ssh-skill/internal/types"
	"ssh-skill/internal/vault"
)

// withTempConfigDir points SSH_SKILL_CONFIG_DIR at a fresh temp dir for the
// duration of the test, so cli.Load() reads/writes an isolated vault.
func withTempConfigDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SSH_SKILL_CONFIG_DIR", dir)
	return dir
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	fn()
	_ = w.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	return buf.String()
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, _ := os.Pipe()
	os.Stderr = w
	defer func() { os.Stderr = orig }()

	fn()
	_ = w.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	return buf.String()
}

func TestCmdAddPasswordServer(t *testing.T) {
	withTempConfigDir(t)

	err := cmdAdd([]string{
		"--id", "prod",
		"--name", "Production",
		"--host", "10.0.0.1",
		"--port", "2222",
		"--user", "deploy",
		"--auth-type", "password",
		"--password", "s3cret",
	})
	if err != nil {
		t.Fatalf("cmdAdd: %v", err)
	}

	// Verify the vault file exists and is non-empty.
	dir := os.Getenv("SSH_SKILL_CONFIG_DIR")
	vaultPath := filepath.Join(dir, "servers.json.age")
	info, err := os.Stat(vaultPath)
	if err != nil {
		t.Fatalf("stat vault: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("vault file is empty; Save() did not write encrypted payload")
	}

	// Verify vault file is NOT plaintext JSON (must be encrypted bytes).
	raw, err := os.ReadFile(vaultPath)
	if err != nil {
		t.Fatalf("read vault: %v", err)
	}
	if strings.Contains(string(raw), "s3cret") {
		t.Fatal("plaintext password leaked into vault file on disk")
	}
}

func TestCmdAddDuplicateIDRejected(t *testing.T) {
	withTempConfigDir(t)

	args := []string{"--id", "dup", "--host", "10.0.0.1", "--auth-type", "agent"}
	if err := cmdAdd(args); err != nil {
		t.Fatalf("first add: %v", err)
	}
	err := cmdAdd(args)
	if err == nil {
		t.Fatal("expected error for duplicate id, got nil")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Errorf("duplicate error message: %v", err)
	}
}

func TestCmdAddMissingRequiredFlags(t *testing.T) {
	withTempConfigDir(t)
	// Missing --host and --auth-type.
	err := cmdAdd([]string{"--id", "x"})
	if err == nil {
		t.Fatal("expected error for missing required flags, got nil")
	}
}

func TestCmdListEmptyAndPopulated(t *testing.T) {
	withTempConfigDir(t)

	// Empty vault: should print "No servers configured."
	out := captureStdout(t, func() {
		_ = cmdList(nil)
	})
	if !strings.Contains(out, "No servers configured") {
		t.Errorf("empty list output: %q", out)
	}

	// Add one server and verify list shows it.
	_ = cmdAdd([]string{
		"--id", "prod", "--name", "Production",
		"--host", "10.0.0.1", "--auth-type", "agent",
	})
	out = captureStdout(t, func() {
		_ = cmdList(nil)
	})
	if !strings.Contains(out, "prod") {
		t.Errorf("populated list missing id 'prod': %q", out)
	}
	if !strings.Contains(out, "10.0.0.1") {
		t.Errorf("populated list missing host: %q", out)
	}
}

func TestCmdRemove(t *testing.T) {
	withTempConfigDir(t)

	_ = cmdAdd([]string{"--id", "del-me", "--host", "10.0.0.1", "--auth-type", "agent"})

	err := cmdRemove([]string{"--id", "del-me"})
	if err != nil {
		t.Fatalf("cmdRemove: %v", err)
	}

	// Removing again should fail.
	err = cmdRemove([]string{"--id", "del-me"})
	if err == nil {
		t.Fatal("expected error when removing non-existent server, got nil")
	}
}

func TestCmdExecServerNotFound(t *testing.T) {
	withTempConfigDir(t)

	// No servers added; exec must report server not found, NOT nil-panic
	// while building the audit entry (regression: previously ssh.Exec returned
	// nil result and cli/exec.go accessed result.ServerID).
	err := cmdExec([]string{"--server", "ghost", "--command", "uptime"})
	if err == nil {
		t.Fatal("expected error for non-existent server, got nil")
	}
	if !strings.Contains(err.Error(), "ghost") {
		t.Errorf("error should mention server id 'ghost': %v", err)
	}
}

func TestCmdExecMissingFlags(t *testing.T) {
	withTempConfigDir(t)
	err := cmdExec([]string{"--server", "x"}) // missing --command
	if err == nil {
		t.Fatal("expected error for missing --command flag")
	}
}

func TestCmdVaultInit(t *testing.T) {
	dir := withTempConfigDir(t)

	out := captureStdout(t, func() {
		_ = cmdVault([]string{"init"})
	})
	if !strings.Contains(out, "Vault initialized") {
		t.Errorf("vault init output: %q", out)
	}

	// Verify key file and vault file created on disk.
	keyPath := filepath.Join(dir, ".vault-key")
	vaultPath := filepath.Join(dir, "servers.json.age")
	if _, err := os.Stat(keyPath); err != nil {
		t.Errorf("key file not created: %v", err)
	}
	if _, err := os.Stat(vaultPath); err != nil {
		t.Errorf("vault file not created: %v", err)
	}
}

// TestVaultInitUpdatesLegacyWrittenFiles exercises init with a version 1 vault
// produced by the current encryptor and written with os.WriteFile, as in the
// historical implementation. It checks that init preserves the key and servers;
// it does not independently establish compatibility with historical ciphertext.
func TestVaultInitUpdatesLegacyWrittenFiles(t *testing.T) {
	dir := withTempConfigDir(t)
	key, err := vault.GenerateRandomKey()
	if err != nil {
		t.Fatalf("GenerateRandomKey: %v", err)
	}
	keyPath := filepath.Join(dir, ".vault-key")
	if err := os.WriteFile(keyPath, key, 0600); err != nil {
		t.Fatalf("write legacy key: %v", err)
	}
	legacy := &types.Vault{
		Version: 1,
		Servers: []types.ServerConfig{{
			ID: "legacy", Name: "Legacy", Host: "10.0.0.1", Port: 22, User: "root",
			Auth: types.AuthConfig{Method: types.AuthPassword},
		}},
	}
	plaintext, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy vault: %v", err)
	}
	encrypted, err := vault.Encrypt(plaintext, key)
	if err != nil {
		t.Fatalf("encrypt legacy vault: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "servers.json.age"), encrypted, 0600); err != nil {
		t.Fatalf("write legacy vault: %v", err)
	}

	if err := Run([]string{"ssh-skill", "vault", "init"}); err != nil {
		t.Fatalf("vault init over legacy files: %v", err)
	}
	gotKey, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read key after init: %v", err)
	}
	if !bytes.Equal(gotKey, key) {
		t.Fatal("vault init rotated a pre-existing key")
	}
	app, err := Load()
	if err != nil {
		t.Fatalf("load after init: %v", err)
	}
	if len(app.Vault.Servers) != 1 || app.Vault.Servers[0].ID != "legacy" {
		t.Fatalf("legacy servers not preserved: %+v", app.Vault.Servers)
	}
}

// ===========================================================================
// U3 CLI/diagnostics tests: server resolution, flags, --verbose/--json output,
// single-shot stderr reporting, audit records and IPv6 formatting.
// ===========================================================================

// captureBoth captures stdout and stderr around fn.
func captureBoth(t *testing.T, fn func()) (stdout, stderr string) {
	t.Helper()
	stderr = captureStderr(t, func() {
		stdout = captureStdout(t, fn)
	})
	return stdout, stderr
}

// closedPort returns a localhost port that is guaranteed to refuse connections,
// so commands exercise the real dial path without an SSH server.
func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return port
}

// storeServer persists a password-authenticated server entry so the commands
// under test can load it through Load().
func storeServer(t *testing.T, id, host string, port int, user string) {
	t.Helper()
	app, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	encrypted, err := encryptField(app.VaultKey, "testpass")
	if err != nil {
		t.Fatalf("encrypt password: %v", err)
	}
	app.Vault.Servers = append(app.Vault.Servers, types.ServerConfig{
		ID:   id,
		Host: host,
		Port: port,
		User: user,
		Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: encrypted},
	})
	if err := app.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
}

// readAuditEntries parses every JSONL audit record written so far.
func readAuditEntries(t *testing.T) []types.AuditEntry {
	t.Helper()
	app, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	raw, err := os.ReadFile(app.AuditLog.Path())
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	var entries []types.AuditEntry
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry types.AuditEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("audit line %q is not JSON: %v", line, err)
		}
		entries = append(entries, entry)
	}
	return entries
}

func TestResolveServerClonesAndDecryptsBastion(t *testing.T) {
	withTempConfigDir(t)

	app, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	password, err := encryptField(app.VaultKey, "topsecret")
	if err != nil {
		t.Fatalf("encrypt password: %v", err)
	}
	bastionPassword, err := encryptField(app.VaultKey, "jumpsecret")
	if err != nil {
		t.Fatalf("encrypt bastion password: %v", err)
	}
	app.Vault.Servers = append(app.Vault.Servers, types.ServerConfig{
		ID:   "prod",
		Host: "10.0.0.1",
		Port: 2222,
		User: "deploy",
		Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: password},
		Tags: []string{"prod"},
		Bastion: &types.BastionConfig{
			Host: "10.0.0.9",
			Port: 22,
			User: "jump",
			Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: bastionPassword},
		},
	})

	cfg, err := resolveServer(app, "prod")
	if err != nil {
		t.Fatalf("resolveServer: %v", err)
	}

	if cfg.Auth.EncryptedPassword != "topsecret" {
		t.Errorf("server password = %q, want the decrypted value", cfg.Auth.EncryptedPassword)
	}
	if cfg.Bastion == nil || cfg.Bastion.Auth.EncryptedPassword != "jumpsecret" {
		t.Errorf("bastion password = %+v, want the decrypted value", cfg.Bastion)
	}
	if want := ssh.ComputeKnownHostsPath(app.VaultPath); cfg.KnownHostsPath != want {
		t.Errorf("KnownHostsPath = %q, want %q", cfg.KnownHostsPath, want)
	}

	// The in-memory vault must stay encrypted and unshared with the caller.
	stored := app.Vault.Servers[0]
	if stored.Auth.EncryptedPassword != password {
		t.Errorf("vault password was mutated: %q", stored.Auth.EncryptedPassword)
	}
	if stored.Bastion.Auth.EncryptedPassword != bastionPassword {
		t.Errorf("vault bastion password was mutated: %q", stored.Bastion.Auth.EncryptedPassword)
	}
	if stored.Bastion == cfg.Bastion {
		t.Error("bastion pointer is shared with the vault; a caller write would corrupt app.Vault")
	}
	cfg.Tags[0] = "mutated"
	if stored.Tags[0] != "prod" {
		t.Errorf("vault tags were mutated through the returned config: %v", stored.Tags)
	}
}

func TestResolveServerUnknownID(t *testing.T) {
	withTempConfigDir(t)

	app, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, err := resolveServer(app, "ghost"); err == nil {
		t.Fatal("expected an error for an unknown server id")
	}
}

func TestHostPortBracketsIPv6(t *testing.T) {
	if got := hostPort("::1", 2222); got != "[::1]:2222" {
		t.Errorf("hostPort(::1) = %q, want [::1]:2222", got)
	}
	if got := hostPort("10.0.0.1", 22); got != "10.0.0.1:22" {
		t.Errorf("hostPort(10.0.0.1) = %q, want 10.0.0.1:22", got)
	}

	withTempConfigDir(t)
	out := captureStdout(t, func() {
		if err := cmdAdd([]string{"--id", "v6", "--host", "::1", "--auth-type", "agent"}); err != nil {
			t.Errorf("cmdAdd: %v", err)
		}
	})
	if !strings.Contains(out, "[::1]:22") {
		t.Errorf("add output = %q, want the IPv6 host bracketed", out)
	}
}

func TestCmdExecInvalidFlags(t *testing.T) {
	withTempConfigDir(t)

	cases := [][]string{
		{"--server", "web", "--command", "uptime", "--timeout", "-1"},
		{"--server", "web", "--command", "uptime", "--connect-timeout", "-1"},
	}
	for _, args := range cases {
		if err := cmdExec(args); err == nil {
			t.Errorf("cmdExec(%v) = nil error, want a validation error", args)
		}
	}
}

func TestCmdTestInvalidFlags(t *testing.T) {
	withTempConfigDir(t)

	cases := [][]string{
		{"--server", "web", "--timeout", "-1"},
		{"--server", "web", "--connect-timeout", "-1"},
	}
	for _, args := range cases {
		if err := cmdTest(args); err == nil {
			t.Errorf("cmdTest(%v) = nil error, want a validation error", args)
		}
	}
}

func TestTransferInvalidFlags(t *testing.T) {
	withTempConfigDir(t)

	cases := []struct {
		name string
		args []string
	}{
		{"negative timeout", []string{"--timeout", "-1"}},
		{"negative connect timeout", []string{"--connect-timeout", "-1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := append([]string{"--server", "web", "--local", "src.bin", "--remote", "/tmp/src.bin"}, tc.args...)
			if err := cmdUpload(up); err == nil {
				t.Errorf("cmdUpload(%v) = nil error, want a validation error", up)
			}
			down := append([]string{"--server", "web", "--remote", "/tmp/src.bin", "--local", "dst.bin"}, tc.args...)
			if err := cmdDownload(down); err == nil {
				t.Errorf("cmdDownload(%v) = nil error, want a validation error", down)
			}
		})
	}
}

// jsonExecEnvelope mirrors the --json document for exec.
type jsonExecEnvelope struct {
	OK          bool                  `json:"ok"`
	Error       string                `json:"error"`
	ErrorKind   string                `json:"error_kind"`
	Diagnostics *types.DiagnosticInfo `json:"diagnostics"`
	Result      *types.ExecResult     `json:"result"`
}

func TestCmdExecJSONFailureIsStructuredAndSilent(t *testing.T) {
	withTempConfigDir(t)
	port := closedPort(t)
	storeServer(t, "web", "127.0.0.1", port, "deploy")

	var cmdErr error
	stdout, stderr := captureBoth(t, func() {
		cmdErr = cmdExec([]string{"--server", "web", "--command", "uptime", "--json", "--connect-timeout", "2"})
	})

	if cmdErr == nil {
		t.Fatal("expected the refused connection to fail")
	}
	if !IsReported(cmdErr) {
		t.Error("a --json failure is already printed as JSON; the error must be marked as reported")
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want empty (no unstructured text next to the JSON document)", stderr)
	}

	var env jsonExecEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("stdout is not a single JSON document: %v\n%s", err, stdout)
	}
	if env.OK {
		t.Error("ok = true for a failed exec")
	}
	if env.Error == "" {
		t.Error("error is empty for a failed exec")
	}
	if env.ErrorKind == "" {
		t.Error("error_kind is empty for a failed exec")
	}
	if env.Result == nil || env.Result.ServerID != "web" || env.Result.Command != "uptime" {
		t.Errorf("result = %+v, want the exec identity fields", env.Result)
	}
}

func TestCmdExecPlainFailureIsNotPrintedTwice(t *testing.T) {
	withTempConfigDir(t)
	port := closedPort(t)
	storeServer(t, "web", "127.0.0.1", port, "deploy")

	var cmdErr error
	_, stderr := captureBoth(t, func() {
		cmdErr = cmdExec([]string{"--server", "web", "--command", "uptime", "--connect-timeout", "2"})
	})

	if cmdErr == nil {
		t.Fatal("expected the refused connection to fail")
	}
	if IsReported(cmdErr) {
		t.Error("plain text exec failures must be left for main.go to print exactly once")
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want empty here; main.go prints the error once", stderr)
	}
}

func TestCmdExecJSONUnknownServerIsJSON(t *testing.T) {
	withTempConfigDir(t)

	var cmdErr error
	stdout, stderr := captureBoth(t, func() {
		cmdErr = cmdExec([]string{"--server", "ghost", "--command", "uptime", "--json"})
	})

	if cmdErr == nil {
		t.Fatal("expected an error for an unknown server")
	}
	if !IsReported(cmdErr) {
		t.Error("a --json failure must be marked as reported")
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want empty in --json mode", stderr)
	}

	var env struct {
		OK        bool   `json:"ok"`
		Error     string `json:"error"`
		ErrorKind string `json:"error_kind"`
	}
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("stdout is not a single JSON document: %v\n%s", err, stdout)
	}
	if env.OK || !strings.Contains(env.Error, "ghost") {
		t.Errorf("envelope = %+v, want ok=false and the unknown server id", env)
	}
	if env.ErrorKind != string(types.ErrKindConfigInvalid) {
		t.Errorf("error_kind = %q, want %q", env.ErrorKind, types.ErrKindConfigInvalid)
	}
}

func TestCmdExecVerboseWritesTimingsToStderr(t *testing.T) {
	withTempConfigDir(t)
	port := closedPort(t)
	storeServer(t, "web", "127.0.0.1", port, "deploy")

	var cmdErr error
	stdout, stderr := captureBoth(t, func() {
		cmdErr = cmdExec([]string{"--server", "web", "--command", "uptime", "--verbose", "--connect-timeout", "2"})
	})

	if cmdErr == nil {
		t.Fatal("expected the refused connection to fail")
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty; diagnostics must never pollute command stdout", stdout)
	}
	for _, want := range []string{"[ssh-skill] exec", "stage=", "dial=", "total=", "retries=", "error_kind="} {
		if !strings.Contains(stderr, want) {
			t.Errorf("verbose stderr = %q, want it to contain %q", stderr, want)
		}
	}
	if strings.Count(stderr, "[ssh-skill]") != 1 {
		t.Errorf("verbose stderr = %q, want exactly one diagnostics line", stderr)
	}
}

func TestCmdTestFailurePrintedOnce(t *testing.T) {
	withTempConfigDir(t)
	port := closedPort(t)
	storeServer(t, "db", "127.0.0.1", port, "deploy")

	var cmdErr error
	stdout, stderr := captureBoth(t, func() {
		cmdErr = cmdTest([]string{"--server", "db", "--connect-timeout", "2", "--verbose"})
	})

	if cmdErr == nil {
		t.Fatal("expected the refused connection to fail")
	}
	if !IsReported(cmdErr) {
		t.Error("cmdTest already printed the FAILED line; the error must be marked as reported")
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty on failure", stdout)
	}
	if got := strings.Count(stderr, "FAILED"); got != 1 {
		t.Errorf("stderr contains %d FAILED lines, want exactly 1:\n%s", got, stderr)
	}
	if !strings.Contains(stderr, "deploy@127.0.0.1:") {
		t.Errorf("stderr = %q, want the user@host:port target", stderr)
	}
}

func TestCmdTestJSONFailureIsStructuredAndSilent(t *testing.T) {
	withTempConfigDir(t)
	port := closedPort(t)
	storeServer(t, "db", "127.0.0.1", port, "deploy")

	var cmdErr error
	stdout, stderr := captureBoth(t, func() {
		cmdErr = cmdTest([]string{"--server", "db", "--json", "--connect-timeout", "2"})
	})

	if cmdErr == nil {
		t.Fatal("expected the refused connection to fail")
	}
	if !IsReported(cmdErr) {
		t.Error("a --json failure must be marked as reported")
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want the FAILED line suppressed in --json mode", stderr)
	}

	var env struct {
		OK        bool              `json:"ok"`
		Error     string            `json:"error"`
		ErrorKind string            `json:"error_kind"`
		Result    *types.TestResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("stdout is not a single JSON document: %v\n%s", err, stdout)
	}
	if env.OK || env.Error == "" || env.ErrorKind == "" {
		t.Errorf("envelope = %+v, want ok=false with an error and kind", env)
	}
	if env.Result == nil || env.Result.ServerID != "db" || env.Result.Port != port {
		t.Errorf("result = %+v, want the tested server", env.Result)
	}
}

func TestAuditEntriesCoverAllCommands(t *testing.T) {
	withTempConfigDir(t)
	port := closedPort(t)
	storeServer(t, "web", "127.0.0.1", port, "deploy")

	local := filepath.Join(t.TempDir(), "payload.txt")
	if err := os.WriteFile(local, []byte("payload"), 0o600); err != nil {
		t.Fatalf("write local file: %v", err)
	}

	captureBoth(t, func() {
		_ = cmdExec([]string{"--server", "web", "--command", "uptime", "--json", "--connect-timeout", "2"})
		_ = cmdTest([]string{"--server", "web", "--json", "--connect-timeout", "2"})
		_ = cmdUpload([]string{"--server", "web", "--local", local, "--remote", "/tmp/payload.txt", "--json", "--connect-timeout", "2"})
		_ = cmdDownload([]string{"--server", "web", "--remote", "/tmp/payload.txt", "--local", filepath.Join(t.TempDir(), "payload.txt"), "--json", "--connect-timeout", "2"})
	})

	byAction := map[string]types.AuditEntry{}
	for _, entry := range readAuditEntries(t) {
		byAction[entry.Action] = entry
	}

	wantHost := hostPort("127.0.0.1", port)
	for _, action := range []string{"exec", "test", "upload", "download"} {
		entry, ok := byAction[action]
		if !ok {
			t.Fatalf("no audit entry for action %q (got %v)", action, byAction)
		}
		if entry.ServerID != "web" {
			t.Errorf("%s audit server_id = %q, want web", action, entry.ServerID)
		}
		if entry.ServerHost != wantHost {
			t.Errorf("%s audit server_host = %q, want %q", action, entry.ServerHost, wantHost)
		}
		if entry.ErrorKind == "" {
			t.Errorf("%s audit error_kind is empty for a failed operation", action)
		}
		if entry.Timestamp == "" {
			t.Errorf("%s audit timestamp is empty", action)
		}
	}

	if got := byAction["exec"].Command; got != "uptime" {
		t.Errorf("exec audit command = %q, want uptime", got)
	}
	if got := byAction["exec"].RetryCount; got != 0 {
		t.Errorf("exec audit retry_count = %d, want 0 (a refused connection is not retried)", got)
	}
	if got := byAction["upload"].Path; got != "/tmp/payload.txt" {
		t.Errorf("upload audit path = %q, want /tmp/payload.txt", got)
	}
	if got := byAction["download"].Path; got != "/tmp/payload.txt" {
		t.Errorf("download audit path = %q, want /tmp/payload.txt", got)
	}
}

func TestReportExecSuccessJSONAndVerbose(t *testing.T) {
	result := &types.ExecResult{
		ServerID:   "web",
		Command:    "uptime",
		Stdout:     "up 3 days\n",
		ExitCode:   0,
		DurationMs: 12,
		Diagnostics: &types.DiagnosticInfo{
			Stage:   "completed",
			Timings: types.StageTimings{DialMs: 1, KexMs: 2, AuthMs: 3, SessionMs: 4, TotalMs: 12},
		},
	}

	var stdout, stderr bytes.Buffer
	if err := reportExec(&stdout, &stderr, result, nil, outputOptions{JSON: true}); err != nil {
		t.Fatalf("reportExec JSON: %v", err)
	}
	var env struct {
		OK     bool              `json:"ok"`
		Result *types.ExecResult `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout.String())
	}
	if !env.OK {
		t.Error("ok = false for a successful exec")
	}
	if env.Result == nil || env.Result.Stdout != "up 3 days\n" {
		t.Errorf("result = %+v, want the captured stdout", env.Result)
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want empty in --json mode", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if err := reportExec(&stdout, &stderr, result, nil, outputOptions{Verbose: true}); err != nil {
		t.Fatalf("reportExec verbose: %v", err)
	}
	if stdout.String() != "up 3 days\n" {
		t.Errorf("stdout = %q, want only the remote output", stdout.String())
	}
	for _, want := range []string{"stage=completed", "dial=1ms", "session=4ms", "total=12ms", "retries=0"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("verbose stderr = %q, want it to contain %q", stderr.String(), want)
		}
	}
}

func TestReportTestSuccessTextWithIPv6(t *testing.T) {
	result := &types.TestResult{ServerID: "v6", Host: "::1", Port: 2222, User: "deploy", OK: true, DurationMs: 9}

	var stdout, stderr bytes.Buffer
	if err := reportTest(&stdout, &stderr, result, nil, outputOptions{}); err != nil {
		t.Fatalf("reportTest: %v", err)
	}
	if !strings.Contains(stdout.String(), "deploy@[::1]:2222") {
		t.Errorf("stdout = %q, want the bracketed IPv6 target", stdout.String())
	}
	if !strings.Contains(stdout.String(), "OK — 9ms") {
		t.Errorf("stdout = %q, want the OK line with the duration", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want empty on success", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if err := reportTest(&stdout, &stderr, result, nil, outputOptions{JSON: true}); err != nil {
		t.Fatalf("reportTest JSON: %v", err)
	}
	var env struct {
		OK     bool              `json:"ok"`
		Result *types.TestResult `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout.String())
	}
	if !env.OK || env.Result == nil || env.Result.Host != "::1" || env.Result.Port != 2222 {
		t.Errorf("envelope = %+v, want the successful IPv6 test result", env)
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want empty in --json mode", stderr.String())
	}
}

func TestReportTransferJSONSuccessAndFailure(t *testing.T) {
	ok := &types.FileTransferResult{
		ServerID:   "web",
		Path:       "/tmp/payload.txt",
		SizeBytes:  7,
		DurationMs: 5,
		Diagnostics: &types.DiagnosticInfo{
			Stage:   "completed",
			Timings: types.StageTimings{SessionMs: 4, TotalMs: 5},
		},
	}

	var stdout, stderr bytes.Buffer
	if err := reportTransfer(&stdout, &stderr, "upload", "Uploaded 7 bytes to web:/tmp/payload.txt (5ms)", ok, nil, outputOptions{}); err != nil {
		t.Fatalf("reportTransfer text: %v", err)
	}
	if !strings.Contains(stdout.String(), "Uploaded 7 bytes to web:/tmp/payload.txt (5ms)") {
		t.Errorf("stdout = %q, want the completion line", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if err := reportTransfer(&stdout, &stderr, "upload", "unused", ok, nil, outputOptions{JSON: true}); err != nil {
		t.Fatalf("reportTransfer JSON: %v", err)
	}
	var env struct {
		OK     bool                      `json:"ok"`
		Result *types.FileTransferResult `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout.String())
	}
	if !env.OK || env.Result == nil || env.Result.SizeBytes != 7 {
		t.Errorf("envelope = %+v, want a successful transfer result", env)
	}

	failure := &types.FileTransferResult{
		ServerID:    "web",
		Path:        "/tmp/payload.txt",
		Diagnostics: &types.DiagnosticInfo{Stage: "transfer", ErrorKind: types.ErrKindNetworkDisconnected, ErrorMessage: "boom", RetryCount: 2},
	}
	stdout.Reset()
	stderr.Reset()
	transferErr := os.ErrDeadlineExceeded
	gotErr := reportTransfer(&stdout, &stderr, "download", "unused", failure, transferErr, outputOptions{JSON: true})
	if gotErr == nil || !IsReported(gotErr) {
		t.Errorf("reportTransfer JSON failure = %v, want a reported error", gotErr)
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want empty in --json mode", stderr.String())
	}
	var failEnv struct {
		OK        bool                      `json:"ok"`
		Error     string                    `json:"error"`
		ErrorKind string                    `json:"error_kind"`
		Diag      *types.DiagnosticInfo     `json:"diagnostics"`
		Result    *types.FileTransferResult `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &failEnv); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout.String())
	}
	if failEnv.OK || failEnv.Error == "" {
		t.Errorf("envelope = %+v, want a failure with an error message", failEnv)
	}
	if failEnv.ErrorKind != string(types.ErrKindNetworkDisconnected) {
		t.Errorf("error_kind = %q, want %q", failEnv.ErrorKind, types.ErrKindNetworkDisconnected)
	}
	if failEnv.Diag == nil || failEnv.Diag.RetryCount != 2 {
		t.Errorf("diagnostics = %+v, want the transfer retry count", failEnv.Diag)
	}

	// Verbose text mode reports timings but still returns the error for main.go.
	stdout.Reset()
	stderr.Reset()
	gotErr = reportTransfer(&stdout, &stderr, "download", "unused", ok, nil, outputOptions{Verbose: true})
	if gotErr != nil {
		t.Fatalf("reportTransfer verbose success: %v", gotErr)
	}
	if !strings.Contains(stderr.String(), "[ssh-skill] download") || !strings.Contains(stderr.String(), "total=5ms") {
		t.Errorf("verbose stderr = %q, want the download timings line", stderr.String())
	}
}

// ===========================================================================
// U4 CLI flag-parsing tests: -h/--help is always a read-only dry run, and an
// unknown flag or stray positional argument never reaches the command body.
// Regression: "vault init --help" used to run the real initialization.
// ===========================================================================

// fileState is a vault file's raw bytes plus mtime, so a test can prove a
// command neither rewrote nor touched it.
type fileState struct {
	data []byte
	mod  time.Time
}

func snapshotFile(t *testing.T, path string) fileState {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return fileState{data: data, mod: info.ModTime()}
}

func assertUnchanged(t *testing.T, path string, want fileState) {
	t.Helper()
	got := snapshotFile(t, path)
	if !bytes.Equal(got.data, want.data) {
		t.Errorf("%s content changed (%d bytes -> %d bytes)", path, len(want.data), len(got.data))
	}
	if !got.mod.Equal(want.mod) {
		t.Errorf("%s mtime changed: %v -> %v", path, want.mod, got.mod)
	}
}

// assertDirEmpty proves a command did not create the config dir, the vault key,
// the vault file or the audit log.
func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}
	if len(entries) == 0 {
		return
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	t.Errorf("command touched the config dir, found: %s", strings.Join(names, ", "))
}

// seedVaultWithMixedAuth stores a password server, a key server and a
// bastion-backed server, covering every field an idempotent init must keep.
func seedVaultWithMixedAuth(t *testing.T) []types.ServerConfig {
	t.Helper()
	app, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	password, err := encryptField(app.VaultKey, "s3cret-pass")
	if err != nil {
		t.Fatalf("encrypt password: %v", err)
	}
	bastionPassword, err := encryptField(app.VaultKey, "jump-pass")
	if err != nil {
		t.Fatalf("encrypt bastion password: %v", err)
	}
	servers := []types.ServerConfig{
		{
			ID: "pw", Name: "Password host", Host: "10.0.0.1", Port: 22, User: "deploy",
			Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: password},
			Tags: []string{"prod", "web"},
		},
		{
			ID: "keyed", Name: "Key host", Host: "10.0.0.2", Port: 2222, User: "ops",
			Auth: types.AuthConfig{Method: types.AuthKey, PrivateKeyPath: "~/.ssh/id_ed25519"},
		},
		{
			ID: "jumped", Name: "Via bastion", Host: "10.0.0.3", Port: 22, User: "app",
			Auth: types.AuthConfig{Method: types.AuthAgent},
			Bastion: &types.BastionConfig{
				Host: "10.0.0.9", Port: 2200, User: "jump",
				Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: bastionPassword},
			},
		},
	}
	app.Vault.Servers = servers
	if err := app.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	return servers
}

func TestVaultInitHelpLeavesExistingVaultUntouched(t *testing.T) {
	dir := withTempConfigDir(t)
	seedVaultWithMixedAuth(t)

	vaultPath := filepath.Join(dir, "servers.json.age")
	keyPath := filepath.Join(dir, ".vault-key")
	// A fixed past mtime makes a rewrite visible even on coarse filesystems.
	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, path := range []string{vaultPath, keyPath} {
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatalf("chtimes %s: %v", path, err)
		}
	}
	wantVault := snapshotFile(t, vaultPath)
	wantKey := snapshotFile(t, keyPath)

	cases := [][]string{
		{"init", "--help"},
		{"init", "-h"},
		{"--help"},
		{"-h"},
		{"help"},
	}
	for _, args := range cases {
		args := args
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			out := captureStdout(t, func() {
				if err := cmdVault(args); err != nil {
					t.Fatalf("cmdVault(%v) = %v, want nil so the process exits 0", args, err)
				}
			})
			if !strings.Contains(out, "Usage: ssh-skill vault") {
				t.Errorf("help output = %q, want a usage line", out)
			}
			assertUnchanged(t, vaultPath, wantVault)
			assertUnchanged(t, keyPath, wantKey)
		})
	}
}

func TestRunVaultInitHelpCreatesNothing(t *testing.T) {
	dir := withTempConfigDir(t)

	out := captureStdout(t, func() {
		if err := Run([]string{"ssh-skill", "vault", "init", "--help"}); err != nil {
			t.Fatalf("Run(vault init --help) = %v, want nil so the process exits 0", err)
		}
	})
	if !strings.Contains(out, "Usage: ssh-skill vault init") {
		t.Errorf("help output = %q, want the init usage line", out)
	}
	assertDirEmpty(t, dir)
}

func TestVaultInitIdempotentPreservesEncryptedFields(t *testing.T) {
	dir := withTempConfigDir(t)
	wantServers := seedVaultWithMixedAuth(t)
	keyPath := filepath.Join(dir, ".vault-key")
	wantKey := snapshotFile(t, keyPath)

	out := captureStdout(t, func() {
		if err := cmdVault([]string{"init"}); err != nil {
			t.Fatalf("repeated vault init: %v", err)
		}
	})
	if !strings.Contains(out, "Servers:          3") {
		t.Errorf("init output = %q, want it to report the three kept servers", out)
	}

	if got := snapshotFile(t, keyPath); !bytes.Equal(got.data, wantKey.data) {
		t.Fatal("vault init rotated the vault key; an idempotent init must reuse it")
	}

	app, err := Load()
	if err != nil {
		t.Fatalf("reload after idempotent init: %v", err)
	}
	if !reflect.DeepEqual(app.Vault.Servers, wantServers) {
		t.Fatalf("servers changed by an idempotent init:\n got %+v\nwant %+v", app.Vault.Servers, wantServers)
	}

	plain, err := decryptField(app.VaultKey, app.Vault.Servers[0].Auth.EncryptedPassword)
	if err != nil {
		t.Fatalf("decrypt stored password: %v", err)
	}
	if plain != "s3cret-pass" {
		t.Errorf("stored password = %q, want s3cret-pass", plain)
	}
	plain, err = decryptField(app.VaultKey, app.Vault.Servers[2].Bastion.Auth.EncryptedPassword)
	if err != nil {
		t.Fatalf("decrypt stored bastion password: %v", err)
	}
	if plain != "jump-pass" {
		t.Errorf("stored bastion password = %q, want jump-pass", plain)
	}
}

func TestVaultInitRejectsUnknownArguments(t *testing.T) {
	freshDir := withTempConfigDir(t)
	for _, args := range [][]string{
		{"init", "--bogus"},
		{"init", "-x"},
		{"init", "extra"},
		{"--bogus"},
	} {
		if err := cmdVault(args); err == nil {
			t.Errorf("cmdVault(%v) = nil, want an error", args)
		}
	}
	assertDirEmpty(t, freshDir)

	dir := withTempConfigDir(t)
	seedVaultWithMixedAuth(t)
	vaultPath := filepath.Join(dir, "servers.json.age")
	wantVault := snapshotFile(t, vaultPath)
	for _, args := range [][]string{
		{"init", "--bogus"},
		{"init", "extra"},
	} {
		if err := cmdVault(args); err == nil {
			t.Errorf("cmdVault(%v) = nil, want an error", args)
		}
		assertUnchanged(t, vaultPath, wantVault)
	}
}

func TestSubcommandHelpAndUnknownFlagsDoNotExecute(t *testing.T) {
	cases := []struct {
		name string
		run  func([]string) error
	}{
		{"list", cmdList},
		{"add", cmdAdd},
		{"remove", cmdRemove},
		{"exec", cmdExec},
		{"upload", cmdUpload},
		{"download", cmdDownload},
		{"test", cmdTest},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name+" help", func(t *testing.T) {
			dir := withTempConfigDir(t)
			out := captureStdout(t, func() {
				if err := tc.run([]string{"--help"}); err != nil {
					t.Fatalf("%s --help = %v, want nil so the process exits 0", tc.name, err)
				}
			})
			if !strings.Contains(out, "Usage: ssh-skill "+tc.name) {
				t.Errorf("%s --help output = %q, want a usage line", tc.name, out)
			}
			if !strings.Contains(out, "--help") {
				t.Errorf("%s --help output = %q, want the help flag listed", tc.name, out)
			}
			assertDirEmpty(t, dir)
		})
		t.Run(tc.name+" unknown flag", func(t *testing.T) {
			dir := withTempConfigDir(t)
			if err := tc.run([]string{"--bogus"}); err == nil {
				t.Fatalf("%s --bogus = nil, want an error", tc.name)
			}
			assertDirEmpty(t, dir)
		})
		t.Run(tc.name+" stray argument", func(t *testing.T) {
			dir := withTempConfigDir(t)
			if err := tc.run([]string{"stray"}); err == nil {
				t.Fatalf("%s stray = nil, want an error", tc.name)
			}
			assertDirEmpty(t, dir)
		})
	}
}
