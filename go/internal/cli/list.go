package cli

import (
	"fmt"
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

	fmt.Printf("%-20s %-30s %-25s %-10s\n", "ID", "HOST", "NAME", "AUTH")
	fmt.Println("--------------------------------------------------------------------------------")
	for _, s := range app.Vault.Servers {
		authDisplay := string(s.Auth.Method)
		if s.Auth.PrivateKeyPath != "" {
			authDisplay = fmt.Sprintf("key:%s", s.Auth.PrivateKeyPath)
		}
		fmt.Printf("%-20s %-30s %-25s %-10s\n", s.ID, fmt.Sprintf("%s:%d", s.Host, s.Port), s.Name, authDisplay)
	}

	return nil
}
