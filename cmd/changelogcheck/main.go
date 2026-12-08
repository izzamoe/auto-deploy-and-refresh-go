// Command changelogcheck is the gate behind `make changelog-check` (addendum 003-C, FR-C04):
// docs/changelog.md must parse, and a release (a version stamp that names a tag) must have its
// entry. Exit 0: fine; 1: the check failed; 2: bad usage.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/izzamoe/auto-deploy/internal/changelog"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("changelogcheck", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("file", "docs/changelog.md", "the changelog file")
	version := fs.String("version", "", "the build version (git describe); empty or untagged: only the file is checked")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	raw, err := os.ReadFile(*file)
	if err != nil {
		fmt.Fprintln(stderr, "changelog-check:", err)
		return 1
	}
	entries, err := changelog.Parse(string(raw))
	if err != nil {
		fmt.Fprintf(stderr, "changelog-check: %s: %v\n", *file, err)
		return 1
	}
	if err := changelog.Check(entries, *version); err != nil {
		fmt.Fprintf(stderr, "changelog-check: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "changelog-check: %s has %d entries; version %q is covered\n", *file, len(entries), *version)
	return 0
}
