package cli

import (
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"net"
	"os"
	"regexp"
	"strings"
	"time"

	"ssh-skill/internal/jumpserver"
	"ssh-skill/internal/ssh"
	"ssh-skill/internal/types"
)

// loadGateway returns a detached login; never decrypt in the vault itself.
func loadGateway(id string) (*App, *types.ServerConfig, error) {
	app, err := Load()
	if err != nil {
		return nil, nil, err
	}
	i := app.jumpServerIndex(id)
	if i < 0 {
		return nil, nil, fmt.Errorf("JumpServer gateway: %w", ssh.ErrServerNotFound)
	}
	g := app.Vault.JumpServers[i]
	if g.Auth.Method != types.AuthPassword || g.Auth.EncryptedPassword == "" || !ssh.ValidJumpServerToken(g.User) ||
		strings.TrimSpace(g.Host) == "" || g.Port < 1 || g.Port > 65535 {
		return nil, nil, fmt.Errorf("%w: invalid JumpServer gateway login", ssh.ErrConfigInvalid)
	}
	if err := decryptAuth(app.VaultKey, &g.Auth); err != nil {
		return nil, nil, fmt.Errorf("decrypt JumpServer password: %w", err)
	}
	return app, &types.ServerConfig{ID: g.ID, Host: g.Host, Port: g.Port, User: g.User, Auth: g.Auth,
		KnownHostsPath: ssh.ComputeKnownHostsPath(app.VaultPath)}, nil
}

var unsafeSelector = regexp.MustCompile(`[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]`)

func parseGatewayFlags(fs *flag.FlagSet, args []string, usage string, out *outputOptions) (bool, error) {
	fs.BoolVar(&out.JSON, "json", false, "Print a single JSON object")
	help, err := parseSubcommandFlags(fs, usage, args)
	if err == nil {
		return help, nil
	}
	for _, arg := range args {
		if arg == "--json" || arg == "-json" || arg == "--json=true" {
			out.JSON = true
		}
	}
	// Parse errors can quote values, including a misplaced target or password.
	return false, reportFailure(os.Stdout, fmt.Errorf("%w: invalid flags (see 'ssh-skill %s --help')", ssh.ErrConfigInvalid, fs.Name()), *out)
}

type accountLister func(context.Context, string, string, string, string, string) ([]types.JumpServerAccount, error)

func jumpServerAccounts(args []string, list accountLister) error {
	fs := newFlagSet("jumpserver accounts")
	id := fs.String("id", "", "Gateway configured with --api-url (trusted HTTPS only; no SSH fallback)")
	asset := fs.String("asset", "", "Unique full authorized asset name, IP or UUID; list SSH accounts permitted to connect")
	var out outputOptions
	help, err := parseGatewayFlags(fs, args, "jumpserver accounts --id <id> --asset <name-or-IP-or-UUID> [--json]", &out)
	if help || err != nil {
		return err
	}
	if strings.TrimSpace(*id) == "" || strings.TrimSpace(*asset) == "" || unsafeSelector.MatchString(*asset) {
		return reportFailure(os.Stdout, fmt.Errorf("%w: --id and --asset are required", ssh.ErrConfigInvalid), out)
	}
	app, gateway, err := loadGateway(*id)
	if err != nil {
		return reportFailure(os.Stdout, err, out)
	}
	origin := app.Vault.JumpServers[app.jumpServerIndex(*id)].APIURL
	if origin == "" {
		return reportFailure(os.Stdout, fmt.Errorf("%w: accounts requires a gateway configured with --api-url", ssh.ErrConfigInvalid), out)
	}
	if err := jumpserver.ValidateAPIURL(gateway.Host, origin); err != nil {
		return reportFailure(os.Stdout, fmt.Errorf("%w: %v", ssh.ErrConfigInvalid, err), out)
	}
	rows, err := list(context.Background(), gateway.Host, origin, gateway.User, gateway.Auth.EncryptedPassword, *asset)
	if err != nil {
		return reportFailure(os.Stdout, err, out)
	}
	if out.JSON {
		return reportResult(os.Stdout, rows, nil, nil)
	}
	if len(rows) == 0 {
		fmt.Println("No authorized SSH accounts.")
		return nil
	}
	fmt.Printf("%-36s %-25s %-20s %s\n", "ID", "NAME", "USERNAME", "PROTOCOL")
	for _, row := range rows {
		fmt.Printf("%-36s %-25s %-20s %s\n", row.ID, row.Name, row.Username, row.Protocol)
	}
	return nil
}

type assetLister func(context.Context, *types.ServerConfig, ssh.ConnectOptions) ([]types.JumpServerAsset, error)

func jumpServerRemote(action string, args []string, list assetLister) error {
	fs := newFlagSet("jumpserver " + action)
	usage := fs.Name() + " --id <id>"
	id := fs.String("id", "", "Local JumpServer gateway identifier")
	var selector, user, command, search string
	defaultTimeout := 30
	if action == "assets" {
		fs.StringVar(&search, "search", "", "Filter authorized assets by name or IP substring")
		usage += " [--search <substring>]"
	} else {
		fs.StringVar(&selector, "asset", "", "Exact authorized asset name or IP")
		fs.StringVar(&user, "user", "", "Explicit target system username")
		usage += " --asset <name-or-IP> --user <system-user>"
		if action == "exec" {
			fs.StringVar(&command, "command", "", "Command to execute")
			usage += " --command <cmd>"
		} else {
			defaultTimeout = 0
		}
	}
	total := fs.Int("timeout", defaultTimeout, "Total seconds including discovery (0 = no total limit; discovery and test probe still bounded)")
	dial := fs.Int("connect-timeout", 30, "Connection timeout in seconds per attempt")
	var out outputOptions
	fs.BoolVar(&out.Verbose, "verbose", false, "Print timings to stderr")
	fail := func(err error) error { return reportFailure(os.Stdout, err, out) }
	invalid := func(message string) error { return fail(fmt.Errorf("%w: %s", ssh.ErrConfigInvalid, message)) }
	help, err := parseGatewayFlags(fs, args, usage+" [flags]", &out)
	if help || err != nil {
		return err
	}
	if strings.TrimSpace(*id) == "" {
		return invalid("missing --id")
	}
	const maxSeconds = (1<<63 - 1) / time.Second
	if *total < 0 || *dial < 0 || int64(*total) > int64(maxSeconds) || int64(*dial) > int64(maxSeconds) {
		return invalid("--timeout and --connect-timeout must be non-negative seconds within duration range")
	}
	if action != "assets" {
		if !ssh.ValidJumpServerToken(selector) {
			return invalid("--asset requires an exact name or IP")
		}
		if !ssh.ValidJumpServerToken(user) {
			return invalid("--user requires a system username without separators, whitespace or control characters")
		}
	}
	if action == "exec" {
		if strings.TrimSpace(command) == "" {
			return invalid("missing --command")
		}
		if err := ssh.ValidateJumpServerCommand(command); err != nil {
			return fail(err)
		}
	}
	app, gateway, err := loadGateway(*id)
	if err != nil {
		return fail(err)
	}
	connect := ssh.ConnectOptions{ConnectTimeout: time.Duration(*dial) * time.Second}
	timeout := time.Duration(*total) * time.Second
	queryTimeout := timeout
	if queryTimeout == 0 {
		queryTimeout = ssh.DefaultTimeout
	}
	queryConnect := connect
	queryConnect.Retry.MaxAttempts = 1
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	assets, err := list(ctx, gateway, queryConnect)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	cancel()
	if out.Verbose && !out.JSON {
		fmt.Fprintf(os.Stderr, "[ssh-skill] assets total=%dms\n", time.Since(start).Milliseconds())
	}
	if err != nil {
		return fail(err)
	}
	if action == "assets" {
		return printAssets(assets, search, out)
	}
	asset, err := ssh.ResolveJumpServerAsset(assets, selector)
	if err != nil {
		return fail(err)
	}
	target, err := gatewayTarget(gateway, asset, user)
	if err != nil {
		return fail(err)
	}
	if timeout > 0 {
		timeout -= time.Since(start)
		if timeout <= 0 {
			return fail(context.DeadlineExceeded)
		}
	}
	out.dynamicTarget = true
	if action == "test" {
		return runTest(app, target, timeout, connect, out)
	}
	return runExec(app, target, command, ssh.ExecOptions{Timeout: timeout, Connect: connect}, out)
}

// Gateway disconnects can echo the composite login. Never pass their free-form
// text to diagnostics, CLI errors or the audit log for dynamic targets.
func dynamicFailure(diag *types.DiagnosticInfo, err error) error {
	if err == nil {
		return nil
	}
	kind := kindOf(diag, err)
	safe := fmt.Errorf("JumpServer target operation failed (%s)", kind)
	if diag != nil {
		diag.ErrorKind, diag.ErrorMessage = kind, safe.Error()
	}
	return safe
}

func gatewayTarget(gateway *types.ServerConfig, asset types.JumpServerAsset, user string) (*types.ServerConfig, error) {
	ip := net.ParseIP(asset.IP)
	if ip == nil {
		return nil, fmt.Errorf("%w: invalid authorized asset IP", ssh.ErrConfigInvalid)
	}
	target := *gateway
	target.JumpServer = &types.JumpServerConfig{Asset: ip.String(), SystemUser: user}
	digest := sha256.Sum256([]byte(ip.String() + "\x00" + user))
	target.ID = fmt.Sprintf("jumpserver:%s:%x", gateway.ID, digest[:12])
	return &target, nil
}

func printAssets(assets []types.JumpServerAsset, search string, out outputOptions) error {
	rows := make([]types.JumpServerAsset, 0, len(assets))
	search = strings.ToLower(search)
	for _, a := range assets {
		if strings.Contains(strings.ToLower(a.Name), search) || strings.Contains(strings.ToLower(a.IP), search) {
			rows = append(rows, a)
		}
	}
	if out.JSON {
		return reportResult(os.Stdout, rows, nil, nil)
	}
	if len(rows) == 0 {
		fmt.Println("No matching authorized assets.")
		return nil
	}
	fmt.Printf("%-40s %s\n", "NAME", "IP")
	for _, a := range rows {
		fmt.Printf("%-40s %s\n", a.Name, a.IP)
	}
	return nil
}
