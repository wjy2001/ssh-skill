package ssh

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"ssh-skill/internal/types"
)

func TestCLIJumpServerDynamicGateway(t *testing.T) {
	const (
		login   = "menu-login"
		account = "fixture-account"
		secret  = "Synthetic-gateway-password-7f3a"
		asset   = "fixture-edge"
		ip      = "192.0.2.41"
		direct  = login + "@" + account + "@" + ip
		row     = "1 " + asset + " " + ip
		other   = "2 fixture-other 192.0.2.42"
	)
	bin, dir := buildTestCLI(t), t.TempDir()
	var rows atomic.Value
	rows.Store(row + "\r\n" + other)
	var executions int32
	release := make(chan struct{})
	defer close(release)
	srv := startFakeJumpServer(t, fakeJumpServerOpts{
		menuUser: login, expectedUser: direct, password: secret,
		menu: func(ch io.ReadWriter) {
			io.WriteString(ch, fakeKoKoMenu)
			var cmd [2]byte
			if _, err := io.ReadFull(ch, cmd[:]); err != nil || string(cmd[:]) != "p\r" {
				t.Errorf("menu input %q: %v", cmd, err)
				return
			}
			io.WriteString(ch, "\r\nID Name IP\r\n"+rows.Load().(string)+"\r\nPage: 1, Page size: 10, Total pages: 1, Total: 2\r\n[Host]> ")
			io.Copy(io.Discard, ch)
		},
		respond: func(wrapper string) string {
			atomic.AddInt32(&executions, 1)
			nonce := extractFakeJumpServerNonce(wrapper)
			if strings.Contains(wrapper, "WAIT_ONCE") {
				<-release
				return ""
			}
			if strings.Contains(wrapper, "REMOTE_EXIT") {
				return fakePTYOutput(nonce, "remote-out\n", "remote-err\n", 7)
			}
			return fakePTYOutput(nonce, "", "", 0)
		},
	})
	run := func(want int, stdin string, args ...string) string {
		t.Helper()
		r := runTestCLI(t, bin, dir, stdin, args...)
		if strings.Contains(r.stdout+r.stderr, secret) {
			t.Fatal("password in CLI output")
		}
		if args[0] == "jumpserver" && args[1] == "accounts" && !strings.Contains(strings.ToLower(r.stdout+r.stderr), "api") {
			t.Fatalf("expected missing API configuration: %+v", r)
		}
		if r.exitCode != want {
			t.Fatalf("%v exit=%d want=%d stdout=%q stderr=%q", args, r.exitCode, want, r.stdout, r.stderr)
		}
		return r.stdout
	}
	var wantUsers []string
	check := func(users ...string) {
		t.Helper()
		wantUsers = append(wantUsers, users...)
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if got := atomic.LoadInt32(&srv.connectAttempts); int(got) != len(wantUsers) || strings.Join(srv.users, ",") != strings.Join(wantUsers, ",") {
			t.Fatalf("dials=%d users=%v want %v", got, srv.users, wantUsers)
		}
	}
	run(0, "", "vault", "init")
	run(0, secret+"\n", "jumpserver", "add", "--id", "gw", "--host", "127.0.0.1", "--port", strconv.Itoa(portFromAddr(srv.addr)), "--user", login, "--auth-type", "password", "--password-stdin")
	var gateways struct{ Result []struct{ ID, User string } }
	text := run(0, "", "jumpserver", "list", "--json")
	if json.Unmarshal([]byte(text), &gateways) != nil || len(gateways.Result) != 1 || gateways.Result[0].ID != "gw" || gateways.Result[0].User != login {
		t.Fatalf("gateway list: %s", text)
	}
	if text := run(0, "", "list"); strings.Contains(text, "gw") || strings.Contains(text, login) {
		t.Fatalf("gateway in ordinary list: %s", text)
	}
	run(1, "", "jumpserver", "accounts", "--id", "gw", "--asset", asset)
	run(1, "", "jumpserver", "exec", "--id", "gw", "--asset", asset, "--user", account, "--command", "echo bad\x1b")
	check()
	for _, search := range []string{"", "edge"} {
		args := []string{"jumpserver", "assets", "--id", "gw", "--json"}
		want := 2
		if search != "" {
			args = append(args, "--search", search)
			want = 1
		}
		var assets struct{ Result []types.JumpServerAsset }
		text = run(0, "", args...)
		if json.Unmarshal([]byte(text), &assets) != nil || len(assets.Result) != want || assets.Result[0].Name != asset || assets.Result[0].IP != ip {
			t.Fatalf("assets: %s", text)
		}
		check(login)
	}
	run(0, "", "jumpserver", "test", "--id", "gw", "--asset", ip, "--user", account)
	check(login, direct)
	execArgs := []string{"jumpserver", "exec", "--id", "gw", "--asset", asset, "--user", account, "--json", "--command"}
	text = run(0, "", append(execArgs, "echo REMOTE_EXIT; exit 7")...)
	var result struct {
		Result struct {
			Exit           int `json:"exit_code"`
			Stdout, Stderr string
		}
	}
	if json.Unmarshal([]byte(text), &result) != nil || result.Result.Exit != 7 || result.Result.Stdout != "remote-out\n" || result.Result.Stderr != "remote-err\n" {
		t.Fatalf("remote exit: %s", text)
	}
	check(login, direct)
	// Change the live authorization after a successful exec, retaining the same vault.
	for _, page := range []string{
		"1 fixture-edge-new 192.0.2.43\r\n" + other,
		row + "\r\n2 " + asset + " 192.0.2.42",
		row + "\r\n2 fixture-other " + ip,
		row + "\r\n2 malformed",
	} {
		rows.Store(page)
		run(1, "", append(execArgs, "echo MUST_NOT_RUN")...)
		check(login)
	}
	rows.Store(row + "\r\n" + other)
	text = run(1, "", append(execArgs, "echo WAIT_ONCE", "--timeout", "1")...)
	check(login, direct)
	if !strings.Contains(text, "timeout") || atomic.LoadInt32(&executions) != 3 || atomic.LoadInt32(&srv.ptyReqs) != int32(len(wantUsers)) {
		t.Fatalf("unexpected PTY or replay: %s", text)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{asset, ip, account, secret, "fixture-other", "192.0.2.42", "192.0.2.43", "REMOTE_EXIT", "WAIT_ONCE", "MUST_NOT_RUN"} {
		if strings.Contains(string(raw), s) {
			t.Errorf("plaintext gateway data in audit: %q", s)
		}
	}
	// First 12 SHA-256 bytes of the canonical IP, NUL, and system account.
	const targetID = "jumpserver:gw:51476c25decdd02045df211f"
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d audit entries, want probe, remote exit and timeout", len(lines))
	}
	var entries [3]types.AuditEntry
	for i, action := range []string{"test", "exec", "exec"} {
		e := &entries[i]
		if err := json.Unmarshal([]byte(lines[i]), e); err != nil {
			t.Fatal(err)
		}
		if e.ServerID != targetID || e.Action != action || (action == "exec" && e.Command != "[redacted]") {
			t.Errorf("incorrect audit identity, action or command redaction at entry %d", i)
		}
	}
	if entries[1].ExitCode != 7 || entries[2].ErrorKind != types.ErrKindNetworkTimeout {
		t.Fatalf("audit remote exit=%d timeout=%s", entries[1].ExitCode, entries[2].ErrorKind)
	}
}
