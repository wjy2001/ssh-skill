package ssh

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"ssh-skill/internal/types"
)

// Synthetic PTY fixtures for SSH and CLI tests. Send each page only after its request.
const (
	fakeKoKoMenu  = "JumpServer demo\r\n\x1b[32mp\x1b[0m - list assets\r\nOpt> \x1b[5D\x1b[KOpt> "
	fakeKoKoPage  = "ID | Hostname | IP | Comment\r\n71 | demo-web | 192.0.2.10 | demo\r\nPage: 1, Page Size: 10, Total Pages: 1, Total Count: 1\r\n[Host]> "
	fakeKoKoFirst = "ID | 主机名 | IP\r\n42 | 测试甲 | 192.0.2.11\r\n页码：1，每页行数：1，总页数：2，总数：2\r\n下一页 n\r\n[Host]> "
	fakeKoKoLast  = "ID | 主机名 | IP\r\n42 | 测试乙 | 192.0.2.12\r\n页码：2，每页行数：1，总页数：2，总数：2\r\n[Host]> "
)

func runSyntheticMenu(frames ...string) ([]types.JumpServerAsset, string, error) {
	var parts []io.Reader
	for _, f := range frames {
		parts = append(parts, strings.NewReader(f))
	}
	var sent bytes.Buffer
	rows, e := queryMenu(io.MultiReader(parts...), &sent)
	return rows, sent.String(), e
}

func TestKoKoMenu(t *testing.T) {
	rows, sent, e := runSyntheticMenu(fakeKoKoMenu, fakeKoKoPage)
	if e != nil || sent != "p\r" || len(rows) != 1 || rows[0].Name != "demo-web" {
		t.Fatal(rows, sent, e)
	}
	rows, sent, e = runSyntheticMenu("JumpServer\r\np 显示资产\r\nOp", "t> ", strings.TrimSuffix(fakeKoKoFirst, "> "), "> ", fakeKoKoLast)
	if e != nil || sent != "p\rn\r" || len(rows) != 2 || rows[1].IP != "192.0.2.12" {
		t.Fatal(rows, sent, e)
	}
}

func TestKoKoMenuRejectsUnsafeFrames(t *testing.T) {
	for _, m := range []string{"shell$ ", "Opt> ", "JumpServer\np list assets\n$ ", "JumpServer\np list assets\nOpt>", "JumpServer\np list assets\nshell$ \rOpt> ", fakeKoKoMenu + "\n$ "} {
		if _, sent, e := runSyntheticMenu(m); e == nil || sent != "" {
			t.Fatal("unexpected menu write")
		}
	}
	for _, change := range [][2]string{{"[Host]> ", "$ "}, {"[Host]> ", "Opt> "}, {"下一页 n", ""}, {"页码：1", "页码：2"}, {"总页数：2", "总页数：1"}, {"每页行数：1", "每页行数：0"}, {"测试甲", "bad..."}, {"测试甲", "bad…"}, {"测试甲", "bad#x"}, {"测试甲", "bad@x"}, {"测试甲", "bad\x00x"}, {"测试甲", "bad\x1b[2Dx"}, {"192.0.2.11", "192.0..."}, {"42 |", "42 extra |"}, {"42 |", "42 | x | 192.0.2.10\n42 |"}, {"IP", "unknown"}} {
		rows, sent, e := runSyntheticMenu(fakeKoKoMenu, strings.ReplaceAll(fakeKoKoFirst, change[0], change[1]))
		if rows != nil || sent != "p\r" || !errors.Is(e, ErrSessionClosed) || strings.Contains(e.Error(), "bad") {
			t.Fatal(change, sent, e)
		}
	}
	for _, last := range []string{fakeKoKoFirst, strings.ReplaceAll(fakeKoKoLast, "：2", "：3"), strings.Replace(fakeKoKoLast, "总数：2", "总数：3", 1), "$ "} {
		if rows, sent, e := runSyntheticMenu(fakeKoKoMenu, fakeKoKoFirst, last); rows != nil || e == nil || sent != "p\rn\r" {
			t.Fatal(rows, sent, e)
		}
	}
}

func TestResolveJumpServerAsset(t *testing.T) {
	a := types.JumpServerAsset{Name: "demo", IP: "192.0.2.8"}
	for _, q := range []string{a.Name, a.IP} {
		if got, e := ResolveJumpServerAsset([]types.JumpServerAsset{a}, q); e != nil || got != a {
			t.Fatal(got, e)
		}
	}
	for _, q := range []string{"1", "dem", "DEMO", "demo ", "demo\n", "demo#x", "demo@x", "demo…", ""} {
		if _, e := ResolveJumpServerAsset([]types.JumpServerAsset{a}, q); e == nil {
			t.Fatal(q)
		}
	}
	for _, b := range []types.JumpServerAsset{a, {Name: a.Name, IP: "192.0.2.9"}, {Name: "other", IP: a.IP}, {Name: a.IP, IP: "192.0.2.9"}} {
		for _, q := range []string{a.Name, a.IP} {
			if _, e := ResolveJumpServerAsset([]types.JumpServerAsset{a, b}, q); e == nil {
				t.Fatal(b, q)
			}
		}
	}
}

func TestKoKoGatewayGuardAndTimeout(t *testing.T) {
	for _, u := range []string{"a@b@c", "a#b#c", "a@b#c", "a\rb", ""} {
		if _, e := ListJumpServerAssets(context.Background(), &types.ServerConfig{KnownHostsPath: "unused", User: u}, ConnectOptions{}); !errors.Is(e, ErrConfigInvalid) {
			t.Fatal(e)
		}
	}
	s := startFakeJumpServer(t, fakeJumpServerOpts{expectedUser: "demo", password: "example", hangShell: true})
	host, p, _ := net.SplitHostPort(s.addr)
	port, _ := strconv.Atoi(p)
	cfg := types.ServerConfig{Host: host, Port: port, User: "demo", Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "example"}, KnownHostsPath: filepath.Join(t.TempDir(), "known_hosts")}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, e := ListJumpServerAssets(ctx, &cfg, ConnectOptions{}); !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal(e)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.users) != 1 || s.users[0] != "demo" {
		t.Fatal("expected one plain login")
	}
}
