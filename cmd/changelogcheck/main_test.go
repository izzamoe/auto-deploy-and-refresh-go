package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Addendum 003-C (T136, FR-C04): the command behind `make changelog-check` exits 0 when the
// file parses and holds the entry of the version, and non-zero otherwise.

const file = "# Changelog\n\n## v1.19.0 — TBD\n\n### Added\n- New.\n\n## v1.18.0 — 2026-11-27\n\n### Added\n- Old.\n"

func write(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "changelog.md")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRun_ExitCodes(t *testing.T) {
	good := write(t, file)
	cases := []struct {
		name     string
		args     []string
		wantCode int
		wantErr  string
	}{
		{"a release with its dated entry", []string{"-file", good, "-version", "v1.18.0"}, 0, ""},
		{"a development build of a known version", []string{"-file", good, "-version", "v1.18.0-3-gabc1234-dirty"}, 0, ""},
		{"an untagged build", []string{"-file", good, "-version", "dev"}, 0, ""},
		{"a release without an entry", []string{"-file", good, "-version", "v1.20.0"}, 1, "v1.20.0"},
		{"a release whose entry is TBD", []string{"-file", good, "-version", "v1.19.0"}, 1, "TBD"},
		{"a file that does not parse", []string{"-file", write(t, "## v1.0.0\n"), "-version", "v1.0.0"}, 1, "line"},
		{"a file that is missing", []string{"-file", filepath.Join(t.TempDir(), "nope.md"), "-version", "v1.0.0"}, 1, "nope.md"},
		{"an unknown flag", []string{"-bogus"}, 2, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := run(tc.args, &out, &errOut)
			if code != tc.wantCode {
				t.Fatalf("exit = %d, want %d (stdout %q, stderr %q)", code, tc.wantCode, out.String(), errOut.String())
			}
			if tc.wantErr != "" && !strings.Contains(errOut.String(), tc.wantErr) {
				t.Errorf("stderr = %q, want it to mention %q", errOut.String(), tc.wantErr)
			}
		})
	}
}
