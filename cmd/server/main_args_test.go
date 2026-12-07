package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/llmstxt"
)

// helperMainEnv makes the test binary run main() with the arguments in it
// (separated by \x1f) instead of the tests; see TestHelperProcessMain.
const helperMainEnv = "AUTO_DEPLOY_TEST_RUN_MAIN_ARGS"

// TestHelperProcessMain is not a test: it is the body of the child process started by
// runMainProcess. It runs the real main() with the given command line.
func TestHelperProcessMain(t *testing.T) {
	raw, ok := os.LookupEnv(helperMainEnv)
	if !ok {
		t.Skip("helper process only")
	}
	os.Args = append([]string{"auto-deploy"}, strings.Split(raw, "\x1f")...)
	main()
	os.Exit(0)
}

// runMainProcess runs main() in a child process with args, a clean environment (no
// inherited secrets), a loopback ephemeral listen address and a database path in a
// fresh temp directory, so a regression that boots the server cannot touch the port
// or the state of this machine. It returns the exit code, stdout, stderr and whether
// the database file was created (the first thing a booting server does).
func runMainProcess(t *testing.T, args ...string) (code int, stdout, stderr string, dbCreated bool) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "deploy-queue.db")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperProcessMain$", "-test.count=1")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"TMPDIR=" + dir,
		helperMainEnv + "=" + strings.Join(args, "\x1f"),
		"LISTEN_ADDR=127.0.0.1:0",
		"DEPLOY_QUEUE_DB_PATH=" + dbPath,
	}
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("auto-deploy %q did not exit within 15 s (the server started); stderr:\n%s", args, errOut.String())
	}
	code = 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatalf("run child: %v", err)
	}
	_, statErr := os.Stat(dbPath)
	return code, out.String(), errOut.String(), statErr == nil
}

// TestMain_ArgumentNeverStartsServer is the end-to-end form of FR-052/NC-36: the real
// main(), given any argument, exits without booting (no database opened, no port), with
// 0 for "version" and 2 plus the usage text for anything unknown.
func TestMain_ArgumentNeverStartsServer(t *testing.T) {
	for _, args := range [][]string{{"bogus"}, {"--help-me"}, {"serve"}, {"-h"}, {"version", "extra"}} {
		code, stdout, stderr, dbCreated := runMainProcess(t, args...)
		if args[0] == "version" {
			if code != 0 || !strings.Contains(stdout, llmstxt.Version) {
				t.Errorf("auto-deploy %q: exit %d stdout %q, want 0 and the version", args, code, stdout)
			}
		} else if code != 2 || !strings.Contains(stderr, "Usage") || stdout != "" {
			t.Errorf("auto-deploy %q: exit %d stdout %q stderr %q, want 2 and the usage on stderr", args, code, stdout, stderr)
		}
		if dbCreated {
			t.Errorf("auto-deploy %q opened the database: the server started", args)
		}
	}
}
