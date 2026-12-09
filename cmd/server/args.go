package main

import (
	"fmt"
	"io"
	"os"

	"github.com/izzamoe/auto-deploy/internal/llmstxt"
)

// stderr receives usage errors; a variable so tests can capture it.
var stderr io.Writer = os.Stderr

// runUpgradeFn is the seam for the "upgrade"/"update" subcommand (tests replace it).
var runUpgradeFn = runUpgrade

const usageText = `Usage:
  auto-deploy                  start the server (configured through environment variables)
  auto-deploy version          print the version and exit
  auto-deploy upgrade [vX.Y.Z] replace this binary with a release (alias: update)
  auto-deploy ctl <command>    drive a running server from a script or an agent (auto-deploy ctl help)
`

// dispatchArgs handles the command line before the server boots (NC-36, FR-052).
// args excludes the program name. handled=false means "no arguments: start the server";
// otherwise the process must exit with code. An unknown argument is a usage error (exit 2)
// and never starts the server.
func dispatchArgs(args []string, out io.Writer) (handled bool, code int) {
	if len(args) == 0 {
		return false, 0
	}
	switch args[0] {
	case "version", "--version", "-v":
		fmt.Fprintf(out, "auto-deploy %s\n", llmstxt.Version)
		return true, 0
	case "upgrade", "update":
		return true, runUpgradeFn(args[1:])
	case "ctl":
		return true, runCtlFn(args[1:]) // 003 N (FR-051)
	default:
		fmt.Fprintf(stderr, "auto-deploy: unknown argument %q\n\n%s", args[0], usageText)
		return true, 2
	}
}
