package cli

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"golang.org/x/term"

	"ssh-skill/internal/ssh"
	"ssh-skill/internal/types"
)

func stdinIsTerminal() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// readPasswordFromStdin reads one password line without echoing it. On a TTY
// it prompts on stderr and uses term.ReadPassword; on a non-TTY it reads one
// line from stdin and emits no prompt. Temporary byte slices are zeroed.
func readPasswordFromStdin(prompt string) (string, error) {
	if stdinIsTerminal() {
		if prompt != "" {
			fmt.Fprint(os.Stderr, prompt)
		}
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		if prompt != "" {
			fmt.Fprintln(os.Stderr)
		}
		if err != nil {
			for i := range b {
				b[i] = 0
			}
			return "", fmt.Errorf("read password from terminal: %w", err)
		}
		s := string(b)
		for i := range b {
			b[i] = 0
		}
		return s, nil
	}

	line, err := bufio.NewReader(os.Stdin).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		for i := range line {
			line[i] = 0
		}
		return "", fmt.Errorf("read password from stdin: %w", err)
	}
	if len(line) > 0 && line[len(line)-1] == '\n' {
		line = line[:len(line)-1]
	}
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	s := string(line)
	for i := range line {
		line[i] = 0
	}
	return s, nil
}

func cmdAdd(args []string) error {
	fs := newFlagSet("add")
	id := fs.String("id", "", "Server identifier (e.g., prod-web)")
	name := fs.String("name", "", "Human-readable name")
	host := fs.String("host", "", "Hostname or IP address")
	port := fs.Int("port", 22, "SSH port (default 22; JumpServer gateway default 2222)")
	user := fs.String("user", "root", "SSH user")
	authType := fs.String("auth-type", "", "Authentication type: password, key, or agent")
	password := fs.String("password", "", "SSH password (visible in shell history/process list; prefer --password-stdin or the interactive prompt; encrypted in vault)")
	passwordStdin := fs.Bool("password-stdin", false, "Read password from stdin (one line; no echo when stdin is a terminal)")
	keyPath := fs.String("key-path", "", "Path to SSH private key file")
	jumpAsset := fs.String("jumpserver-asset", "", "JumpServer target asset IP or UUID (enables JumpServer SSH gateway mode)")
	jumpSystemUser := fs.String("jumpserver-system-user", "", "JumpServer target system user name or UUID")
	const usage = "add --id <id> --host <host> --auth-type <type> [flags]"
	help, err := parseSubcommandFlags(fs, usage, args)
	if err != nil {
		return err
	}
	if help {
		return nil
	}

	if *id == "" || *host == "" || *authType == "" {
		fmt.Fprintln(os.Stderr, "Required flags: --id, --host, --auth-type")
		fmt.Fprint(os.Stderr, usageText(fs, usage))
		return fmt.Errorf("missing required flags")
	}

	hasJumpAsset := *jumpAsset != ""
	hasJumpSystemUser := *jumpSystemUser != ""
	if hasJumpAsset != hasJumpSystemUser {
		return fmt.Errorf("--jumpserver-asset and --jumpserver-system-user must be provided together")
	}
	jumpMode := hasJumpAsset && hasJumpSystemUser
	if jumpMode {
		if _, err := ssh.FormatJumpServerUsername(*user, *jumpSystemUser, *jumpAsset); err != nil {
			return err
		}
	}

	passwordProvided := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "password" {
			passwordProvided = true
		}
	})
	if *passwordStdin && passwordProvided {
		return fmt.Errorf("--password and --password-stdin cannot be used together")
	}
	if *passwordStdin && types.AuthMethod(*authType) != types.AuthPassword {
		return fmt.Errorf("--password-stdin can only be used with --auth-type password")
	}

	passwordValue := *password
	if *passwordStdin {
		secret, err := readPasswordFromStdin("Enter password: ")
		if err != nil {
			return err
		}
		if secret == "" {
			return fmt.Errorf("--password-stdin input is empty")
		}
		passwordValue = secret
	} else if types.AuthMethod(*authType) == types.AuthPassword && !passwordProvided && !*passwordStdin && stdinIsTerminal() {
		secret, err := readPasswordFromStdin("Password: ")
		if err != nil {
			return err
		}
		if secret == "" {
			return fmt.Errorf("--password is required for auth-type=password")
		}
		passwordValue = secret
	}

	app, err := Load()
	if err != nil {
		return err
	}

	if app.serverIndex(*id) >= 0 {
		return fmt.Errorf("server with id '%s' already exists", *id)
	}

	if jumpMode {
		portExplicit := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "port" {
				portExplicit = true
			}
		})
		if !portExplicit || *port == 0 {
			*port = ssh.DefaultJumpServerPort
		}
	}

	authConfig := types.AuthConfig{
		Method: types.AuthMethod(*authType),
	}

	switch types.AuthMethod(*authType) {
	case types.AuthPassword:
		if passwordValue == "" {
			return fmt.Errorf("--password is required for auth-type=password")
		}
		// Encrypt password before storing.
		encrypted, err := encryptField(app.VaultKey, passwordValue)
		passwordValue = ""
		if err != nil {
			return fmt.Errorf("encrypt password: %w", err)
		}
		authConfig.EncryptedPassword = encrypted

	case types.AuthKey:
		if *keyPath == "" {
			return fmt.Errorf("--key-path is required for auth-type=key")
		}
		authConfig.PrivateKeyPath = *keyPath

	case types.AuthAgent:
		// No extra fields needed.

	default:
		return fmt.Errorf("unknown auth type: %s (use password, key, or agent)", *authType)
	}

	var jumpConfig *types.JumpServerConfig
	if jumpMode {
		jumpConfig = &types.JumpServerConfig{
			Asset:      *jumpAsset,
			SystemUser: *jumpSystemUser,
		}
	}

	server := types.ServerConfig{
		ID:         *id,
		Name:       *name,
		Host:       *host,
		Port:       *port,
		User:       *user,
		Auth:       authConfig,
		JumpServer: jumpConfig,
	}

	app.Vault.Servers = append(app.Vault.Servers, server)
	if err := app.Save(); err != nil {
		return err
	}

	fmt.Printf("Server '%s' (%s@%s) added.\n", server.ID, server.User, hostPort(server.Host, server.Port))
	return nil
}
