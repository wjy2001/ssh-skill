package cli

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"ssh-skill/internal/types"
)

func TestGatewayLifecycle(t *testing.T) {
	withTempConfigDir(t)
	const password = "fixture-password-only"
	run := func(args ...string) string {
		t.Helper()
		var err error
		out, stderr := captureBoth(t, func() { err = Run(append([]string{"ssh-skill"}, args...)) })
		if err != nil || stderr != "" || strings.Contains(out, password) {
			t.Fatalf("%v: unexpected output or failure: %v", args, err)
		}
		return out
	}
	load := func() *App {
		t.Helper()
		a, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	withStdin(t, password+"\r\n", func() {
		run("jumpserver", "add", "--id", "gateway", "--host", "gateway.example.com", "--name", "Office", "--user", "alice", "--auth-type", "password", "--password-stdin")
	})
	a := load()
	if len(a.Vault.JumpServers) != 1 || len(a.Vault.Servers) != 0 || !strings.Contains(run("list"), "No servers") {
		t.Fatal("gateway not isolated")
	}
	if _, err := resolveServer(a, "gateway"); err == nil {
		t.Fatal("--server resolved an independent gateway")
	}
	g := a.Vault.JumpServers[0]
	plain, err := decryptField(a.VaultKey, g.Auth.EncryptedPassword)
	if err != nil || plain != password || g.Port != 2222 {
		t.Fatal("gateway password or port did not round trip")
	}
	withStdin(t, password+"\n", func() {
		run("add", "--id", "legacy", "--host", "legacy.example.com", "--port", "2223", "--user", "bob", "--auth-type", "password", "--password-stdin", "--jumpserver-asset", "asset-id", "--jumpserver-system-user", "ops")
	})
	old := load().Vault.Servers
	run("jumpserver", "add", "--id", "legacy", "--from-server", "legacy", "--api-url", "https://legacy.example.com:8443/")
	a = load()
	if len(a.Vault.JumpServers) != 2 || a.Vault.JumpServers[1].Auth != old[0].Auth || a.Vault.JumpServers[1].Port != 2223 || !reflect.DeepEqual(old, a.Vault.Servers) {
		t.Fatal("import changed legacy data or failed to copy ciphertext")
	}
	if cfg, err := resolveServer(a, "legacy"); err != nil || cfg.JumpServer.Asset != "asset-id" || cfg.Auth.EncryptedPassword != password {
		t.Fatal("legacy resolution changed")
	}
	if a.Vault.JumpServers[1].APIURL != "https://legacy.example.com:8443" {
		t.Fatal("imported API origin did not round trip")
	}
	text := run("jumpserver", "list")
	data := run("jumpserver", "list", "--json")
	for _, forbidden := range []string{g.Auth.EncryptedPassword, old[0].Auth.EncryptedPassword, "encrypted_password", "asset-id", "ops"} {
		if strings.Contains(text+data, forbidden) {
			t.Fatal("gateway list exposed credential or target")
		}
	}
	var result struct {
		OK     bool
		Result []map[string]interface{}
	}
	if json.Unmarshal([]byte(data), &result) != nil || !result.OK || len(result.Result) != 2 || result.Result[0]["auth_type"] != "password" || result.Result[1]["user"] != "bob" || !strings.Contains(text, "gateway.example.com:2222") {
		t.Fatal("invalid gateway summaries")
	}
	if _, present := result.Result[0]["api_url"]; present || result.Result[1]["api_url"] != "https://legacy.example.com:8443" {
		t.Fatal("unexpected optional API origin in list")
	}
	run("jumpserver", "remove", "--id", "legacy")
	if !reflect.DeepEqual(load().Vault.Servers, old) || !strings.Contains(run("list"), "asset-id") {
		t.Fatal("gateway removal affected existing server")
	}
	run("remove", "--id", "legacy")
	run("jumpserver", "remove", "--id", "gateway")
	if !strings.Contains(run("jumpserver", "list", "--json"), `"result": []`) {
		t.Fatal("expected empty JSON array")
	}
}

func TestGatewayRejectsInvalidChanges(t *testing.T) {
	withTempConfigDir(t)
	a, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	a.Vault.Servers = []types.ServerConfig{{ID: "direct", Auth: types.AuthConfig{Method: types.AuthPassword, EncryptedPassword: "fixture"}, Host: "example.com", User: "alice", Port: 22}, {ID: "agent", JumpServer: &types.JumpServerConfig{}, Auth: types.AuthConfig{Method: types.AuthAgent}}}
	a.Vault.JumpServers = []types.JumpServerEntry{{ID: "taken"}}
	legacy := a.Vault.Servers[0]
	legacy.ID = "legacy"
	legacy.JumpServer = &types.JumpServerConfig{Asset: "asset-id", SystemUser: "ops"}
	a.Vault.Servers = append(a.Vault.Servers, legacy)
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(a.VaultPath)
	if err != nil {
		t.Fatal(err)
	}
	const add = "add --id new --host example.com --user alice --auth-type password"
	withStdin(t, "\n", func() {
		if err := Run(append([]string{"ssh-skill", "jumpserver"}, strings.Fields(add+" --password-stdin")...)); err == nil || !strings.Contains(err.Error(), "empty") {
			t.Fatal("expected empty input rejection")
		}
	})
	withStdin(t, "fixture\nfixture\n", func() {
		for _, args := range []string{
			"remove --id direct", "remove", "add --id new --from-server direct", "add --id new --from-server agent",
			"add --id new --from-server missing", "add --id new --from-server direct --from-server legacy",
			"add --id new --from-server legacy --port 2222", "add --id new --from-server legacy --password-stdin",
			"add --id new --from-server legacy --api-url https://other.example.com",
			"add --id new --from-server legacy --api-url https://alice:fixture@example.com",
			add + " --password-stdin --api-url https://other.example.com",
			"add --id new --host example.com --user alice --auth-type key --password-stdin", add,
			add + " --port 0 --password-stdin", add + " --port 65536 --password-stdin", add + " --password=fixture", add + " --jumpserver-asset target",
		} {
			if err := Run(append([]string{"ssh-skill", "jumpserver"}, strings.Fields(args)...)); err == nil || strings.Contains(err.Error(), "fixture") {
				t.Fatalf("unsafe result for %s", args)
			}
		}
	})
	withStdin(t, "fixture\n", func() {
		if err := Run([]string{"ssh-skill", "jumpserver", "add", "--id", "taken", "--host", "example.com", "--user", "alice", "--auth-type", "password", "--password-stdin"}); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatal("expected duplicate rejection")
		}
	})
	after, err := os.ReadFile(a.VaultPath)
	if err != nil || string(before) != string(after) {
		t.Fatal("failed command rewrote vault")
	}
}

func TestGatewayAPIURL(t *testing.T) {
	for _, raw := range []string{"https://example.com", "https://EXAMPLE.com/", "https://example.com:8443/"} {
		if !validGatewayAPIURL(raw, "example.com") {
			t.Errorf("rejected %q", raw)
		}
	}
	if !validGatewayAPIURL("https://[2001:db8::1]:8443", "2001:db8::1") {
		t.Error("rejected IPv6 origin")
	}
	for _, raw := range []string{
		"http://example.com", "//example.com", "https://example.com.evil.invalid", "https://other.example.com",
		"https://user@example.com", "https://@example.com", "https://example.com@other.example.com",
		"https://example.com/api", "https://example.com//", "https://example.com/%2f", "https://example.com?", "https://example.com/?x=1",
		"https://example.com/#", "https://example.com#frag", "https://example.com:", "https://example.com:0", "https://example.com:65536", "https://example.com:bad", "https://[example.com]",
	} {
		if validGatewayAPIURL(raw, "example.com") {
			t.Errorf("accepted %q", raw)
		}
	}
}
