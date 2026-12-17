package cli

import (
	"fmt"

	"ssh-skill/internal/ssh"
)

func cmdList(args []string) error {
	fs := newFlagSet("list")
	help, err := parseSubcommandFlags(fs, "list", args)
	if err != nil {
		return err
	}
	if help {
		return nil
	}

	app, err := Load()
	if err != nil {
		return err
	}

	if len(app.Vault.Servers) == 0 {
		fmt.Println("No servers configured.")
		fmt.Println("Add one with: ssh-skill add")
		return nil
	}

	noJump := true
	for i := range app.Vault.Servers {
		if app.Vault.Servers[i].JumpServer != nil {
			noJump = false
			break
		}
	}

	if noJump {
		fmt.Printf("%-20s %-30s %-25s %-10s\n", "ID", "HOST", "NAME", "AUTH")
		fmt.Println("--------------------------------------------------------------------------------")
		for _, s := range app.Vault.Servers {
			authDisplay := string(s.Auth.Method)
			if s.Auth.PrivateKeyPath != "" {
				authDisplay = fmt.Sprintf("key:%s", s.Auth.PrivateKeyPath)
			}
			fmt.Printf("%-20s %-30s %-25s %-10s\n", s.ID, fmt.Sprintf("%s:%d", s.Host, ssh.EffectivePort(&s)), s.Name, authDisplay)
		}
		return nil
	}

	fmt.Printf("%-20s %-30s %-25s %-10s %-12s %-40s\n", "ID", "HOST", "NAME", "AUTH", "MODE", "TARGET")
	fmt.Println("--------------------------------------------------------------------------------------------------------------------------------------")
	for _, s := range app.Vault.Servers {
		authDisplay := string(s.Auth.Method)
		if s.Auth.PrivateKeyPath != "" {
			authDisplay = fmt.Sprintf("key:%s", s.Auth.PrivateKeyPath)
		}
		mode := "ssh"
		target := "-"
		if s.JumpServer != nil {
			mode = "jumpserver"
			target = fmt.Sprintf("asset=%s system_user=%s", s.JumpServer.Asset, s.JumpServer.SystemUser)
		}
		fmt.Printf("%-20s %-30s %-25s %-10s %-12s %-40s\n", s.ID, fmt.Sprintf("%s:%d", s.Host, ssh.EffectivePort(&s)), s.Name, authDisplay, mode, target)
	}

	return nil
}
