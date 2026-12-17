package jumpserver

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	login     = "/api/v1/authentication/tokens/"
	bearer    = `{"keyword":"Bearer","token":"private-token"}`
	assetID   = "00000000-0000-4000-8000-000000000001"
	assetRow  = `{"id":"` + assetID + `","hostname":"db","ip":"192.0.2.1"}`
	otherRow  = `{"id":"00000000-0000-4000-8000-000000000002","hostname":"web","ip":"192.0.2.2"}`
	usersPath = assetsPath + assetID + "/system-users/"
	sshRow    = `{"id":"00000000-0000-4000-8000-000000000003","name":"Admin","username":"root","protocol":"ssh","actions":["connect"],"password":"private-data"}`
)

func trusted(t *testing.T, h http.HandlerFunc) (string, *x509.CertPool) {
	s := httptest.NewTLSServer(h)
	t.Cleanup(s.Close)
	roots := x509.NewCertPool()
	roots.AddCert(s.Certificate())
	return s.URL, roots
}

func TestValidateAPIURL(t *testing.T) {
	for _, host := range []string{"-gw", "gw-", "a..b", "a_b", "gw.", "999.1.2.3", "gw:443", "[gw]", strings.Repeat("x", 64)} {
		if ValidateAPIURL(host, "https://"+host) == nil {
			t.Errorf("accepted malformed host %s", host)
		}
	}
	for host, raw := range map[string]string{"gw": "https://[gw]", "127.0.0.1": "https://[127.0.0.1]", "::1": "https://::1", "gw.example": "https://gw.example:0443", "host": "https://host:443:443"} {
		if ValidateAPIURL(host, raw) == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, raw := range []string{"http://gw", "https://gw/", "https://gw/x", "https://gw?", "https://gw#", "https://gw#x", "https://gw:0", "https://gw:65536", "https://gw:", "https://user@ gw", "https://user@ gw:443", "https://user@gw", "https://other", "https://gw@other", "https://gw%2F"} {
		if ValidateAPIURL("gw", raw) == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	if ValidateAPIURL("GW", "https://gw:8443") != nil || ValidateAPIURL("::1", "https://[::1]") != nil {
		t.Fatal("valid origin rejected")
	}
}

func TestAccounts(t *testing.T) {
	origin, roots := trusted(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == login {
			var p map[string]string
			if r.TLS == nil || r.Method != "POST" || r.Header.Get("Authorization") != "" || json.NewDecoder(r.Body).Decode(&p) != nil || len(p) != 2 || p["username"] != "alice" || p["password"] != "fixture" {
				t.Error("wrong login")
			}
			fmt.Fprint(w, bearer)
			return
		}
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer private-token" || r.URL.Query().Get("limit") != "100" {
			t.Error("wrong permissions request")
		}
		switch r.URL.Path + r.URL.Query().Get("offset") {
		case assetsPath + "0":
			fmt.Fprintf(w, `{"count":2,"results":[%s],"next":"https://invalid.example"}`, otherRow)
		case assetsPath + "1":
			fmt.Fprintf(w, `{"count":2,"results":[%s]}`, assetRow)
		case usersPath + "0":
			fmt.Fprintf(w, `{"count":2,"results":[%s]}`, strings.NewReplacer("000003", "000004", "ssh", "rdp").Replace(sshRow))
		case usersPath + "1":
			fmt.Fprintf(w, `{"count":2,"results":[%s]}`, sshRow)
		default:
			t.Error("unexpected path or offset")
			w.WriteHeader(404)
		}
	})
	for _, target := range []string{"db", "192.0.2.1", assetID} {
		got, err := accounts(context.Background(), "127.0.0.1", origin, "alice", "fixture", target, roots)
		if err != nil || len(got) != 1 || got[0].Username != "root" {
			t.Fatalf("lookup: %v %v", got, err)
		}
	}
}

func TestAccountPermissions(t *testing.T) {
	for _, tc := range []struct {
		name, old, replacement string
		want                   int
	}{
		{"all", `["connect"]`, `["upload_file","all"]`, 1},
		{"no connect", `["connect"]`, `["upload_file","download_file"]`, 0},
		{"empty", `["connect"]`, `[]`, 0},
		{"missing", "actions", "ignored", -1},
		{"null", `["connect"]`, `null`, -1},
		{"wrong type", `["connect"]`, `"connect"`, -1},
		{"null item", `["connect"]`, `["connect",null]`, -1},
		{"bad id", "000003", `00000\n`, -1},
		{"escape", "Admin", `Admin\u001b[0m`, -1},
		{"C1", "root", `root\u009b`, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin, roots := trusted(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case login:
					fmt.Fprint(w, bearer)
				case assetsPath:
					fmt.Fprint(w, "["+assetRow+"]")
				case usersPath:
					fmt.Fprint(w, "["+strings.Replace(sshRow, tc.old, tc.replacement, 1)+"]")
				default:
					t.Error("unexpected request")
				}
			})
			got, err := accounts(context.Background(), "127.0.0.1", origin, "alice", "fixture", "db", roots)
			if tc.want < 0 {
				if err == nil || got != nil {
					t.Fatal("accepted malformed account")
				}
			} else if err != nil || len(got) != tc.want {
				t.Fatalf("got %d accounts: %v", len(got), err)
			}
		})
	}
}

func TestFailures(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		status     int
		body       string
	}{
		{"mfa", login, 200, `{"error":"mfa_required","token":"private-token","keyword":"Bearer"}`},
		{"pending", login, 200, `{"error":"login_confirm_wait"}`},
		{"denied", login, 400, `{"error":"password_failed"}`},
		{"redirect", login, 307, ""}, {"redirect bearer", usersPath, 302, ""},
		{"forbidden", assetsPath, 403, "private"}, {"expired", usersPath, 401, "private"},
		{"partial", assetsPath, 206, "[" + assetRow + "]"},
		{"bad id", assetsPath, 200, "[" + strings.ReplaceAll(assetRow, assetID, "../private") + "]"},
		{"missing", assetsPath, 200, "[" + otherRow + "]"},
		{"duplicate name", assetsPath, 200, "[" + assetRow + "," + strings.ReplaceAll(otherRow, "web", "db") + "]"},
		{"duplicate ip", assetsPath, 200, "[" + assetRow + "," + strings.ReplaceAll(otherRow, "192.0.2.2", "192.0.2.1") + "]"},
		{"repeat", assetsPath, 200, `{"count":2,"results":[` + assetRow + `]}`},
		{"short", usersPath, 200, `{"count":1,"results":[]}`},
		{"null", usersPath, 200, `{"count":0,"results":null}`},
		{"trailing", usersPath, 200, `[] private`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin, roots := trusted(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tc.path {
					w.Header().Set("Location", "/private")
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
					return
				}
				switch r.URL.Path {
				case login:
					fmt.Fprint(w, bearer)
				case assetsPath:
					fmt.Fprint(w, "["+assetRow+"]")
				default:
					t.Error("unexpected request")
					w.WriteHeader(404)
				}
			})
			target := "db"
			if tc.name == "duplicate ip" {
				target = "192.0.2.1"
			}
			got, err := accounts(context.Background(), "127.0.0.1", origin, "private-user", "private-password", target, roots)
			if got != nil || err == nil || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), origin) {
				t.Fatalf("unsafe failure: %v %v", got, err)
			}
		})
	}
}

func TestTransport(t *testing.T) {
	var calls int32
	handler := func(w http.ResponseWriter, r *http.Request) { atomic.AddInt32(&calls, 1) }
	plain := httptest.NewServer(http.HandlerFunc(handler))
	defer plain.Close()
	secure, _ := trusted(t, handler)
	for _, origin := range []string{plain.URL, secure} {
		if _, err := Accounts(context.Background(), "127.0.0.1", origin, "alice", "fixture", "db"); err == nil {
			t.Fatal("accepted insecure endpoint")
		}
	}
	if atomic.LoadInt32(&calls) != 0 {
		t.Fatal("sent credentials")
	}
	origin, roots := trusted(t, func(w http.ResponseWriter, r *http.Request) { time.Sleep(100 * time.Millisecond) })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := accounts(ctx, "127.0.0.1", origin, "alice", "fixture", "db", roots); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
