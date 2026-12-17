package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"ssh-skill/internal/ssh"
	"ssh-skill/internal/types"
)

// withTempConfigDir points SSH_SKILL_CONFIG_DIR at a fresh temp dir for the
// duration of the test, so cli.Load() reads/writes an isolated vault.
func withTempConfigDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SSH_SKILL_CONFIG_DIR", dir)
	return dir
}

// withStdin replaces os.Stdin with a regular file containing content so tests
// exercise the non-TTY stdin paths deterministically.
func withStdin(t *testing.T, content string, fn func()) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdin-*")
	if err != nil {
		t.Fatalf("create stdin file: %v", err)
	}
	if _, err := f.WriteString(content); err != nil {
		t.Fatalf("write stdin file: %v", err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatalf("seek stdin file: %v", err)
	}
	orig := os.Stdin
	os.Stdin = f
	defer func() {
		os.Stdin = orig
		_ = f.Close()
	}()
	fn()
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

func TestCmdAddPasswordStdin(t *testing.T) {
	t.Run("reads one line and strips CRLF", func(t *testing.T) {
		dir := withTempConfigDir(t)
		const secret = "Synthetic-Stdin-Pass-1"
		var addErr error
		var out string
		withStdin(t, secret+"\r\n", func() {
			out = captureStdout(t, func() {
				addErr = cmdAdd([]string{
					"--id", "prod", "--host", "example.com",
					"--auth-type", "password", "--password-stdin",
				})
			})
		})
		if addErr != nil {
			t.Fatalf("cmdAdd: %v", addErr)
		}
		if strings.Contains(out, secret) {
			t.Errorf("stdout leaked password: %q", out)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "servers.json.age"))
		if err != nil {
			t.Fatalf("read vault: %v", err)
		}
		if strings.Contains(string(raw), secret) {
			t.Fatal("plaintext password leaked into vault file on disk")
		}
		app, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if len(app.Vault.Servers) != 1 {
			t.Fatalf("servers = %d, want 1", len(app.Vault.Servers))
		}
		plain, err := decryptField(app.VaultKey, app.Vault.Servers[0].Auth.EncryptedPassword)
		if err != nil || plain != secret {
			t.Fatalf("decrypted password = %q, err=%v, want synthetic secret", plain, err)
		}
	})

	t.Run("conflicts with --password without writing vault", func(t *testing.T) {
		dir := withTempConfigDir(t)
		var addErr error
		withStdin(t, "stdin-secret\n", func() {
			addErr = cmdAdd([]string{
				"--id", "prod", "--host", "example.com",
				"--auth-type", "password",
				"--password", "flag-secret", "--password-stdin",
			})
		})
		if addErr == nil || !strings.Contains(addErr.Error(), "cannot be used together") {
			t.Fatalf("cmdAdd error = %v, want conflict error", addErr)
		}
		if strings.Contains(addErr.Error(), "stdin-secret") || strings.Contains(addErr.Error(), "flag-secret") {
			t.Errorf("error leaked password: %v", addErr)
		}
		assertDirEmpty(t, dir)
	})

	t.Run("rejects non-password auth type without writing vault", func(t *testing.T) {
		dir := withTempConfigDir(t)
		var addErr error
		withStdin(t, "stdin-secret\n", func() {
			addErr = cmdAdd([]string{
				"--id", "prod", "--host", "example.com",
				"--auth-type", "agent", "--password-stdin",
			})
		})
		if addErr == nil || !strings.Contains(addErr.Error(), "only be used with --auth-type password") {
			t.Fatalf("cmdAdd error = %v, want auth-type error", addErr)
		}
		assertDirEmpty(t, dir)
	})

	t.Run("rejects empty input without writing vault", func(t *testing.T) {
		for _, input := range []string{"", "\n", "\r\n"} {
			dir := withTempConfigDir(t)
			var addErr error
			withStdin(t, input, func() {
				addErr = cmdAdd([]string{
					"--id", "prod", "--host", "example.com",
					"--auth-type", "password", "--password-stdin",
				})
			})
			if addErr == nil || !strings.Contains(addErr.Error(), "input is empty") {
				t.Fatalf("cmdAdd(%q) error = %v, want empty input error", input, addErr)
			}
			assertDirEmpty(t, dir)
		}
	})

	t.Run("non-TTY password auth without password keeps old error", func(t *testing.T) {
		withTempConfigDir(t)
		var addErr error
		withStdin(t, "", func() {
			addErr = cmdAdd([]string{
				"--id", "prod", "--host", "example.com",
				"--auth-type", "password",
			})
		})
		if addErr == nil || addErr.Error() != "--password is required for auth-type=password" {
			t.Fatalf("cmdAdd error = %v, want old password required error", addErr)
		}
	})
}

func TestCmdListJumpServerDisplay(t *testing.T) {
	t.Run("no JumpServer entry keeps exact legacy format", func(t *testing.T) {
		withTempConfigDir(t)
		if err := cmdAdd([]string{
			"--id", "prod", "--name", "Production",
			"--host", "10.0.0.1", "--port", "2222", "--auth-type", "agent",
		}); err != nil {
			t.Fatalf("cmdAdd: %v", err)
		}
		out := captureStdout(t, func() {
			if err := cmdList(nil); err != nil {
				t.Fatalf("cmdList: %v", err)
			}
		})
		want := fmt.Sprintf("%-20s %-30s %-25s %-10s\n", "ID", "HOST", "NAME", "AUTH") +
			"--------------------------------------------------------------------------------\n" +
			fmt.Sprintf("%-20s %-30s %-25s %-10s\n", "prod", "10.0.0.1:2222", "Production", "agent")
		if out != want {
			t.Errorf("list output mismatch:\n got: %q\nwant: %q", out, want)
		}
		if strings.Contains(out, "MODE") || strings.Contains(out, "TARGET") {
			t.Errorf("legacy list output unexpectedly has mode/target columns: %q", out)
		}
	})

	t.Run("JumpServer entry adds mode and target columns", func(t *testing.T) {
		withTempConfigDir(t)
		if err := cmdAdd([]string{
			"--id", "prod", "--name", "Production",
			"--host", "10.0.0.1", "--port", "22", "--auth-type", "agent",
		}); err != nil {
			t.Fatalf("cmdAdd ordinary: %v", err)
		}
		if err := cmdAdd([]string{
			"--id", "jump-web", "--name", "JumpServer Web",
			"--host", "jumpserver.example.com", "--user", "alice",
			"--auth-type", "password", "--password", "synthetic-secret",
			"--jumpserver-asset", "10.0.0.10", "--jumpserver-system-user", "ops",
		}); err != nil {
			t.Fatalf("cmdAdd jumpserver: %v", err)
		}
		out := captureStdout(t, func() {
			if err := cmdList(nil); err != nil {
				t.Fatalf("cmdList: %v", err)
			}
		})
		if strings.Contains(out, "synthetic-secret") {
			t.Errorf("list output leaked password: %q", out)
		}
		wantHeader := fmt.Sprintf("%-20s %-30s %-25s %-10s %-12s %-40s\n", "ID", "HOST", "NAME", "AUTH", "MODE", "TARGET")
		if !strings.Contains(out, wantHeader) {
			t.Errorf("list output missing mode/target header:\n got: %q\nwant contains: %q", out, wantHeader)
		}
		wantOrdinary := fmt.Sprintf("%-20s %-30s %-25s %-10s %-12s %-40s\n", "prod", "10.0.0.1:22", "Production", "agent", "ssh", "-")
		if !strings.Contains(out, wantOrdinary) {
			t.Errorf("list output missing ordinary row:\n got: %q\nwant contains: %q", out, wantOrdinary)
		}
		wantJump := fmt.Sprintf("%-20s %-30s %-25s %-10s %-12s %-40s\n", "jump-web", "jumpserver.example.com:2222", "JumpServer Web", "password", "jumpserver", "asset=10.0.0.10 system_user=ops")
		if !strings.Contains(out, wantJump) {
			t.Errorf("list output missing JumpServer row:\n got: %q\nwant contains: %q", out, wantJump)
		}
	})
}

func TestReportTestJumpServerDisplay(t *testing.T) {
	result := &types.TestResult{
		ServerID:         "jump-web",
		Host:             "jumpserver.example.com",
		Port:             2222,
		User:             "alice",
		OK:               true,
		DurationMs:       9,
		Mode:             types.ModeJumpServer,
		TargetAsset:      "10.0.0.10",
		TargetSystemUser: "ops",
	}
	const target = "jump-web (jumpserver alice@jumpserver.example.com:2222 -> asset=10.0.0.10, system_user=ops)"

	var stdout, stderr bytes.Buffer
	if err := reportTest(&stdout, &stderr, result, nil, outputOptions{}); err != nil {
		t.Fatalf("reportTest text success: %v", err)
	}
	if want := "Connection to " + target + " OK — 9ms\n"; stdout.String() != want {
		t.Errorf("stdout = %q, want %q", stdout.String(), want)
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want empty", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	boom := errors.New("mock failure")
	gotErr := reportTest(&stdout, &stderr, result, boom, outputOptions{})
	if gotErr == nil || !IsReported(gotErr) {
		t.Errorf("reportTest text failure = %v, want reported error", gotErr)
	}
	if want := "Connection to " + target + " FAILED: mock failure\n"; stderr.String() != want {
		t.Errorf("stderr = %q, want %q", stderr.String(), want)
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
	if !env.OK || env.Result == nil || env.Result.Mode != types.ModeJumpServer ||
		env.Result.TargetAsset != "10.0.0.10" || env.Result.TargetSystemUser != "ops" {
		t.Errorf("envelope = %+v, want jumpserver mode and target fields", env)
	}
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

func TestCmdAddErrorOrder(t *testing.T) {
	dir := withTempConfigDir(t)
	args := []string{"--id", "dup", "--host", "example.com", "--auth-type"}
	if err := cmdAdd(append(args, "agent")); err != nil {
		t.Fatalf("first add: %v", err)
	}
	if err := cmdAdd(append(args, "invalid")); err == nil || err.Error() != "server with id 'dup' already exists" {
		t.Fatalf("add with duplicate ID and invalid auth = %v, want duplicate ID error", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "servers.json.age"), []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cmdAdd(append(args, "invalid")); err == nil || !strings.Contains(err.Error(), "load vault: vault: decrypt:") {
		t.Fatalf("add with unreadable vault and invalid auth = %v, want vault load error", err)
	}
}

func TestCmdAddMissingRequiredFlags(t *testing.T) {
	dir := withTempConfigDir(t)
	// Missing --host and --auth-type.
	err := cmdAdd([]string{"--id", "x"})
	if err == nil {
		t.Fatal("expected error for missing required flags, got nil")
	}
	assertDirEmpty(t, dir)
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

	app, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	first := types.ServerConfig{ID: "first", Host: "example.com", Tags: []string{"keep"}}
	last := types.ServerConfig{ID: "last", Host: "example.net", Auth: types.AuthConfig{Method: types.AuthAgent}}
	app.Vault.Servers = []types.ServerConfig{first, {ID: "del-me"}, last}
	if err := app.Save(); err != nil {
		t.Fatal(err)
	}

	args := []string{"--id", "del-me"}
	if err := cmdRemove(args); err != nil {
		t.Fatalf("cmdRemove: %v", err)
	}
	app, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if want := []types.ServerConfig{first, last}; !reflect.DeepEqual(app.Vault.Servers, want) {
		t.Fatalf("remaining servers = %+v, want %+v", app.Vault.Servers, want)
	}

	if err := cmdRemove(args); err == nil || err.Error() != "server 'del-me' not found" {
		t.Fatalf("removing again = %v, want not found", err)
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
		if err := Run([]string{"ssh-skill", "vault", "init"}); err != nil {
			t.Fatalf("vault init: %v", err)
		}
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

// closedPort releases an ephemeral loopback port to exercise the real dial
// failure path without an SSH server.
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
func readAuditEntries(t *testing.T, dir string) []types.AuditEntry {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "audit.log"))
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
	server := types.ServerConfig{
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
	}
	app.Vault.Servers = []types.ServerConfig{{ID: "other"}, server, {ID: "prod", Host: "example.net"}}

	cfg, err := resolveServer(app, "prod")
	if err != nil {
		t.Fatalf("resolveServer: %v", err)
	}
	if cfg.Host != server.Host {
		t.Fatalf("resolveServer chose host %q, want first matching record %q", cfg.Host, server.Host)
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
	stored := app.Vault.Servers[1]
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

func TestCmdExecJSONUnknownServerIsJSON(t *testing.T) {
	dir := withTempConfigDir(t)

	var cmdErr error
	stdout, stderr := captureBoth(t, func() {
		cmdErr = Run([]string{"ssh-skill", "exec", "--server", "ghost", "--command", "uptime", "--json"})
	})

	if !errors.Is(cmdErr, ssh.ErrServerNotFound) {
		t.Fatalf("Run returned %v, want the server lookup error", cmdErr)
	}
	if !IsReported(cmdErr) {
		t.Error("a --json failure must be marked as reported")
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want empty in --json mode", stderr)
	}

	var env remoteFailureJSON
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("stdout is not a single JSON document: %v\n%s", err, stdout)
	}
	if want := "server 'ghost': ssh: server not found in configuration: ghost"; env.OK || env.Error != want {
		t.Errorf("envelope = %+v, want ok=false and error %q", env, want)
	}
	if env.ErrorKind != types.ErrKindConfigInvalid {
		t.Errorf("error_kind = %q, want %q", env.ErrorKind, types.ErrKindConfigInvalid)
	}
	if env.Result != nil || env.Diagnostics != nil {
		t.Errorf("unexpected result or diagnostics for an unknown server: %s", stdout)
	}
	if _, err := os.Stat(filepath.Join(dir, "audit.log")); !os.IsNotExist(err) {
		t.Errorf("audit.log stat = %v, want no audit log for an unknown server", err)
	}
}

type remoteFailureJSON struct {
	OK          bool                  `json:"ok"`
	Error       string                `json:"error"`
	ErrorKind   types.ErrorKind       `json:"error_kind"`
	Diagnostics *types.DiagnosticInfo `json:"diagnostics"`
	Result      json.RawMessage       `json:"result"`
}

func TestRunRemoteConnectionRefused(t *testing.T) {
	dir := withTempConfigDir(t)
	port := closedPort(t)
	const id, host, user = "web", "127.0.0.1", "deploy"
	const command, remote = "uptime", "/tmp/payload.txt"
	storeServer(t, id, host, port, user)

	files := t.TempDir()
	source := filepath.Join(files, "payload.txt")
	if err := os.WriteFile(source, []byte("payload"), 0o600); err != nil {
		t.Fatalf("write local file: %v", err)
	}

	execArgs := []string{"--command", command}
	uploadArgs := []string{"--local", source, "--remote", remote}
	downloadArgs := []string{"--local", filepath.Join(files, "download.txt"), "--remote", remote}
	cases := []struct {
		action, mode string
		args         []string
		wantExitCode int
	}{
		{"exec", "plain", execArgs, -1},
		{"exec", "verbose", execArgs, -1},
		{"exec", "json", execArgs, -1},
		{"test", "verbose", nil, -1},
		{"test", "json", nil, -1},
		{"upload", "json", uploadArgs, 0},
		{"download", "json", downloadArgs, 0},
	}
	wantHost := hostPort(host, port)
	for i, tc := range cases {
		t.Run(tc.action+"/"+tc.mode, func(t *testing.T) {
			args := []string{"ssh-skill", tc.action, "--server", id, "--connect-timeout", "2"}
			args = append(args, tc.args...)
			if tc.mode != "plain" {
				args = append(args, "--verbose")
			}
			if tc.mode == "json" {
				args = append(args, "--json")
			}
			var cmdErr error
			stdout, stderr := captureBoth(t, func() { cmdErr = Run(args) })
			if !errors.Is(cmdErr, ssh.ErrConnectFailed) {
				t.Fatalf("Run returned %v, want a connection failure", cmdErr)
			}
			if want := tc.mode == "json" || tc.action == "test"; IsReported(cmdErr) != want {
				t.Errorf("IsReported = %v, want %v", IsReported(cmdErr), want)
			}

			entries := readAuditEntries(t, dir)
			if len(entries) != i+1 {
				t.Fatalf("audit entries = %d, want %d after this call", len(entries), i+1)
			}
			entry := entries[i]
			if entry.Action != tc.action || entry.ServerID != id || entry.ServerHost != wantHost || entry.ExitCode != tc.wantExitCode {
				t.Errorf("unexpected audit identity or exit code: %+v", entry)
			}
			if entry.ErrorKind != types.ErrKindNetworkDisconnected || entry.ErrorMessage == "" || entry.RetryCount != 0 {
				t.Errorf("unexpected audit failure fields: %+v", entry)
			}
			if _, err := time.Parse(time.RFC3339, entry.Timestamp); err != nil {
				t.Errorf("invalid audit timestamp: %v", err)
			}
			if tc.action == "exec" && entry.Command != command {
				t.Errorf("audit command = %q, want %q", entry.Command, command)
			}
			if (tc.action == "upload" || tc.action == "download") && entry.Path != remote {
				t.Errorf("audit path = %q, want %q", entry.Path, remote)
			}

			if tc.mode != "verbose" && stderr != "" {
				t.Errorf("stderr = %q, want empty", stderr)
			}
			if tc.mode == "json" {
				checkRefusedJSON(t, stdout, cmdErr, entry, host, port, user)
				return
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want empty on text failure", stdout)
			}
			if tc.mode == "verbose" {
				for _, want := range []string{"[ssh-skill] " + tc.action, "stage=connect", "dial=", "total=", "retries=0", "error_kind=network_disconnected"} {
					if !strings.Contains(stderr, want) {
						t.Errorf("verbose stderr = %q, missing %q", stderr, want)
					}
				}
				if strings.Count(stderr, "[ssh-skill]") != 1 {
					t.Errorf("stderr = %q, want exactly one diagnostics line", stderr)
				}
			}
			if tc.action == "test" {
				want := "Connection to " + id + " (" + user + "@" + wantHost + ") FAILED: "
				if strings.Count(stderr, "FAILED") != 1 || !strings.Contains(stderr, want) {
					t.Errorf("stderr = %q, want one %q line", stderr, want)
				}
			}
		})
	}
}

func checkRefusedJSON(t *testing.T, stdout string, cmdErr error, entry types.AuditEntry, host string, port int, user string) {
	t.Helper()
	var env remoteFailureJSON
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("stdout is not a single JSON document: %v\n%s", err, stdout)
	}
	if env.OK || env.Error != cmdErr.Error() || env.ErrorKind != types.ErrKindNetworkDisconnected {
		t.Errorf("unexpected JSON failure: %s", stdout)
	}
	if env.Diagnostics == nil || env.Diagnostics.Stage != "connect" || env.Diagnostics.RetryCount != 0 || env.Diagnostics.ErrorMessage != entry.ErrorMessage {
		t.Errorf("unexpected JSON diagnostics: %+v", env.Diagnostics)
	}
	var result struct {
		ServerID    string                `json:"server_id"`
		Command     string                `json:"command"`
		ExitCode    int                   `json:"exit_code"`
		Host        string                `json:"host"`
		Port        int                   `json:"port"`
		User        string                `json:"user"`
		Path        string                `json:"path"`
		Diagnostics *types.DiagnosticInfo `json:"diagnostics"`
	}
	if err := json.Unmarshal(env.Result, &result); err != nil {
		t.Fatalf("invalid JSON result: %v\n%s", err, stdout)
	}
	if result.ServerID != entry.ServerID || !reflect.DeepEqual(result.Diagnostics, env.Diagnostics) {
		t.Errorf("unexpected JSON result identity or diagnostics: %s", env.Result)
	}
	switch entry.Action {
	case "exec":
		if result.Command != entry.Command || result.ExitCode != entry.ExitCode {
			t.Errorf("unexpected exec result: %s", env.Result)
		}
	case "test":
		if result.Host != host || result.Port != port || result.User != user {
			t.Errorf("unexpected test target: %s", env.Result)
		}
	case "upload", "download":
		if result.Path != entry.Path {
			t.Errorf("unexpected transfer path: %s", env.Result)
		}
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
		if err := Run([]string{"ssh-skill", "vault", "init"}); err != nil {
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

func TestCmdAddJumpServerFlags(t *testing.T) {
	t.Run("missing one flag leaves vault untouched", func(t *testing.T) {
		cases := [][]string{
			{"--jumpserver-asset", "10.0.0.10"},
			{"--jumpserver-system-user", "ops"},
		}
		for _, jumpArgs := range cases {
			dir := withTempConfigDir(t)
			args := append([]string{
				"--id", "js", "--host", "jumpserver.example.com",
				"--auth-type", "password", "--password", "s3cret",
			}, jumpArgs...)
			err := cmdAdd(args)
			if err == nil || !strings.Contains(err.Error(), "must be provided together") {
				t.Fatalf("cmdAdd(%v) error = %v, want paired flag error", args, err)
			}
			assertDirEmpty(t, dir)
		}
	})

	t.Run("rejects invalid username separators before loading vault", func(t *testing.T) {
		dir := withTempConfigDir(t)
		err := cmdAdd([]string{
			"--id", "js", "--host", "jumpserver.example.com",
			"--user", "alice@corp", "--auth-type", "agent",
			"--jumpserver-asset", "10.0.0.10",
			"--jumpserver-system-user", "ops#1",
		})
		if err == nil || !errors.Is(err, ssh.ErrConfigInvalid) {
			t.Fatalf("cmdAdd error = %v, want ErrConfigInvalid", err)
		}
		assertDirEmpty(t, dir)
	})

	t.Run("default and explicit ports", func(t *testing.T) {
		dir := withTempConfigDir(t)
		base := []string{
			"--host", "jumpserver.example.com",
			"--user", "alice",
			"--auth-type", "password",
			"--password", "s3cret",
			"--jumpserver-asset", "10.0.0.10",
			"--jumpserver-system-user", "ops",
		}
		if err := cmdAdd(append([]string{"--id", "js-default"}, base...)); err != nil {
			t.Fatalf("cmdAdd default port: %v", err)
		}
		if err := cmdAdd(append([]string{"--id", "js-explicit", "--port", "2200"}, base...)); err != nil {
			t.Fatalf("cmdAdd explicit port: %v", err)
		}
		if err := cmdAdd(append([]string{"--id", "js-zero", "--port", "0"}, base...)); err != nil {
			t.Fatalf("cmdAdd zero port: %v", err)
		}

		raw, err := os.ReadFile(filepath.Join(dir, "servers.json.age"))
		if err != nil {
			t.Fatalf("read vault: %v", err)
		}
		if strings.Contains(string(raw), "s3cret") {
			t.Fatal("plaintext password leaked into vault file on disk")
		}

		app, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		byID := map[string]types.ServerConfig{}
		for _, s := range app.Vault.Servers {
			byID[s.ID] = s
		}
		for id, wantPort := range map[string]int{
			"js-default":  2222,
			"js-explicit": 2200,
			"js-zero":     2222,
		} {
			s, ok := byID[id]
			if !ok {
				t.Fatalf("server %q missing after vault reload", id)
			}
			if s.Port != wantPort {
				t.Errorf("%s port = %d, want %d", id, s.Port, wantPort)
			}
			if s.Host != "jumpserver.example.com" || s.User != "alice" {
				t.Errorf("%s target = %s@%s, want alice@jumpserver.example.com", id, s.User, s.Host)
			}
			if s.JumpServer == nil || s.JumpServer.Asset != "10.0.0.10" || s.JumpServer.SystemUser != "ops" {
				t.Errorf("%s JumpServer = %+v, want asset 10.0.0.10 and system user ops", id, s.JumpServer)
			}
			if s.Auth.Method != types.AuthPassword || s.Auth.EncryptedPassword == "" || s.Auth.EncryptedPassword == "s3cret" {
				t.Errorf("%s auth = %+v, want encrypted password", id, s.Auth)
			}
			plain, err := decryptField(app.VaultKey, s.Auth.EncryptedPassword)
			if err != nil || plain != "s3cret" {
				t.Errorf("%s decrypted password = %q, err=%v, want s3cret", id, plain, err)
			}
		}
	})

	t.Run("resolveServer decrypts and deep-copies JumpServer", func(t *testing.T) {
		withTempConfigDir(t)
		if err := cmdAdd([]string{
			"--id", "js", "--host", "jumpserver.example.com",
			"--user", "alice", "--auth-type", "password", "--password", "s3cret",
			"--jumpserver-asset", "10.0.0.10", "--jumpserver-system-user", "ops",
		}); err != nil {
			t.Fatalf("cmdAdd: %v", err)
		}
		app, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		stored := app.Vault.Servers[0]
		if stored.JumpServer == nil {
			t.Fatal("stored JumpServer config is nil")
		}
		encryptedPassword := stored.Auth.EncryptedPassword

		cfg, err := resolveServer(app, "js")
		if err != nil {
			t.Fatalf("resolveServer: %v", err)
		}
		if cfg.Auth.EncryptedPassword != "s3cret" {
			t.Errorf("resolved password = %q, want s3cret", cfg.Auth.EncryptedPassword)
		}
		if cfg.JumpServer == nil || cfg.JumpServer.Asset != "10.0.0.10" || cfg.JumpServer.SystemUser != "ops" {
			t.Fatalf("resolved JumpServer = %+v, want asset 10.0.0.10 and system user ops", cfg.JumpServer)
		}
		if cfg.JumpServer == stored.JumpServer || cfg.JumpServer == app.Vault.Servers[0].JumpServer {
			t.Fatal("JumpServer pointer is shared with the vault; caller writes would corrupt app.Vault")
		}

		cfg.JumpServer.Asset = "mutated-asset"
		cfg.JumpServer.SystemUser = "mutated-user"
		if got := app.Vault.Servers[0]; got.JumpServer.Asset != "10.0.0.10" || got.JumpServer.SystemUser != "ops" {
			t.Errorf("vault JumpServer was mutated: %+v", got.JumpServer)
		}
		if got := app.Vault.Servers[0]; got.Auth.EncryptedPassword != encryptedPassword {
			t.Errorf("vault password was mutated: %q", got.Auth.EncryptedPassword)
		}
	})
}
