package cli

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"ssh-skill/internal/jumpserver"
	"ssh-skill/internal/ssh"
	"ssh-skill/internal/types"
)

func cmdJumpServer(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Println(`Manage local JumpServer gateways and access authorized assets.
Usage:
  ssh-skill jumpserver add --id <id> --host <host> --user <login> --auth-type password [--password-stdin] [--port 2222] [--name <name>] [--api-url https://<host>[:port]]
  ssh-skill jumpserver add --id <id> --from-server <legacy-jumpserver-id> [--name <name>] [--api-url https://<host>[:port]]
  ssh-skill jumpserver list [--json]
  ssh-skill jumpserver remove --id <id>
  ssh-skill jumpserver assets --id <id> [--search <substring>] [--json]
  ssh-skill jumpserver accounts --id <id> --asset <name-or-IP-or-UUID> [--json] (authorized SSH accounts via trusted HTTPS only)
  ssh-skill jumpserver test --id <id> --asset <name-or-IP> --user <system-user> [flags]
  ssh-skill jumpserver exec --id <id> --asset <name-or-IP> --user <system-user> --command <cmd> [flags]`)
		return nil
	}
	switch args[0] {
	case "accounts":
		return jumpServerAccounts(args[1:], jumpserver.Accounts)
	case "assets", "test", "exec":
		return jumpServerRemote(args[0], args[1:], ssh.ListJumpServerAssets)
	case "add":
		return addJumpServer(args[1:])
	case "list":
		return listJumpServers(args[1:])
	case "remove":
		return removeJumpServer(args[1:])
	default:
		return fmt.Errorf("unknown jumpserver command (see 'ssh-skill jumpserver --help')")
	}
}

func (a *App) jumpServerIndex(id string) int {
	for i := range a.Vault.JumpServers {
		if a.Vault.JumpServers[i].ID == id {
			return i
		}
	}
	return -1
}

func validGatewayAPIURL(raw, host string) bool {
	return jumpserver.ValidateAPIURL(host, strings.TrimSuffix(raw, "/")) == nil
}

func addJumpServer(args []string) error {
	fs := newFlagSet("jumpserver add")
	var entry types.JumpServerEntry
	fs.StringVar(&entry.ID, "id", "", "Gateway identifier")
	fs.StringVar(&entry.Name, "name", "", "Human-readable name")
	fs.StringVar(&entry.Host, "host", "", "KoKo hostname or IP")
	fs.Func("api-url", "Optional HTTPS origin on the same gateway host (https://host[:port])", func(raw string) error {
		if raw == "" || entry.APIURL != "" {
			return fmt.Errorf("expected one non-empty HTTPS origin")
		}
		entry.APIURL = raw
		return nil
	})
	fs.IntVar(&entry.Port, "port", ssh.DefaultJumpServerPort, "KoKo SSH port")
	fs.StringVar(&entry.User, "user", "", "JumpServer login user")
	auth := fs.String("auth-type", "", "Authentication type: password")
	stdin := fs.Bool("password-stdin", false, "Read one password line from stdin (otherwise prompt on a terminal without echo)")
	var source string
	fs.Func("from-server", "Copy login from one existing JumpServer server ID instead of providing connection flags", func(id string) error {
		if source != "" || strings.TrimSpace(id) == "" {
			return fmt.Errorf("expected one non-empty source ID")
		}
		source = id
		return nil
	})
	help, err := parseSubcommandFlags(fs, "jumpserver add --id <id> [--name <name>] [--api-url https://<host>[:port]] (--from-server <id> | --host <host> --user <login> --auth-type password [flags])", args)
	if help || err != nil {
		return err
	}
	if strings.TrimSpace(entry.ID) == "" {
		return fmt.Errorf("missing --id")
	}
	if source != "" {
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "id", "name", "from-server", "api-url":
			default:
				err = fmt.Errorf("--from-server cannot be combined with --%s", f.Name)
			}
		})
		if err != nil {
			return err
		}
	} else if types.AuthMethod(*auth) != types.AuthPassword {
		return fmt.Errorf("--auth-type password is required")
	}
	app, err := Load()
	if err != nil {
		return err
	}
	if app.jumpServerIndex(entry.ID) >= 0 {
		return fmt.Errorf("JumpServer '%s' already exists", entry.ID)
	}
	entry.Auth.Method = types.AuthPassword
	if source != "" {
		var s *types.ServerConfig
		for i := range app.Vault.Servers {
			if app.Vault.Servers[i].ID == source {
				if s != nil {
					return fmt.Errorf("ambiguous source server ID")
				}
				s = &app.Vault.Servers[i]
			}
		}
		if s == nil {
			return fmt.Errorf("source server not found")
		}
		if s.JumpServer == nil || s.Bastion != nil || s.Auth.Method != types.AuthPassword || s.Auth.EncryptedPassword == "" {
			return fmt.Errorf("--from-server requires a password-authenticated JumpServer server")
		}
		entry.Host, entry.Port, entry.User = s.Host, ssh.EffectivePort(s), s.User
		entry.Auth.EncryptedPassword = s.Auth.EncryptedPassword
	}
	if !ssh.ValidJumpServerToken(entry.User) {
		return fmt.Errorf("--user must be a plain JumpServer login, not a composite username")
	}
	if strings.TrimSpace(entry.Host) == "" || entry.Port < 1 || entry.Port > 65535 {
		return fmt.Errorf("JumpServer requires non-empty --host and --user and --port in 1..65535")
	}
	if entry.APIURL != "" {
		if !validGatewayAPIURL(entry.APIURL, entry.Host) {
			return fmt.Errorf("--api-url must be https://<same gateway host>[:port] without credentials, path, query or fragment")
		}
		entry.APIURL = strings.TrimSuffix(entry.APIURL, "/")
	}
	if source == "" {
		if !*stdin && !stdinIsTerminal() {
			return fmt.Errorf("use --password-stdin when stdin is not a terminal")
		}
		password, err := readPasswordFromStdin("JumpServer password: ")
		if err != nil {
			return err
		}
		if password == "" {
			return fmt.Errorf("empty JumpServer password")
		}
		entry.Auth.EncryptedPassword, err = encryptField(app.VaultKey, password)
		if err != nil {
			return fmt.Errorf("encrypt password: %w", err)
		}
	}
	app.Vault.JumpServers = append(app.Vault.JumpServers, entry)
	if err := app.Save(); err != nil {
		return err
	}
	fmt.Printf("JumpServer '%s' added.\n", entry.ID)
	return nil
}

func listJumpServers(args []string) error {
	fs := newFlagSet("jumpserver list")
	asJSON := fs.Bool("json", false, "Print local gateway summaries as JSON")
	help, err := parseSubcommandFlags(fs, "jumpserver list [--json]", args)
	if help || err != nil {
		return err
	}
	app, err := Load()
	if err != nil {
		return reportFailure(os.Stdout, err, outputOptions{JSON: *asJSON})
	}
	entries := app.Vault.JumpServers
	if *asJSON {
		type summary struct {
			ID       string           `json:"id"`
			Name     string           `json:"name"`
			Host     string           `json:"host"`
			Port     int              `json:"port"`
			User     string           `json:"user"`
			AuthType types.AuthMethod `json:"auth_type"`
			APIURL   string           `json:"api_url,omitempty"`
		}
		rows := make([]summary, 0, len(entries))
		for _, e := range entries {
			rows = append(rows, summary{e.ID, e.Name, e.Host, e.Port, e.User, e.Auth.Method, e.APIURL})
		}
		return reportResult(os.Stdout, rows, nil, nil)
	}
	if len(entries) == 0 {
		fmt.Println("No JumpServer gateways configured.")
		return nil
	}
	fmt.Printf("%-20s %-30s %-20s %-12s %s\n", "ID", "HOST", "USER", "AUTH", "NAME")
	for _, e := range entries {
		fmt.Printf("%-20s %-30s %-20s %-12s %s\n", e.ID, hostPort(e.Host, e.Port), e.User, e.Auth.Method, e.Name)
	}
	return nil
}

func removeJumpServer(args []string) error {
	fs := newFlagSet("jumpserver remove")
	id := fs.String("id", "", "Local gateway identifier to remove")
	help, err := parseSubcommandFlags(fs, "jumpserver remove --id <id>", args)
	if help || err != nil {
		return err
	}
	if strings.TrimSpace(*id) == "" {
		return fmt.Errorf("missing --id")
	}
	app, err := Load()
	if err != nil {
		return err
	}
	i := app.jumpServerIndex(*id)
	if i < 0 {
		return fmt.Errorf("JumpServer '%s' not found", *id)
	}
	entries := app.Vault.JumpServers
	app.Vault.JumpServers = append(entries[:i], entries[i+1:]...)
	if err := app.Save(); err != nil {
		return err
	}
	fmt.Printf("JumpServer '%s' removed.\n", *id)
	return nil
}
