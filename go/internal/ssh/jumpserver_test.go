package ssh

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"ssh-skill/internal/types"
)

func TestFormatJumpServerUsername(t *testing.T) {
	cases := []struct {
		name                     string
		login, systemUser, asset string
		want                     string
		wantErr                  bool
	}{
		{"at separator", "alice", "ops", "10.0.0.10", "alice@ops@10.0.0.10", false},
		{"trims fields", " alice ", " ops ", " 10.0.0.10 ", "alice@ops@10.0.0.10", false},
		{"falls back to hash when login has at", "alice@corp", "ops", "10.0.0.10", "alice@corp#ops#10.0.0.10", false},
		{"falls back to hash when asset has at", "alice", "ops", "asset@host", "alice#ops#asset@host", false},
		{"uuid pair", "alice", "550e8400-e29b-41d4-a716-446655440001", "550e8400-e29b-41d4-a716-446655440002", "alice@550e8400-e29b-41d4-a716-446655440001@550e8400-e29b-41d4-a716-446655440002", false},
		{"both separators present", "alice@corp", "ops#1", "10.0.0.10", "", true},
		{"empty login", "", "ops", "10.0.0.10", "", true},
		{"empty system user", "alice", " ", "10.0.0.10", "", true},
		{"empty asset", "alice", "ops", "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := FormatJumpServerUsername(tc.login, tc.systemUser, tc.asset)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("FormatJumpServerUsername(%q, %q, %q) = %q, want error", tc.login, tc.systemUser, tc.asset, got)
				}
				if !errors.Is(err, ErrConfigInvalid) {
					t.Errorf("error = %v, want it to wrap ErrConfigInvalid", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("FormatJumpServerUsername(%q, %q, %q): %v", tc.login, tc.systemUser, tc.asset, err)
			}
			if got != tc.want {
				t.Errorf("FormatJumpServerUsername = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestQuotePOSIXShell(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "''"},
		{"plain", "'plain'"},
		{"it's", `'it'\''s'`},
		{"two words", "'two words'"},
		{"line1\nline2", "'line1\nline2'"},
		{"$HOME `id` \"q\" \\", "'$HOME `id` \"q\" \\'"},
	}
	for _, tc := range cases {
		if got := quotePOSIXShell(tc.in); got != tc.want {
			t.Errorf("quotePOSIXShell(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBuildJumpServerExecWrapperHidesMarkers(t *testing.T) {
	const nonce = "0123456789abcdef0123456789abcdef"
	wrapper := buildJumpServerExecWrapper("echo 'hello world'", nonce)

	for _, kind := range []string{"BEGIN", "OUT_END", "ERR_BEGIN", "DONE", "PREP_FAIL"} {
		marker := jumpServerMarker(kind, nonce)
		if strings.Contains(wrapper, marker) {
			t.Errorf("wrapper contains complete %s marker %q; PTY echo would trigger parsing", kind, marker)
		}
	}
	for _, want := range []string{
		"$(umask 077; mktemp /tmp/ssh-skill.XXXXXX 2>/dev/null || { p=/tmp/ssh-skill-$$.err; (set -C; : >\"$p\") 2>/dev/null && printf '%s\\n' \"$p\"; })",
		`if [ -n "$__ssh_skill_err" ]; then printf '\n__SSH_SKILL_BEGIN_%s__\n' '` + nonce + `'; ( eval 'echo '\''hello world'\''' ) 2>"$__ssh_skill_err"; __ssh_skill_rc=$?; printf '\n__SSH_SKILL_OUT_END_%s__:%s\n' '` + nonce + `' "$__ssh_skill_rc"; printf '\n__SSH_SKILL_ERR_BEGIN_%s__\n' '` + nonce + `'; cat "$__ssh_skill_err"; rm -f "$__ssh_skill_err"; printf '\n__SSH_SKILL_DONE_%s__\n' '` + nonce + `'; else printf '\n__SSH_SKILL_PREP_FAIL_%s__\n' '` + nonce + `'; printf '\n__SSH_SKILL_DONE_%s__\n' '` + nonce + `'; fi`,
		"cat \"$__ssh_skill_err\"; rm -f \"$__ssh_skill_err\"",
	} {
		if !strings.Contains(wrapper, want) {
			t.Errorf("wrapper missing %q\nwrapper: %s", want, wrapper)
		}
	}
	if got := strings.Count(wrapper, "eval 'echo '\\''hello world'\\'''"); got != 1 {
		t.Errorf("quoted command appears %d times in wrapper, want once", got)
	}
	if strings.Contains(wrapper, "{ eval") {
		t.Errorf("wrapper runs command in a brace group instead of an isolated subshell: %s", wrapper)
	}
	if strings.Contains(wrapper, "); umask 077") || strings.Contains(wrapper, "; umask 077 2>/dev/null") {
		t.Errorf("wrapper changes the parent shell umask: %s", wrapper)
	}
}

func TestEffectivePort(t *testing.T) {
	if got := EffectivePort(nil); got != 0 {
		t.Errorf("EffectivePort(nil) = %d, want 0", got)
	}
	cases := []struct {
		name string
		cfg  *types.ServerConfig
		want int
	}{
		{"normal explicit", &types.ServerConfig{Port: 22}, 22},
		{"normal zero", &types.ServerConfig{Port: 0}, 0},
		{"jumpserver zero", &types.ServerConfig{JumpServer: &types.JumpServerConfig{}}, 2222},
		{"jumpserver explicit", &types.ServerConfig{Port: 2200, JumpServer: &types.JumpServerConfig{}}, 2200},
		{"jumpserver negative stays invalid", &types.ServerConfig{Port: -1, JumpServer: &types.JumpServerConfig{}}, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EffectivePort(tc.cfg); got != tc.want {
				t.Errorf("EffectivePort = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestJumpServerWrapperInPOSIXShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh wrapper test is skipped on Windows")
	}
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh not available: %v", err)
	}
	const nonce = "0123456789abcdef0123456789abcdef"

	run := func(t *testing.T, command string) jumpServerExecResult {
		t.Helper()
		wrapper := buildJumpServerExecWrapper(command, nonce)
		cmd := exec.Command(shPath, "-c", "umask 022; "+wrapper)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("sh -c wrapper: %v; stdout=%q stderr=%q", err, stdout.String(), stderr.String())
		}
		parsed, status := parseJumpServerExecOutput(stdout.Bytes(), nonce)
		if status != jumpServerParseOK {
			t.Fatalf("parseJumpServerExecOutput status = %v; stdout=%q stderr=%q", status, stdout.String(), stderr.String())
		}
		if stderr.Len() != 0 {
			t.Errorf("wrapper shell stderr = %q, want empty", stderr.String())
		}
		return parsed
	}

	cases := []struct {
		name       string
		command    string
		wantStdout string
		wantExact  bool
		contains   []string
		wantStderr string
		wantExit   int
	}{
		{
			name:       "stdout stderr and non-zero exit",
			command:    "echo out; echo err >&2; exit 7",
			contains:   []string{"out"},
			wantStderr: "err\n",
			wantExit:   7,
		},
		{
			name:       "no trailing newline",
			command:    "printf 'no-newline'",
			wantStdout: "no-newline",
			wantExact:  true,
			wantStderr: "",
			wantExit:   0,
		},
		{
			name: "quotes dollar backslash and embedded newline",
			command: `printf '%s\n' "it's" '$HOME' 'back\slash'
echo second`,
			contains:   []string{"it's", "$HOME", `back\slash`, "second"},
			wantStderr: "",
			wantExit:   0,
		},
		{
			name:       "exit 0 in subshell",
			command:    "exit 0",
			wantStdout: "",
			wantExact:  true,
			wantStderr: "",
			wantExit:   0,
		},
		{
			name:       "exit 7 in subshell",
			command:    "exit 7",
			wantStdout: "",
			wantExact:  true,
			wantStderr: "",
			wantExit:   7,
		},
		{
			name:       "exec in subshell",
			command:    "exec printf 'replaced'",
			wantStdout: "replaced",
			wantExact:  true,
			wantStderr: "",
			wantExit:   0,
		},
		{
			name:       "command cannot pollute wrapper variables directory or umask",
			command:    "__ssh_skill_err=x; cd /; umask 000; echo polluted",
			wantStdout: "polluted\n",
			wantExact:  true,
			wantStderr: "",
			wantExit:   0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := run(t, tc.command)
			if got.ExitCode != tc.wantExit {
				t.Errorf("ExitCode = %d, want %d", got.ExitCode, tc.wantExit)
			}
			if tc.wantExact && got.Stdout != tc.wantStdout {
				t.Errorf("Stdout = %q, want exactly %q", got.Stdout, tc.wantStdout)
			}
			for _, want := range tc.contains {
				if !strings.Contains(got.Stdout, want) {
					t.Errorf("Stdout = %q, want it to contain %q", got.Stdout, want)
				}
			}
			if got.Stderr != tc.wantStderr {
				t.Errorf("Stderr = %q, want %q", got.Stderr, tc.wantStderr)
			}
		})
	}

	t.Run("user command inherits parent umask", func(t *testing.T) {
		got := run(t, "umask")
		raw := strings.TrimSpace(got.Stdout)
		trimmed := strings.TrimLeft(raw, "0")
		if trimmed == "" {
			trimmed = "0"
		}
		val, err := strconv.ParseUint(trimmed, 8, 32)
		if err != nil {
			t.Fatalf("parse umask output %q: %v", raw, err)
		}
		if val != 0o022 {
			t.Errorf("user command umask = %04o (raw %q), want inherited 0022", val, raw)
		}
	})

	t.Run("fallback temp file when mktemp fails", func(t *testing.T) {
		if st, err := os.Stat("/tmp"); err != nil || !st.IsDir() {
			t.Skip("/tmp is not available")
		}
		binDir := t.TempDir()
		fakeMktemp := filepath.Join(binDir, "mktemp")
		if err := os.WriteFile(fakeMktemp, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatalf("write fake mktemp: %v", err)
		}
		wrapper := buildJumpServerExecWrapper("echo out; echo err >&2; exit 4", nonce)
		cmd := exec.Command(shPath, "-c", "umask 022; "+wrapper)
		env := make([]string, 0, len(os.Environ())+1)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "PATH=") {
				continue
			}
			env = append(env, kv)
		}
		cmd.Env = append(env, "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("sh -c wrapper fallback: %v; stdout=%q stderr=%q", err, stdout.String(), stderr.String())
		}
		parsed, status := parseJumpServerExecOutput(stdout.Bytes(), nonce)
		if status != jumpServerParseOK {
			t.Fatalf("parseJumpServerExecOutput status = %v; stdout=%q stderr=%q", status, stdout.String(), stderr.String())
		}
		if parsed.Stdout != "out\n" || parsed.Stderr != "err\n" || parsed.ExitCode != 4 {
			t.Errorf("fallback result = %+v, want stdout out\\n, stderr err\\n, exit 4", parsed)
		}
	})

	t.Run("prep failure does not execute command", func(t *testing.T) {
		if st, err := os.Stat("/tmp"); err != nil || !st.IsDir() {
			t.Skip("/tmp is not available")
		}
		binDir := t.TempDir()
		fakeMktemp := filepath.Join(binDir, "mktemp")
		if err := os.WriteFile(fakeMktemp, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatalf("write fake mktemp: %v", err)
		}
		marker := filepath.Join(t.TempDir(), "command-was-executed")
		wrapper := buildJumpServerExecWrapper("touch "+quotePOSIXShell(marker), nonce)
		// Pre-create the fallback path for this sh's PID so noclobber refuses it.
		script := `p=/tmp/ssh-skill-$$.err; (set -C; : >"$p") 2>/dev/null; umask 022; ` + wrapper + `; rm -f "$p"`
		cmd := exec.Command(shPath, "-c", script)
		env := make([]string, 0, len(os.Environ())+1)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "PATH=") {
				continue
			}
			env = append(env, kv)
		}
		cmd.Env = append(env, "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("sh -c wrapper prep failure: %v; stdout=%q stderr=%q", err, stdout.String(), stderr.String())
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("user command executed despite prep failure (marker stat err = %v)", err)
		}
		_, status := parseJumpServerExecOutput(stdout.Bytes(), nonce)
		if status != jumpServerParsePrepFail {
			t.Fatalf("parse status = %v, want prep fail; stdout=%q stderr=%q", status, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), jumpServerMarker("PREP_FAIL", nonce)) {
			t.Errorf("stdout missing PREP_FAIL marker: %q", stdout.String())
		}
		for _, kind := range []string{"BEGIN", "OUT_END", "ERR_BEGIN"} {
			if strings.Contains(stdout.String(), jumpServerMarker(kind, nonce)) {
				t.Errorf("stdout contains %s marker on prep failure: %q", kind, stdout.String())
			}
		}
		if stderr.Len() != 0 {
			t.Errorf("stderr = %q, want empty", stderr.String())
		}
	})
}

func TestJumpServerOutputSummary(t *testing.T) {
	const nonce = "0123456789abcdef0123456789abcdef"
	raw := []byte("\r\nTOP_SECRET_OUTPUT\r\n" + jumpServerMarker("BEGIN", nonce) + "\r\npartial")
	got := jumpServerOutputSummary(raw, nonce)
	if strings.Contains(got, "TOP_SECRET_OUTPUT") || strings.Contains(got, "partial") {
		t.Fatalf("summary leaked raw output: %q", got)
	}
	for _, want := range []string{
		fmt.Sprintf("bytes_read=%d", len(raw)),
		"markers=begin:true,out_end:false,err_begin:false,done:false,prep_fail:false",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary = %q, missing %q", got, want)
		}
	}
}

func fakePTYOutput(nonce, stdout, stderr string, exitCode int) string {
	return "\r\nWelcome to placeholder gateway\r\n" +
		"\x1b]0;title\x07" +
		"\r\n" + jumpServerMarker("BEGIN", nonce) + "\r\n" +
		stdout +
		"\r\n" + jumpServerMarker("OUT_END", nonce) + ":" + strconv.Itoa(exitCode) + "\r\n" +
		"\r\n" + jumpServerMarker("ERR_BEGIN", nonce) + "\r\n" +
		stderr +
		"\r\n" + jumpServerMarker("DONE", nonce) + "\r\n"
}

func TestParseJumpServerExecOutput(t *testing.T) {
	const nonce = "nonce-aaaa-bbbb"
	const otherNonce = "nonce-cccc-dddd"

	cases := []struct {
		name       string
		raw        string
		wantStdout string
		wantStderr string
		wantExit   int
		wantStatus jumpServerParseStatus
	}{
		{
			name:       "normal output",
			raw:        fakePTYOutput(nonce, "hello\nworld\n", "warn\n", 7),
			wantStdout: "hello\nworld\n",
			wantStderr: "warn\n",
			wantExit:   7,
			wantStatus: jumpServerParseOK,
		},
		{
			name:       "no trailing newlines and empty stderr",
			raw:        fakePTYOutput(nonce, "hello", "", 3),
			wantStdout: "hello",
			wantStderr: "",
			wantExit:   3,
			wantStatus: jumpServerParseOK,
		},
		{
			name:       "empty stdout and stderr",
			raw:        fakePTYOutput(nonce, "", "", 0),
			wantStdout: "",
			wantStderr: "",
			wantExit:   0,
			wantStatus: jumpServerParseOK,
		},
		{
			name:       "CRLF normalized and other characters kept",
			raw:        fakePTYOutput(nonce, "a\r\nb\r\nbare\rcarriage", "e\r\nf", 1),
			wantStdout: "a\nb\nbare\rcarriage",
			wantStderr: "e\nf",
			wantExit:   1,
			wantStatus: jumpServerParseOK,
		},
		{
			name:       "similar markers with another nonce are ignored",
			raw:        fakePTYOutput(otherNonce, "wrong", "wrong", 9) + fakePTYOutput(nonce, "right\n", "", 0),
			wantStdout: "right\n",
			wantStderr: "",
			wantExit:   0,
			wantStatus: jumpServerParseOK,
		},
		{
			name: "similar prefix in stdout is preserved",
			raw: fakePTYOutput(nonce,
				"__SSH_SKILL_OUT_END_"+otherNonce+"__:99\n__SSH_SKILL_DONE_"+otherNonce+"__\n",
				"", 5),
			wantStdout: "__SSH_SKILL_OUT_END_" + otherNonce + "__:99\n__SSH_SKILL_DONE_" + otherNonce + "__\n",
			wantStderr: "",
			wantExit:   5,
			wantStatus: jumpServerParseOK,
		},
		{
			name:       "missing done marker",
			raw:        strings.TrimSuffix(fakePTYOutput(nonce, "partial", "", 0), jumpServerMarker("DONE", nonce)+"\r\n"),
			wantStatus: jumpServerParseInvalid,
		},
		{
			name:       "truncated before out end",
			raw:        "\r\n" + jumpServerMarker("BEGIN", nonce) + "\r\npartial",
			wantStatus: jumpServerParseInvalid,
		},
		{
			name:       "wrong nonce",
			raw:        fakePTYOutput(otherNonce, "hello", "", 0),
			wantStatus: jumpServerParseInvalid,
		},
		{
			name:       "complete prep fail",
			raw:        "\r\nbanner\r\n" + jumpServerMarker("PREP_FAIL", nonce) + "\r\n" + jumpServerMarker("DONE", nonce) + "\r\n",
			wantStatus: jumpServerParsePrepFail,
		},
		{
			name:       "truncated prep fail without done",
			raw:        "\r\n" + jumpServerMarker("PREP_FAIL", nonce) + "\r\n",
			wantStatus: jumpServerParseInvalid,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, status := parseJumpServerExecOutput([]byte(tc.raw), nonce)
			if status != tc.wantStatus {
				t.Fatalf("parse status = %v, want %v (raw=%q)", status, tc.wantStatus, tc.raw)
			}
			if status != jumpServerParseOK {
				return
			}
			if got.Stdout != tc.wantStdout {
				t.Errorf("Stdout = %q, want %q", got.Stdout, tc.wantStdout)
			}
			if got.Stderr != tc.wantStderr {
				t.Errorf("Stderr = %q, want %q", got.Stderr, tc.wantStderr)
			}
			if got.ExitCode != tc.wantExit {
				t.Errorf("ExitCode = %d, want %d", got.ExitCode, tc.wantExit)
			}
		})
	}
}

func TestTransferRejectsJumpServerBeforeConnecting(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	var accepts int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			atomic.AddInt32(&accepts, 1)
			_ = conn.Close()
		}
	}()

	port := ln.Addr().(*net.TCPAddr).Port
	cfg := &types.ServerConfig{
		ID:   "js",
		Host: "127.0.0.1",
		Port: port,
		User: "alice",
		Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
		JumpServer: &types.JumpServerConfig{
			Asset:      "asset-host",
			SystemUser: "ops",
		},
	}
	ctx := context.Background()
	opts := TransferOptions{
		Timeout: time.Second,
		Connect: ConnectOptions{ConnectTimeout: time.Second},
	}

	uploadRes, uploadErr := UploadWithOptions(ctx, cfg, "/no/such/local/file.bin", "/tmp/remote.bin", opts, nil)
	if uploadErr == nil || !strings.Contains(uploadErr.Error(), "not supported") {
		t.Fatalf("UploadWithOptions error = %v, want unsupported error", uploadErr)
	}
	if !errors.Is(uploadErr, ErrConfigInvalid) {
		t.Errorf("upload error = %v, want it to wrap ErrConfigInvalid", uploadErr)
	}
	if kind, retry := ClassifyError(uploadErr); kind != types.ErrKindConfigInvalid || retry {
		t.Errorf("upload ClassifyError = (%q, %v), want (config_invalid, false)", kind, retry)
	}
	if uploadRes == nil || uploadRes.Diagnostics == nil || uploadRes.Diagnostics.ErrorKind != types.ErrKindConfigInvalid {
		t.Errorf("upload diagnostics = %+v, want config_invalid", uploadRes)
	}
	if uploadRes != nil && uploadRes.Diagnostics.Stage != "transfer" {
		t.Errorf("upload diagnostics stage = %q, want transfer", uploadRes.Diagnostics.Stage)
	}

	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "downloaded.bin")
	downloadRes, downloadErr := DownloadWithOptions(ctx, cfg, "/tmp/remote.bin", localPath, opts, nil)
	if downloadErr == nil || !strings.Contains(downloadErr.Error(), "not supported") {
		t.Fatalf("DownloadWithOptions error = %v, want unsupported error", downloadErr)
	}
	if !errors.Is(downloadErr, ErrConfigInvalid) {
		t.Errorf("download error = %v, want it to wrap ErrConfigInvalid", downloadErr)
	}
	if downloadRes == nil || downloadRes.Diagnostics == nil || downloadRes.Diagnostics.ErrorKind != types.ErrKindConfigInvalid {
		t.Errorf("download diagnostics = %+v, want config_invalid", downloadRes)
	}
	if _, statErr := os.Stat(localPath); !os.IsNotExist(statErr) {
		t.Errorf("download created %s (stat err = %v), want no local file", localPath, statErr)
	}
	if entries, readErr := os.ReadDir(localDir); readErr != nil || len(entries) != 0 {
		t.Errorf("download created local files: entries=%v err=%v", entries, readErr)
	}
	if got := atomic.LoadInt32(&accepts); got != 0 {
		t.Errorf("transfer connected to the gateway %d time(s), want 0", got)
	}
}

func TestConnectJumpServerBastionConflict(t *testing.T) {
	cfg := &types.ServerConfig{
		ID:   "js",
		Host: "jumpserver.example.com",
		User: "alice",
		Auth: types.AuthConfig{Method: types.AuthAgent},
		Bastion: &types.BastionConfig{
			Host: "bastion.example.com",
			Port: 22,
			User: "jump",
			Auth: types.AuthConfig{Method: types.AuthAgent},
		},
		JumpServer: &types.JumpServerConfig{Asset: "asset-host", SystemUser: "ops"},
	}
	client, diag, err := ConnectWithDiagnostics(context.Background(), cfg, ConnectOptions{})
	if client != nil {
		_ = client.Close()
		t.Fatal("ConnectWithDiagnostics returned a client for conflicting config")
	}
	if !errors.Is(err, ErrConfigInvalid) {
		t.Fatalf("error = %v, want ErrConfigInvalid", err)
	}
	if diag == nil || diag.ErrorKind != types.ErrKindConfigInvalid || diag.ErrorMessage == "" {
		t.Errorf("diagnostics = %+v, want config_invalid with message", diag)
	}
}

type fakeJumpServerOpts struct {
	menuUser     string
	menu         func(io.ReadWriter)
	expectedUser string
	password     string
	respond      func(wrapper string) string
	failFirst    int
	hangShell    bool
}

type fakeJumpServer struct {
	addr     string
	listener net.Listener
	stopOnce sync.Once

	mu        sync.Mutex
	conns     map[net.Conn]struct{}
	users     []string
	passwords []string

	ptyReqs         int32
	shellReqs       int32
	connectAttempts int32
	authOK          int32
}

func startFakeJumpServer(t *testing.T, opts fakeJumpServerOpts) *fakeJumpServer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &fakeJumpServer{
		addr:     ln.Addr().String(),
		listener: ln,
		conns:    make(map[net.Conn]struct{}),
	}
	serverCfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			accepted := (c.User() == opts.expectedUser || (opts.menu != nil && c.User() == opts.menuUser)) && string(pass) == opts.password
			s.mu.Lock()
			s.users = append(s.users, c.User())
			if accepted {
				s.passwords = append(s.passwords, string(pass))
			}
			s.mu.Unlock()
			if accepted {
				atomic.AddInt32(&s.authOK, 1)
				return nil, nil
			}
			return nil, fmt.Errorf("password rejected for %q", c.User())
		},
	}
	serverCfg.AddHostKey(signer)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if n := atomic.AddInt32(&s.connectAttempts, 1); int(n) <= opts.failFirst {
				_ = conn.Close()
				continue
			}
			s.mu.Lock()
			s.conns[conn] = struct{}{}
			s.mu.Unlock()
			go s.handleConn(conn, serverCfg, opts)
		}
	}()
	t.Cleanup(s.stop)
	return s
}

func (s *fakeJumpServer) stop() {
	s.stopOnce.Do(func() {
		_ = s.listener.Close()
		s.mu.Lock()
		for conn := range s.conns {
			_ = conn.Close()
		}
		s.mu.Unlock()
	})
}

func (s *fakeJumpServer) handleConn(conn net.Conn, cfg *ssh.ServerConfig, opts fakeJumpServerOpts) {
	defer func() {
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
	go func() {
		for req := range reqs {
			if req.WantReply {
				_ = req.Reply(req.Type == "keepalive@openssh.com", nil)
			}
		}
	}()
	for newChannel := range chans {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(ssh.UnknownChannelType, "only session")
			continue
		}
		ch, chReqs, err := newChannel.Accept()
		if err != nil {
			continue
		}
		go s.serveSession(ch, chReqs, opts, sconn.User())
	}
}

func (s *fakeJumpServer) serveSession(ch ssh.Channel, reqs <-chan *ssh.Request, opts fakeJumpServerOpts, user string) {
	defer ch.Close()
	for req := range reqs {
		switch req.Type {
		case "pty-req":
			atomic.AddInt32(&s.ptyReqs, 1)
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
		case "shell":
			atomic.AddInt32(&s.shellReqs, 1)
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
			if opts.menu != nil && user == opts.menuUser {
				opts.menu(ch)
				return
			}
			reader := bufio.NewReader(ch)
			line, readErr := reader.ReadString('\n')
			if readErr != nil && line == "" {
				return
			}
			if opts.hangShell {
				for range reqs {
				}
				return
			}
			if opts.respond != nil {
				_, _ = io.WriteString(ch, opts.respond(line))
			}
			return
		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func extractFakeJumpServerNonce(wrapper string) string {
	const prefix = "printf '\\n__SSH_SKILL_BEGIN_%s__\\n' '"
	idx := strings.Index(wrapper, prefix)
	if idx < 0 {
		return ""
	}
	rest := wrapper[idx+len(prefix):]
	end := strings.Index(rest, "'")
	if end < 0 {
		return ""
	}
	return rest[:end]
}

func TestExecJumpServerPTYProtocol(t *testing.T) {
	const (
		loginUser  = "alice"
		systemUser = "ops"
		asset      = "10.0.0.10"
		password   = "testpass"
	)
	srv := startFakeJumpServer(t, fakeJumpServerOpts{
		expectedUser: loginUser + "@" + systemUser + "@" + asset,
		password:     password,
		respond: func(wrapper string) string {
			nonce := extractFakeJumpServerNonce(wrapper)
			return fakePTYOutput(nonce, "hello\n", "warn\n", 42)
		},
	})

	cfg := &types.ServerConfig{
		ID:   "js",
		Host: "127.0.0.1",
		Port: portFromAddr(srv.addr),
		User: loginUser,
		Auth: types.AuthConfig{
			Method:            types.AuthPassword,
			EncryptedPassword: password,
		},
		JumpServer: &types.JumpServerConfig{Asset: asset, SystemUser: systemUser},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := ExecWithOptions(ctx, cfg, "echo 'hello'", ExecOptions{Timeout: 3 * time.Second})
	if err != nil {
		t.Fatalf("ExecWithOptions: %v", err)
	}
	if result.ExitCode != 42 {
		t.Errorf("ExitCode = %d, want 42", result.ExitCode)
	}
	if result.Stdout != "hello\n" {
		t.Errorf("Stdout = %q, want %q", result.Stdout, "hello\n")
	}
	if result.Stderr != "warn\n" {
		t.Errorf("Stderr = %q, want %q", result.Stderr, "warn\n")
	}
	if result.Diagnostics == nil || result.Diagnostics.Stage != "completed" || result.Diagnostics.ErrorKind != "" {
		t.Errorf("Diagnostics = %+v, want completed with no error", result.Diagnostics)
	}

	srv.mu.Lock()
	users := append([]string(nil), srv.users...)
	srv.mu.Unlock()
	if len(users) != 1 || users[0] != loginUser+"@"+systemUser+"@"+asset {
		t.Errorf("SSH login users = %v, want [%s]", users, loginUser+"@"+systemUser+"@"+asset)
	}
	if got := atomic.LoadInt32(&srv.ptyReqs); got != 1 {
		t.Errorf("pty requests = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&srv.shellReqs); got != 1 {
		t.Errorf("shell requests = %d, want 1", got)
	}
}

func TestExecJumpServerSessionClosed(t *testing.T) {
	srv := startFakeJumpServer(t, fakeJumpServerOpts{
		expectedUser: "alice@ops@asset-host",
		password:     "testpass",
		respond: func(wrapper string) string {
			return "\r\nTOP_SECRET_OUTPUT\r\nAsset not found or no permission\r\n"
		},
	})
	cfg := &types.ServerConfig{
		ID:   "js",
		Host: "127.0.0.1",
		Port: portFromAddr(srv.addr),
		User: "alice",
		Auth: types.AuthConfig{
			Method:            types.AuthPassword,
			EncryptedPassword: "testpass",
		},
		JumpServer: &types.JumpServerConfig{Asset: "asset-host", SystemUser: "ops"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := ExecWithOptions(ctx, cfg, "true", ExecOptions{Timeout: 3 * time.Second})
	if err == nil || !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("ExecWithOptions error = %v, want ErrSessionClosed", err)
	}
	if strings.Contains(err.Error(), "TOP_SECRET_OUTPUT") || strings.Contains(err.Error(), "Asset not found") {
		t.Errorf("error leaked raw PTY output: %q", err.Error())
	}
	for _, want := range []string{"bytes_read=", "markers=begin:false,out_end:false,err_begin:false,done:false,prep_fail:false"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want safe metadata %q", err.Error(), want)
		}
	}
	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", result.ExitCode)
	}
	if result.Stdout != "" || result.Stderr != "" {
		t.Errorf("Stdout/Stderr = %q/%q, want empty on failure", result.Stdout, result.Stderr)
	}
	if result.Diagnostics == nil || result.Diagnostics.Stage != "session" || result.Diagnostics.ErrorKind != types.ErrKindProtocol {
		t.Errorf("Diagnostics = %+v, want stage session and protocol_error", result.Diagnostics)
	}
	if result.Diagnostics != nil {
		if strings.Contains(result.Diagnostics.ErrorMessage, "TOP_SECRET_OUTPUT") {
			t.Errorf("diagnostic error_message leaked raw output: %q", result.Diagnostics.ErrorMessage)
		}
		if !strings.Contains(result.Diagnostics.ErrorMessage, "bytes_read=") {
			t.Errorf("diagnostic error_message missing safe metadata: %q", result.Diagnostics.ErrorMessage)
		}
	}
}

func TestExecJumpServerParseFailureHidesRawOutput(t *testing.T) {
	srv := startFakeJumpServer(t, fakeJumpServerOpts{
		expectedUser: "alice@ops@asset-host",
		password:     "testpass",
		respond: func(wrapper string) string {
			nonce := extractFakeJumpServerNonce(wrapper)
			// DONE is present so reading completes, but BEGIN/OUT_END are
			// malformed, exercising the parse-failure branch.
			return "\r\nTOP_SECRET_OUTPUT\r\n" + jumpServerMarker("DONE", nonce) + "\r\n"
		},
	})
	cfg := &types.ServerConfig{
		ID:   "js",
		Host: "127.0.0.1",
		Port: portFromAddr(srv.addr),
		User: "alice",
		Auth: types.AuthConfig{
			Method:            types.AuthPassword,
			EncryptedPassword: "testpass",
		},
		JumpServer: &types.JumpServerConfig{Asset: "asset-host", SystemUser: "ops"},
	}
	result, err := ExecWithOptions(context.Background(), cfg, "true", ExecOptions{Timeout: 3 * time.Second})
	if err == nil || !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("ExecWithOptions error = %v, want ErrSessionClosed", err)
	}
	if strings.Contains(err.Error(), "TOP_SECRET_OUTPUT") {
		t.Errorf("error leaked raw output: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "bytes_read=") || !strings.Contains(err.Error(), "done:true") {
		t.Errorf("error = %q, want safe metadata with done:true", err.Error())
	}
	if result.ExitCode != -1 || result.Stdout != "" || result.Stderr != "" {
		t.Errorf("result = %+v, want empty output and exit -1", result)
	}
	if result.Diagnostics == nil || strings.Contains(result.Diagnostics.ErrorMessage, "TOP_SECRET_OUTPUT") {
		t.Errorf("diagnostics = %+v, want safe error message", result.Diagnostics)
	}
}

func TestExecJumpServerPrepareFailed(t *testing.T) {
	srv := startFakeJumpServer(t, fakeJumpServerOpts{
		expectedUser: "alice@ops@asset-host",
		password:     "testpass",
		respond: func(wrapper string) string {
			nonce := extractFakeJumpServerNonce(wrapper)
			return "\r\n" + jumpServerMarker("PREP_FAIL", nonce) + "\r\n" +
				jumpServerMarker("DONE", nonce) + "\r\n"
		},
	})
	cfg := &types.ServerConfig{
		ID:   "js",
		Host: "127.0.0.1",
		Port: portFromAddr(srv.addr),
		User: "alice",
		Auth: types.AuthConfig{
			Method:            types.AuthPassword,
			EncryptedPassword: "testpass",
		},
		JumpServer: &types.JumpServerConfig{Asset: "asset-host", SystemUser: "ops"},
	}
	const command = "echo SHOULD_NOT_RUN"
	result, err := ExecWithOptions(context.Background(), cfg, command, ExecOptions{Timeout: 3 * time.Second})
	if err == nil || !errors.Is(err, ErrJumpServerPrepare) {
		t.Fatalf("ExecWithOptions error = %v, want ErrJumpServerPrepare", err)
	}
	if kind, retry := ClassifyError(err); kind != types.ErrKindProtocol || retry {
		t.Errorf("ClassifyError = (%q, %v), want (protocol_error, false)", kind, retry)
	}
	if strings.Contains(err.Error(), "SHOULD_NOT_RUN") || strings.Contains(err.Error(), "__SSH_SKILL") {
		t.Errorf("error leaked command or raw output: %q", err.Error())
	}
	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", result.ExitCode)
	}
	if result.Stdout != "" || result.Stderr != "" {
		t.Errorf("Stdout/Stderr = %q/%q, want empty", result.Stdout, result.Stderr)
	}
	if result.Diagnostics == nil || result.Diagnostics.Stage != "session" || result.Diagnostics.ErrorKind != types.ErrKindProtocol {
		t.Errorf("Diagnostics = %+v, want stage session and protocol_error", result.Diagnostics)
	}
	if result.Diagnostics != nil && (strings.Contains(result.Diagnostics.ErrorMessage, "SHOULD_NOT_RUN") || !strings.Contains(result.Diagnostics.ErrorMessage, "prepare")) {
		t.Errorf("diagnostics error_message = %q, want fixed safe text", result.Diagnostics.ErrorMessage)
	}
}

func TestValidateJumpServerCommand(t *testing.T) {
	valid := []string{
		"echo ok",
		"echo a\necho b",
		"cat <<'EOF'\nhello\nEOF",
		`printf '%s\n' "a b" 'c\''`,
		"printf '你好\\n'",
		"printf 'x'\n",
		":",
	}
	for _, cmd := range valid {
		if err := validateJumpServerCommand(cmd); err != nil {
			t.Errorf("validateJumpServerCommand(%q) = %v, want nil", cmd, err)
		}
	}

	rejected := []struct {
		name string
		cmd  string
		want string
	}{
		{"tab", "echo\tSECRET_COMMAND_TEXT", "TAB"},
		{"cr", "echo\rSECRET_COMMAND_TEXT", "carriage return"},
		{"etx", "echo\x03SECRET_COMMAND_TEXT", "ETX"},
		{"eot", "echo\x04SECRET_COMMAND_TEXT", "EOT"},
		{"esc", "echo\x1bSECRET_COMMAND_TEXT", "ESC"},
		{"del", "echo\x7fSECRET_COMMAND_TEXT", "DEL"},
		{"nul", "echo\x00SECRET_COMMAND_TEXT", "NUL"},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			err := validateJumpServerCommand(tc.cmd)
			if err == nil || !errors.Is(err, ErrConfigInvalid) {
				t.Fatalf("validateJumpServerCommand error = %v, want ErrConfigInvalid", err)
			}
			if !strings.Contains(err.Error(), "byte offset") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want offset and %q category", err, tc.want)
			}
			if strings.Contains(err.Error(), "SECRET_COMMAND_TEXT") {
				t.Errorf("error leaked command plaintext: %q", err.Error())
			}
		})
	}

	// Boundary: compute the largest single-line command that still fits using
	// the same fixed-length placeholder nonce.
	placeholder := strings.Repeat("0", jumpServerNonceHexLen)
	overhead := len(buildJumpServerExecWrapper("", placeholder))
	maxCommand := jumpServerMaxWrapperLineBytes - overhead
	if maxCommand <= 0 {
		t.Fatalf("wrapper overhead %d leaves no room in %d bytes", overhead, jumpServerMaxWrapperLineBytes)
	}
	if got := len(buildJumpServerExecWrapper(strings.Repeat("a", maxCommand), placeholder)); got != jumpServerMaxWrapperLineBytes {
		t.Fatalf("boundary wrapper length = %d, want %d", got, jumpServerMaxWrapperLineBytes)
	}
	if err := validateJumpServerCommand(strings.Repeat("a", maxCommand)); err != nil {
		t.Errorf("max-length command rejected: %v", err)
	}
	err := validateJumpServerCommand(strings.Repeat("a", maxCommand+1))
	if err == nil || !errors.Is(err, ErrConfigInvalid) {
		t.Fatalf("overlong command error = %v, want ErrConfigInvalid", err)
	}
	if !strings.Contains(err.Error(), "PTY line limit") || !strings.Contains(err.Error(), strconv.Itoa(jumpServerMaxWrapperLineBytes)) {
		t.Errorf("overlong error = %q, want limit details", err.Error())
	}
	if strings.Contains(err.Error(), strings.Repeat("a", 20)) {
		t.Errorf("overlong error leaked command text: %q", err.Error())
	}
	// Previously measured overlong command sizes (4/16/64 KiB) must be rejected.
	for _, size := range []int{4 << 10, 16 << 10, 64 << 10} {
		cmd := strings.Repeat("x", size)
		if err := validateJumpServerCommand(cmd); err == nil || !errors.Is(err, ErrConfigInvalid) {
			t.Errorf("%d-byte command error = %v, want ErrConfigInvalid", size, err)
		} else if !strings.Contains(err.Error(), "PTY line limit") {
			t.Errorf("%d-byte command error = %q, want PTY line limit", size, err)
		}
	}
}

func TestExecJumpServerRejectsBeforeConnecting(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	var accepts int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			atomic.AddInt32(&accepts, 1)
			_ = conn.Close()
		}
	}()

	cfg := &types.ServerConfig{
		ID:         "js",
		Host:       "127.0.0.1",
		Port:       ln.Addr().(*net.TCPAddr).Port,
		User:       "alice",
		Auth:       types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
		JumpServer: &types.JumpServerConfig{Asset: "asset-host", SystemUser: "ops"},
	}

	commands := []string{
		"echo\tSECRET_COMMAND_TEXT",
		strings.Repeat("x", 4000) + "SECRET_COMMAND_TEXT",
		strings.Repeat("x", 4<<10),
		strings.Repeat("x", 16<<10),
		strings.Repeat("x", 64<<10),
	}
	for _, command := range commands {
		result, execErr := ExecWithOptions(context.Background(), cfg, command, ExecOptions{Timeout: time.Second})
		if execErr == nil || !errors.Is(execErr, ErrConfigInvalid) {
			t.Fatalf("ExecWithOptions error = %v, want ErrConfigInvalid", execErr)
		}
		if kind, retry := ClassifyError(execErr); kind != types.ErrKindConfigInvalid || retry {
			t.Errorf("ClassifyError = (%q, %v), want (config_invalid, false)", kind, retry)
		}
		if strings.Contains(execErr.Error(), "SECRET_COMMAND_TEXT") {
			t.Errorf("error leaked command plaintext: %q", execErr.Error())
		}
		if result.ExitCode != -1 || result.Stdout != "" || result.Stderr != "" {
			t.Errorf("result = %+v, want empty output and exit -1", result)
		}
		if result.Diagnostics == nil || result.Diagnostics.ErrorKind != types.ErrKindConfigInvalid || result.Diagnostics.Stage != "session" {
			t.Errorf("diagnostics = %+v, want config_invalid at session stage", result.Diagnostics)
		}
	}
	if got := atomic.LoadInt32(&accepts); got != 0 {
		t.Errorf("gateway accepted %d connection(s), want 0 for rejected commands", got)
	}
}

func TestTestJumpServerSuccess(t *testing.T) {
	const (
		loginUser  = "alice"
		systemUser = "ops"
		asset      = "asset-host"
		password   = "testpass"
	)
	var sawProbe int32
	srv := startFakeJumpServer(t, fakeJumpServerOpts{
		expectedUser: loginUser + "@" + systemUser + "@" + asset,
		password:     password,
		respond: func(wrapper string) string {
			if strings.Contains(wrapper, "( eval ':' )") {
				atomic.AddInt32(&sawProbe, 1)
			}
			nonce := extractFakeJumpServerNonce(wrapper)
			return fakePTYOutput(nonce, "", "", 0)
		},
	})
	cfg := &types.ServerConfig{
		ID:         "js",
		Host:       "127.0.0.1",
		Port:       portFromAddr(srv.addr),
		User:       loginUser,
		Auth:       types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: password},
		JumpServer: &types.JumpServerConfig{Asset: asset, SystemUser: systemUser},
	}

	result, err := TestJumpServer(context.Background(), cfg, JumpServerTestOptions{
		Timeout: 3 * time.Second,
		Connect: ConnectOptions{ConnectTimeout: 2 * time.Second},
	})
	if err != nil {
		t.Fatalf("TestJumpServer: %v", err)
	}
	if result == nil || !result.OK {
		t.Fatalf("result = %+v, want OK", result)
	}
	if result.Mode != types.ModeJumpServer || result.TargetAsset != asset || result.TargetSystemUser != systemUser {
		t.Errorf("result display fields = %+v, want jumpserver %s/%s", result, asset, systemUser)
	}
	if result.Diagnostics == nil || result.Diagnostics.Stage != "completed" || result.Diagnostics.ErrorKind != "" {
		t.Errorf("diagnostics = %+v, want completed without error", result.Diagnostics)
	}
	if got := atomic.LoadInt32(&sawProbe); got != 1 {
		t.Errorf("probe wrappers observed = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&srv.ptyReqs); got != 1 {
		t.Errorf("pty requests = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&srv.shellReqs); got != 1 {
		t.Errorf("shell requests = %d, want 1", got)
	}
}

func jumpServerTestConfig(srv *fakeJumpServer, password string) *types.ServerConfig {
	return &types.ServerConfig{
		ID:         "js",
		Host:       "127.0.0.1",
		Port:       portFromAddr(srv.addr),
		User:       "alice",
		Auth:       types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: password},
		JumpServer: &types.JumpServerConfig{Asset: "asset-host", SystemUser: "ops"},
	}
}

func TestTestJumpServerProbeTimeout(t *testing.T) {
	srv := startFakeJumpServer(t, fakeJumpServerOpts{
		expectedUser: "alice@ops@asset-host",
		password:     "testpass",
		hangShell:    true,
	})
	cfg := jumpServerTestConfig(srv, "testpass")
	start := time.Now()
	result, err := TestJumpServer(context.Background(), cfg, JumpServerTestOptions{
		Timeout: 300 * time.Millisecond,
		Connect: ConnectOptions{ConnectTimeout: time.Second},
	})
	if err == nil || !errors.Is(err, ErrCommandTimeout) {
		t.Fatalf("TestJumpServer error = %v, want ErrCommandTimeout", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("timeout took %v, want bounded near 300ms", elapsed)
	}
	if kind, retry := ClassifyError(err); kind != types.ErrKindNetworkTimeout || !retry {
		t.Errorf("ClassifyError = (%q, %v), want (network_timeout, true)", kind, retry)
	}
	if result == nil || result.OK {
		t.Fatalf("result = %+v, want OK=false", result)
	}
	if result.Diagnostics == nil || result.Diagnostics.Stage != "session" || result.Diagnostics.ErrorKind != types.ErrKindNetworkTimeout {
		t.Errorf("diagnostics = %+v, want stage session and network_timeout", result.Diagnostics)
	}
}

func TestTestJumpServerConnectTimeoutAndRetry(t *testing.T) {
	t.Run("connect timeout", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer ln.Close()
		var connsMu sync.Mutex
		var conns []net.Conn
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				connsMu.Lock()
				conns = append(conns, conn)
				connsMu.Unlock()
			}
		}()
		defer func() {
			connsMu.Lock()
			for _, c := range conns {
				_ = c.Close()
			}
			connsMu.Unlock()
		}()

		cfg := &types.ServerConfig{
			ID:         "js",
			Host:       "127.0.0.1",
			Port:       ln.Addr().(*net.TCPAddr).Port,
			User:       "alice",
			Auth:       types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "testpass"},
			JumpServer: &types.JumpServerConfig{Asset: "asset-host", SystemUser: "ops"},
		}
		result, err := TestJumpServer(context.Background(), cfg, JumpServerTestOptions{
			Connect: ConnectOptions{
				ConnectTimeout: 100 * time.Millisecond,
				Retry:          RetryConfig{MaxAttempts: 1, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond},
			},
		})
		if err == nil {
			t.Fatal("TestJumpServer succeeded against a silent listener")
		}
		if kind, _ := ClassifyError(err); kind != types.ErrKindNetworkTimeout {
			t.Errorf("ClassifyError = %q, want network_timeout (err=%v)", kind, err)
		}
		if result == nil || result.OK {
			t.Fatalf("result = %+v, want OK=false", result)
		}
		if result.Diagnostics == nil || result.Diagnostics.ErrorKind != types.ErrKindNetworkTimeout || result.Diagnostics.Stage != "connect" {
			t.Errorf("diagnostics = %+v, want stage connect and network_timeout", result.Diagnostics)
		}
	})

	t.Run("connect retry succeeds", func(t *testing.T) {
		srv := startFakeJumpServer(t, fakeJumpServerOpts{
			expectedUser: "alice@ops@asset-host",
			password:     "testpass",
			failFirst:    1,
			respond: func(wrapper string) string {
				nonce := extractFakeJumpServerNonce(wrapper)
				return fakePTYOutput(nonce, "", "", 0)
			},
		})
		cfg := jumpServerTestConfig(srv, "testpass")
		result, err := TestJumpServer(context.Background(), cfg, JumpServerTestOptions{
			Timeout: 3 * time.Second,
			Connect: ConnectOptions{
				ConnectTimeout: time.Second,
				Retry:          RetryConfig{MaxAttempts: 2, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond},
			},
		})
		if err != nil {
			t.Fatalf("TestJumpServer retry: %v", err)
		}
		if result.Diagnostics == nil || result.Diagnostics.RetryCount != 1 {
			t.Errorf("diagnostics = %+v, want RetryCount=1", result.Diagnostics)
		}
		if got := atomic.LoadInt32(&srv.connectAttempts); got != 2 {
			t.Errorf("connect attempts = %d, want 2", got)
		}
	})
}

func TestTestJumpServerAuthFailedAndProbeExit(t *testing.T) {
	t.Run("auth failed", func(t *testing.T) {
		srv := startFakeJumpServer(t, fakeJumpServerOpts{
			expectedUser: "alice@ops@asset-host",
			password:     "testpass",
		})
		cfg := jumpServerTestConfig(srv, "wrongpass")
		result, err := TestJumpServer(context.Background(), cfg, JumpServerTestOptions{
			Connect: ConnectOptions{ConnectTimeout: time.Second},
		})
		if err == nil || !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("TestJumpServer error = %v, want ErrAuthFailed", err)
		}
		if kind, _ := ClassifyError(err); kind != types.ErrKindAuthFailed {
			t.Errorf("ClassifyError = %q, want auth_failed", kind)
		}
		if result == nil || result.OK {
			t.Fatalf("result = %+v, want OK=false", result)
		}
		if result.Diagnostics == nil || result.Diagnostics.ErrorKind != types.ErrKindAuthFailed || result.Diagnostics.Stage != "connect" {
			t.Errorf("diagnostics = %+v, want auth_failed at connect", result.Diagnostics)
		}
		if got := atomic.LoadInt32(&srv.ptyReqs); got != 0 {
			t.Errorf("pty requests = %d, want 0", got)
		}
		if got := atomic.LoadInt32(&srv.shellReqs); got != 0 {
			t.Errorf("shell requests = %d, want 0", got)
		}
		if strings.Contains(err.Error(), "wrongpass") {
			t.Errorf("error leaked password: %v", err)
		}
	})

	t.Run("probe non-zero exit", func(t *testing.T) {
		srv := startFakeJumpServer(t, fakeJumpServerOpts{
			expectedUser: "alice@ops@asset-host",
			password:     "testpass",
			respond: func(wrapper string) string {
				nonce := extractFakeJumpServerNonce(wrapper)
				return fakePTYOutput(nonce, "", "", 3)
			},
		})
		cfg := jumpServerTestConfig(srv, "testpass")
		result, err := TestJumpServer(context.Background(), cfg, JumpServerTestOptions{
			Timeout: 3 * time.Second,
			Connect: ConnectOptions{ConnectTimeout: time.Second},
		})
		if err == nil || !errors.Is(err, ErrJumpServerProbe) {
			t.Fatalf("TestJumpServer error = %v, want ErrJumpServerProbe", err)
		}
		if kind, retry := ClassifyError(err); kind != types.ErrKindProtocol || retry {
			t.Errorf("ClassifyError = (%q, %v), want (protocol_error, false)", kind, retry)
		}
		if result == nil || result.OK {
			t.Fatalf("result = %+v, want OK=false", result)
		}
		if result.Diagnostics == nil || result.Diagnostics.Stage != "session" || result.Diagnostics.ErrorKind != types.ErrKindProtocol {
			t.Errorf("diagnostics = %+v, want stage session and protocol_error", result.Diagnostics)
		}
	})
}
