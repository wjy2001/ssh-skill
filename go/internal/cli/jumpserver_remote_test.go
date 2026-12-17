package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"ssh-skill/internal/ssh"
	"ssh-skill/internal/types"
)

func gatewayFixture(t *testing.T) *App {
	t.Helper()
	withTempConfigDir(t)
	app, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := encryptField(app.VaultKey, "fixture-login-password")
	if err != nil {
		t.Fatal(err)
	}
	g := types.JumpServerEntry{ID: "gw", Host: "127.0.0.1", Port: closedPort(t), User: "alice", Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: ciphertext}}
	app.Vault.JumpServers = append(app.Vault.JumpServers, g)
	g.ID, g.APIURL = "api", "https://127.0.0.1:8443"
	app.Vault.JumpServers = append(app.Vault.JumpServers, g)
	g.ID, g.User = "unsafe", "alice@root@db"
	app.Vault.JumpServers = append(app.Vault.JumpServers, g)
	app.Vault.Servers = []types.ServerConfig{{ID: "unsafe", Host: g.Host, Port: g.Port, User: g.User, Auth: g.Auth, JumpServer: &types.JumpServerConfig{Asset: "db", SystemUser: "root"}}}
	if err := app.Save(); err != nil {
		t.Fatal(err)
	}
	return app
}

func gatewayJSON(t *testing.T, ok bool, run func() error) string {
	t.Helper()
	var err error
	stdout, stderr := captureBoth(t, func() { err = run() })
	var env jsonEnvelope
	if stderr != "" || json.Unmarshal([]byte(stdout), &env) != nil || env.OK != ok || (err == nil) != ok || (!ok && (!IsReported(err) || env.Error == "")) || strings.Contains(stdout, "fixture-login-password") {
		t.Fatalf("unexpected gateway output or error: %v", err)
	}
	return stdout
}

func TestGatewayRemoteValidation(t *testing.T) {
	dir := withTempConfigDir(t)
	for _, action := range []string{"assets", "accounts", "test", "exec"} {
		out := captureStdout(t, func() {
			if err := Run([]string{"ssh-skill", "jumpserver", action, "--help"}); err != nil {
				t.Fatal(err)
			}
		})
		if !strings.Contains(out, "jumpserver "+action) || !strings.Contains(out, "-json") {
			t.Fatal(out)
		}
	}
	for _, args := range [][]string{
		{"assets"}, {"accounts", "--id", "gw"}, {"accounts", "--id", "gw", "--asset", "private-db", "--user", "private-user"},
		{"test", "--id", "gw", "--asset", "private-db"}, {"test", "--id", "gw", "--asset", "private-db", "--user", "bad#user"},
		{"test", "--id", "gw", "--asset", "private-db", "--user", "bad@user"}, {"test", "--id", "gw", "--asset", "private-db", "--user", "bad\nuser"},
		{"assets", "--id", "gw", "--timeout", "-1"}, {"assets", "--id", "gw", "--connect-timeout", "-1"},
		{"exec", "--id", "gw", "--asset", "private-db", "--user", "private-user", "--command", "echo\tbad"},
		{"exec", "--id", "gw", "--asset", "private-db", "--user", "private-user", "--command", strings.Repeat("a", 4000)},
	} {
		out := gatewayJSON(t, false, func() error { return Run(append(append([]string{"ssh-skill", "jumpserver"}, args...), "--json")) })
		if strings.Contains(out, "private-") || !strings.Contains(out, "config_invalid") {
			t.Fatal(out)
		}
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("validation touched vault")
	}
}

func TestGatewayAssetsAndResolution(t *testing.T) {
	app := gatewayFixture(t)
	before, err := os.ReadFile(app.VaultPath)
	if err != nil {
		t.Fatal(err)
	}
	rows := []types.JumpServerAsset{{Name: "Web", IP: "192.0.2.1"}, {Name: "DB", IP: "192.0.2.2"}}
	calls := 0
	list := func(ctx context.Context, cfg *types.ServerConfig, opts ssh.ConnectOptions) ([]types.JumpServerAsset, error) {
		calls++
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 30*time.Second || opts.Retry.MaxAttempts != 1 || cfg.JumpServer != nil || cfg.KnownHostsPath != ssh.ComputeKnownHostsPath(app.VaultPath) || cfg.Auth.EncryptedPassword != "fixture-login-password" || cfg.User != "alice" || cfg.Port != app.Vault.JumpServers[0].Port {
			t.Fatal("invalid discovery login or budget")
		}
		return rows, nil
	}
	for _, tc := range []struct{ search, want string }{{"eb", "Web"}, {"2.2", "DB"}, {"missing", `"result": []`}} {
		out := gatewayJSON(t, true, func() error {
			return jumpServerRemote("assets", []string{"--id", "gw", "--search", tc.search, "--json"}, list)
		})
		if !strings.Contains(out, tc.want) {
			t.Fatal(out)
		}
	}
	text := captureStdout(t, func() {
		if err := jumpServerRemote("assets", []string{"--id", "gw", "--search", "Web"}, list); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(text, "192.0.2.1") || strings.Contains(text, "192.0.2.2") {
		t.Fatal(text)
	}
	rows[1].IP = rows[0].IP
	for _, action := range []string{"test", "exec"} {
		args := []string{"--id", "gw", "--asset", "Web", "--user", "ops", "--json"}
		if action == "exec" {
			args = append(args, "--command", "true")
		}
		out := gatewayJSON(t, false, func() error { return jumpServerRemote(action, args, list) })
		if !strings.Contains(out, "ambiguous") {
			t.Fatal(out)
		}
	}
	if calls != 6 {
		t.Fatal("did not refresh authorized assets")
	}
	after, err := os.ReadFile(app.VaultPath)
	if err != nil || string(before) != string(after) {
		t.Fatal("vault modified")
	}
}

func TestGatewayAccounts(t *testing.T) {
	gatewayFixture(t)
	calls := 0
	list := func(ctx context.Context, host, origin, user, password, asset string) ([]types.JumpServerAccount, error) {
		calls++
		if host != "127.0.0.1" || origin != "https://127.0.0.1:8443" || user != "alice" || password != "fixture-login-password" || asset != "DB" {
			t.Fatal("wrong API arguments")
		}
		if calls == 3 {
			return nil, errors.New("JumpServer API returned HTTP 403")
		}
		return []types.JumpServerAccount{{ID: "uid", Name: "Operations", Username: "ops", Protocol: "ssh"}}, nil
	}
	for _, id := range []string{"gw", "unsafe"} {
		out := gatewayJSON(t, false, func() error { return jumpServerAccounts([]string{"--id", id, "--asset", "DB", "--json"}, list) })
		if calls != 0 || (id == "gw" && !strings.Contains(out, "--api-url")) {
			t.Fatal(out)
		}
	}
	args := []string{"--id", "api", "--asset", "DB"}
	run := func() error { return jumpServerAccounts(append(args, "--json"), list) }
	if out := gatewayJSON(t, true, run); !strings.Contains(out, `"username": "ops"`) {
		t.Fatal(out)
	}
	text := captureStdout(t, func() {
		if err := jumpServerAccounts(args, list); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(text, "Operations") || !strings.Contains(text, "ops") {
		t.Fatal(text)
	}
	if out := gatewayJSON(t, false, run); !strings.Contains(out, "403") {
		t.Fatal(out)
	}
	for _, args := range [][]string{{"--from-server", "unsafe"}, {"--host", "example.com", "--user", "alice#root#db", "--auth-type", "password", "--password-stdin"}} {
		withStdin(t, "fixture\n", func() {
			if err := addJumpServer(append([]string{"--id", "new"}, args...)); err == nil || !strings.Contains(err.Error(), "plain JumpServer login") {
				t.Fatal("accepted unsafe login")
			}
		})
	}
}

func TestGatewayExpiredDiscoveryStopsBeforeExecution(t *testing.T) {
	app := gatewayFixture(t)
	calls := 0
	list := func(ctx context.Context, cfg *types.ServerConfig, opts ssh.ConnectOptions) ([]types.JumpServerAsset, error) {
		calls++
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > time.Second || opts.ConnectTimeout != 2*time.Second || opts.Retry.MaxAttempts != 1 {
			t.Fatal("discovery ignored timeout or retry policy")
		}
		<-ctx.Done()
		return []types.JumpServerAsset{{Name: "Web", IP: "192.0.2.1"}}, nil
	}
	out := gatewayJSON(t, false, func() error {
		return jumpServerRemote("exec", []string{"--id", "gw", "--asset", "Web", "--user", "ops", "--command", "true", "--timeout", "1", "--connect-timeout", "2", "--json"}, list)
	})
	if calls != 1 || !strings.Contains(out, "network_timeout") || strings.Contains(out, "server_id") {
		t.Fatal(out)
	}
	if _, err := os.Stat(app.ConfigDir + string(os.PathSeparator) + "audit.log"); !os.IsNotExist(err) {
		t.Fatal("expired discovery reached execution")
	}
}

func TestGatewayDynamicAudit(t *testing.T) {
	app := gatewayFixture(t)
	asset := types.JumpServerAsset{Name: "private-db", IP: "192.0.2.8"}
	list := func(ctx context.Context, cfg *types.ServerConfig, opts ssh.ConnectOptions) ([]types.JumpServerAsset, error) {
		return []types.JumpServerAsset{asset}, nil
	}
	for _, action := range []string{"exec", "test"} {
		args := []string{"--id", "gw", "--asset", asset.Name, "--user", "private-user", "--timeout", "1", "--json"}
		if action == "exec" {
			args = append(args, "--command", "true")
		}
		out := gatewayJSON(t, false, func() error { return jumpServerRemote(action, args, list) })
		if strings.Contains(out, "private-") || strings.Contains(out, asset.IP) {
			t.Fatal("failed operation exposed target")
		}
	}
	entries := readAuditEntries(t, app.ConfigDir)
	if len(entries) != 2 || entries[0].Action != "exec" || entries[1].Action != "test" || entries[0].ServerID != entries[1].ServerID || !strings.HasPrefix(entries[0].ServerID, "jumpserver:gw:") {
		t.Fatal("incorrect dynamic audit identity")
	}
	data, _ := json.Marshal(entries)
	if strings.Contains(string(data), "private-") || strings.Contains(string(data), asset.IP) {
		t.Fatal("audit exposed target")
	}
	other, err := gatewayTarget(&types.ServerConfig{ID: "gw"}, asset, "other")
	if err != nil || other.ID == entries[0].ServerID || other.JumpServer.Asset != asset.IP || other.JumpServer.SystemUser != "other" {
		t.Fatal("wrong dynamic target")
	}
}
