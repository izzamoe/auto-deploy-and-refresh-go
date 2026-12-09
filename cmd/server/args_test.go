package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/llmstxt"
)

// TestDispatchArgs pins the command-line surface of the server binary (NC-36, FR-052):
// an unknown argument must never fall through to starting the server.
func TestDispatchArgs(t *testing.T) {
	var upgradeCalls [][]string
	origUpgrade := runUpgradeFn
	runUpgradeFn = func(args []string) int {
		upgradeCalls = append(upgradeCalls, append([]string(nil), args...))
		return 7
	}
	t.Cleanup(func() { runUpgradeFn = origUpgrade })

	origStderr := stderr
	t.Cleanup(func() { stderr = origStderr })

	cases := []struct {
		name        string
		args        []string
		wantHandled bool
		wantCode    int
		wantOut     string // substring expected on out
		wantErr     string // substring expected on stderr
	}{
		{name: "no args starts the server", args: nil, wantHandled: false, wantCode: 0},
		{name: "version", args: []string{"version"}, wantHandled: true, wantCode: 0, wantOut: llmstxt.Version},
		{name: "--version", args: []string{"--version"}, wantHandled: true, wantCode: 0, wantOut: llmstxt.Version},
		{name: "-v", args: []string{"-v"}, wantHandled: true, wantCode: 0, wantOut: llmstxt.Version},
		{name: "unknown word", args: []string{"foo"}, wantHandled: true, wantCode: 2, wantErr: "Usage"},
		{name: "unknown flag", args: []string{"--help-me"}, wantHandled: true, wantCode: 2, wantErr: "Usage"},
		{name: "upgrade is delegated", args: []string{"upgrade", "v1.2.3"}, wantHandled: true, wantCode: 7},
		{name: "update is delegated", args: []string{"update"}, wantHandled: true, wantCode: 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			stderr = &errOut
			handled, code := dispatchArgs(tc.args, &out)
			if handled != tc.wantHandled || code != tc.wantCode {
				t.Fatalf("dispatchArgs(%q) = (%v, %d), want (%v, %d)", tc.args, handled, code, tc.wantHandled, tc.wantCode)
			}
			if tc.wantOut != "" && !strings.Contains(out.String(), tc.wantOut) {
				t.Fatalf("stdout = %q, want it to contain %q", out.String(), tc.wantOut)
			}
			if tc.wantErr != "" && !strings.Contains(errOut.String(), tc.wantErr) {
				t.Fatalf("stderr = %q, want it to contain %q", errOut.String(), tc.wantErr)
			}
			if tc.wantCode == 2 && out.Len() != 0 {
				t.Fatalf("usage error wrote to stdout: %q", out.String())
			}
		})
	}
	if len(upgradeCalls) != 2 || strings.Join(upgradeCalls[0], " ") != "v1.2.3" || len(upgradeCalls[1]) != 0 {
		t.Fatalf("upgrade seam calls = %q, want [[v1.2.3] []]", upgradeCalls)
	}
}
