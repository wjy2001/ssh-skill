package main

import (
	"fmt"
	"os"

	"ssh-skill/internal/cli"
)

// version is injected at build time via:
//
//	go build -ldflags "-X main.version=v0.1.0"
//
// Default "dev" when built from source without ldflags.
var version = "dev"

func main() {
	cli.SetVersion(version)
	if err := cli.Run(os.Args); err != nil {
		// Subcommands that already printed their failure (a formatted "FAILED:"
		// line, a usage hint or a --json document) must not be printed twice.
		if !cli.IsReported(err) {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}
}
