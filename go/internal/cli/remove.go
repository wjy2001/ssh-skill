package cli

import (
	"fmt"
	"os"
)

func cmdRemove(args []string) error {
	fs := newFlagSet("remove")
	id := fs.String("id", "", "Server identifier to remove")
	const usage = "remove --id <id>"
	help, err := parseSubcommandFlags(fs, usage, args)
	if err != nil {
		return err
	}
	if help {
		return nil
	}

	if *id == "" {
		fmt.Fprintln(os.Stderr, "Required flag: --id")
		fmt.Fprint(os.Stderr, usageText(fs, usage))
		return fmt.Errorf("missing --id")
	}

	app, err := Load()
	if err != nil {
		return err
	}

	i := app.serverIndex(*id)
	if i < 0 {
		return fmt.Errorf("server '%s' not found", *id)
	}

	app.Vault.Servers = append(app.Vault.Servers[:i], app.Vault.Servers[i+1:]...)
	if err := app.Save(); err != nil {
		return err
	}
	fmt.Printf("Server '%s' removed.\n", *id)
	return nil
}
