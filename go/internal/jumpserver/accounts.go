package jumpserver

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"ssh-skill/internal/types"
)

const assetsPath = "/api/v1/perms/users/assets/"

var uuid = regexp.MustCompile(`(?i)^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
var errResponse = errors.New("invalid or incomplete JumpServer API response")
var dnsLabel = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
var controls = regexp.MustCompile(`[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]`)

// ValidateAPIURL requires a bare HTTPS origin on the configured gateway host.
func ValidateAPIURL(host, origin string) error {
	u, err := url.Parse(origin)
	invalid := errors.New("expected a JumpServer HTTPS origin on the gateway host without credentials, path, query or fragment")
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || origin != "https://"+u.Host || strings.HasSuffix(u.Host, ":") || strings.ContainsAny(u.Host, "%?#@") {
		return invalid
	}
	name := u.Hostname()
	if !strings.EqualFold(host, name) || len(host) != len(name) {
		return invalid
	}
	authority := name
	if strings.Contains(name, ":") {
		if net.ParseIP(name) == nil {
			return invalid
		}
		authority = "[" + name + "]"
	} else if net.ParseIP(name) == nil {
		if len(name) > 253 || strings.Trim(name, "0123456789.") == "" {
			return invalid
		}
		for _, label := range strings.Split(name, ".") {
			if !dnsLabel.MatchString(label) {
				return invalid
			}
		}
	}
	if p := u.Port(); p != "" {
		n, e := strconv.ParseUint(p, 10, 16)
		if e != nil || n == 0 || p[0] == '0' {
			return invalid
		}
		authority += ":" + p
	}
	if u.Host != authority {
		return invalid
	}
	return nil
}

// Accounts enumerates permitted SSH system users without opening an asset session.
func Accounts(ctx context.Context, host, origin, user, password, asset string) ([]types.JumpServerAccount, error) {
	return accounts(ctx, host, origin, user, password, asset, nil)
}

func accounts(ctx context.Context, host, origin, user, password, asset string, roots *x509.CertPool) ([]types.JumpServerAccount, error) {
	if err := ValidateAPIURL(host, origin); err != nil {
		return nil, err
	}
	if strings.TrimSpace(user) == "" || password == "" || strings.TrimSpace(asset) == "" {
		return nil, errors.New("JumpServer login, password and asset are required")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	a := api{origin: origin, client: http.Client{
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	defer a.client.CloseIdleConnections()
	payload, _ := json.Marshal(map[string]string{"username": user, "password": password})
	data, err := a.request(ctx, http.MethodPost, "/api/v1/authentication/tokens/", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("JumpServer authentication: %w", err)
	}
	var auth struct {
		Token, Keyword string
		Error          json.RawMessage
	}
	if json.Unmarshal(data, &auth) != nil || auth.Error != nil || auth.Keyword != "Bearer" || auth.Token == "" || strings.ContainsAny(auth.Token, " \r\n\t") {
		return nil, errors.New("JumpServer authentication failed; MFA or login confirmation is not supported")
	}
	a.token = auth.Token
	return a.permissions(ctx, asset)
}

type api struct {
	client        http.Client
	origin, token string
}

func (a *api) request(ctx context.Context, method, path string, body io.Reader) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.origin+path, body)
	if err != nil {
		return nil, errors.New("invalid JumpServer API request")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("JumpServer API connection or TLS failure")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.StatusCode == 206 {
		return nil, fmt.Errorf("JumpServer API returned HTTP %d", resp.StatusCode)
	}
	const maxBody = 8 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(data) > maxBody {
		return nil, errResponse
	}
	return bytes.TrimSpace(data), nil
}

// Never follow server-supplied pagination URLs. Advance by actual rows, since
// a server may cap the requested page size. Reject overlapping pages.
func list[T any](ctx context.Context, a *api, path string, id func(T) string) ([]T, error) {
	var rows []T
	seen := make(map[string]bool)
	total := -1
	for {
		data, err := a.request(ctx, http.MethodGet, fmt.Sprintf("%s?limit=100&offset=%d", path, len(rows)), nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			Count   *int
			Results []T
		}
		if total < 0 && bytes.HasPrefix(data, []byte("[")) {
			if json.Unmarshal(data, &page.Results) != nil {
				return nil, errResponse
			}
			total = len(page.Results)
		} else {
			if json.Unmarshal(data, &page) != nil || page.Count == nil || page.Results == nil || (total >= 0 && total != *page.Count) {
				return nil, errResponse
			}
			total = *page.Count
		}
		for _, row := range page.Results {
			key := strings.ToLower(id(row))
			if !uuid.MatchString(key) || seen[key] {
				return nil, errResponse
			}
			seen[key] = true
		}
		rows = append(rows, page.Results...)
		if len(rows) == total {
			return rows, nil
		}
		if len(rows) > total || len(page.Results) == 0 {
			return nil, errResponse
		}
	}
}

func (a *api) permissions(ctx context.Context, target string) ([]types.JumpServerAccount, error) {
	type asset struct{ ID, Hostname, IP string }
	assets, err := list(ctx, a, assetsPath, func(x asset) string { return x.ID })
	if err != nil {
		return nil, fmt.Errorf("list permitted assets: %w", err)
	}
	var match string
	for _, x := range assets {
		if x.Hostname == "" || x.IP == "" {
			return nil, errResponse
		}
		if target == x.Hostname || target == x.IP || strings.EqualFold(target, x.ID) {
			if match != "" {
				return nil, errors.New("ambiguous permitted asset; specify its UUID")
			}
			match = x.ID
		}
	}
	if match == "" {
		return nil, errors.New("no matching permitted asset")
	}
	type systemUser struct {
		types.JumpServerAccount
		Actions []string
	}
	accounts, err := list(ctx, a, assetsPath+match+"/system-users/", func(x systemUser) string { return x.ID })
	if err != nil {
		return nil, fmt.Errorf("list permitted system users: %w", err)
	}
	out := []types.JumpServerAccount{}
	for _, x := range accounts {
		if strings.TrimSpace(x.Protocol) == "" || x.Actions == nil {
			return nil, errResponse
		}
		connect := false
		for _, action := range x.Actions {
			if strings.TrimSpace(action) == "" {
				return nil, errResponse
			}
			if action == "connect" || action == "all" {
				connect = true
			}
		}
		if x.Protocol == "ssh" && connect {
			if strings.TrimSpace(x.Name) == "" || strings.TrimSpace(x.Username) == "" || controls.MatchString(x.Name) || controls.MatchString(x.Username) {
				return nil, errResponse
			}
			out = append(out, x.JumpServerAccount)
		}
	}
	return out, nil
}
