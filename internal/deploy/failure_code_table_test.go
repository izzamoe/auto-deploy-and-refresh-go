package deploy

import (
	"bytes"
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/cancel"
	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 B (FR-029, SC-007, contracts/failure-codes.md §1): every way a deploy fails maps to
// exactly one failure code, by error type (errors.Is/As), never by matching the message.
// One case per row of the contract table; the rows whose source is a later feature or
// lives outside internal/deploy are covered elsewhere (see the skips and
// internal/coordinator/failure_code_test.go, internal/store/failure_code_store_test.go).

// statusClient answers every request with status, contentLength and body.
func statusClient(status int, contentLength int64, body []byte) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)),
			Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: contentLength, Request: r,
		}, nil
	})}
}

// systemctlScript answers restart / show LoadState / is-active / show NRestarts.
type systemctlScript struct {
	restartErrs []error // per restart call; the last one repeats
	restartOut  string
	loadState   string
	isActive    string
	restarts    int
}

func (s *systemctlScript) run(name string, args ...string) ([]byte, error) {
	switch name {
	case "restart":
		i := min(s.restarts, len(s.restartErrs)-1)
		s.restarts++
		if len(s.restartErrs) == 0 || s.restartErrs[i] == nil {
			return []byte("ok"), nil
		}
		return []byte(s.restartOut), s.restartErrs[i]
	case "is-active":
		st := s.isActive
		if st == "" {
			st = "active"
		}
		if st != "active" {
			return []byte(st + "\n"), errors.New("exit status 3")
		}
		return []byte("active\n"), nil
	case "show":
		if strings.Contains(strings.Join(args, " "), "LoadState") && s.loadState != "" {
			return []byte(s.loadState + "\n"), nil
		}
		return nil, errors.New("show unsupported")
	}
	return nil, nil
}

type failureCase struct {
	name        string
	want        string
	rolledBack  bool
	noOldBinary bool
	client      *http.Client
	resolver    ArtifactResolver
	systemctl   *systemctlScript
	setup       func(t *testing.T, app *store.App)
	control     func(t *testing.T, app *store.App) (*cancel.CancelService, string)
	msgPrefix   string // rule 6: the v1 errorMsg prefix stays
}

func TestFailureCode_DeployTable(t *testing.T) {
	good := elfBinary("new-binary")
	notFound := errors.New("exit status 5")
	restartErr := errors.New("exit status 1")
	cases := []failureCase{
		{name: "asset 404", want: "artifact_not_found", client: statusClient(http.StatusNotFound, 0, nil)},
		{name: "GitHub 401", want: "github_auth", client: statusClient(http.StatusUnauthorized, 0, nil)},
		{name: "GitHub 403", want: "github_auth", client: statusClient(http.StatusForbidden, 0, nil)},
		{name: "truncated download", want: "download_failed", client: statusClient(http.StatusOK, 100, []byte("short"))},
		{name: "over 100 MiB", want: "artifact_too_large", client: statusClient(http.StatusOK, maxArtifactBytes+1, []byte("x"))},
		{name: "empty asset", want: "artifact_empty", client: statusClient(http.StatusOK, 0, nil)},
		{name: "not an ELF", want: "artifact_invalid_elf", client: deployClientWithBody([]byte("#!/bin/sh\necho hi\n"))},
		{name: "foreign architecture", want: "artifact_arch_mismatch", msgPrefix: "artifact_arch_mismatch:",
			client: deployClientWithBody(buildELF(foreignMachine(), elf.ET_EXEC, "foreign"))},
		{name: "digest mismatch", want: "artifact_digest_mismatch", msgPrefix: "artifact_digest_mismatch:",
			client: deployClientWithBody(good), resolver: digestResolver{digest: "sha256:" + strings.Repeat("0", 64)}},
		{name: "digest required but missing", want: "artifact_digest_missing", msgPrefix: "artifact_digest_missing:",
			client: deployClientWithBody(good), resolver: digestResolver{}, setup: func(_ *testing.T, a *store.App) { a.RequireDigest = true }},
		{name: "stored app invalid", want: "app_invalid", client: deployClientWithBody(good),
			setup: func(_ *testing.T, a *store.App) { a.ServiceName = "bad name; rm" }},
		{name: "chmod fails", want: "install_failed", client: deployClientWithBody(good),
			setup: func(t *testing.T, _ *store.App) {
				stubChmod(t, func(string, os.FileMode) error { return errors.New("read-only file system") })
			}},
		{name: "unit not found", want: "unit_missing", client: deployClientWithBody(good),
			systemctl: &systemctlScript{restartErrs: []error{notFound}, restartOut: "Unit test.service not found.", loadState: "not-found"}},
		{name: "restart fails, rollback ok", want: "restart_failed", rolledBack: true, client: deployClientWithBody(good),
			systemctl: &systemctlScript{restartErrs: []error{restartErr, nil}, loadState: "loaded"}},
		{name: "never active", want: "health_timeout", rolledBack: true, client: deployClientWithBody(good),
			systemctl: &systemctlScript{isActive: "activating", loadState: "loaded"}},
		{name: "health URL not 2xx", want: "health_url_failed", rolledBack: true, client: deployClientWithBody(good),
			setup: func(t *testing.T, a *store.App) {
				a.HealthURL = "http://127.0.0.1:9/health"
				orig := healthHTTPGet
				healthHTTPGet = func(string) (int, error) { return http.StatusInternalServerError, nil }
				t.Cleanup(func() { healthHTTPGet = orig })
			}},
		{name: "rollback restart fails", want: "rollback_failed", client: deployClientWithBody(good),
			systemctl: &systemctlScript{restartErrs: []error{restartErr}, loadState: "loaded"}},
		{name: "first deploy, restart fails", want: "rollback_unavailable", noOldBinary: true, client: deployClientWithBody(good),
			systemctl: &systemctlScript{restartErrs: []error{restartErr}, loadState: "loaded"}},
		{name: "cancel requested", want: "canceled", client: deployClientWithBody(good),
			control: func(t *testing.T, a *store.App) (*cancel.CancelService, string) {
				q := newTestQueue(t, 10)
				svc := cancel.NewCancelService(q)
				id := dequeueJob(t, q, a.ID, "v2")
				if _, err := svc.RequestJobCancel(id); err != nil {
					t.Fatal(err)
				}
				return svc, id
			}},
		{name: "cancel store unreadable", want: "internal_error", client: deployClientWithBody(good),
			control: func(t *testing.T, a *store.App) (*cancel.CancelService, string) {
				q := newTestQueue(t, 10)
				svc := cancel.NewCancelService(q)
				id := dequeueJob(t, q, a.ID, "v2")
				_ = q.DB().Close() // every checkpoint now fails
				return svc, id
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app := testApp(t.TempDir())
			if !tc.noOldBinary {
				if err := os.WriteFile(app.BinaryPath, elfBinary("old-binary"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			stubDeploySleep(t)
			script := tc.systemctl
			if script == nil {
				script = &systemctlScript{loadState: "loaded"}
			}
			stubSystemctl(t, script.run)
			if tc.setup != nil {
				tc.setup(t, app)
			}
			var control *cancel.CancelService
			jobID := "job-fc"
			if tc.control != nil {
				control, jobID = tc.control(t, app)
			}
			_, err := DeployArtifactContext(context.Background(), app, jobID, "v2", progress.NewProgressTracker(), tc.client, control, tc.resolver)
			if err == nil {
				t.Fatalf("deploy succeeded, want failure %s", tc.want)
			}
			if got := FailureCodeOf(err); got != tc.want {
				t.Errorf("FailureCodeOf(%q) = %q, want %q", err, got, tc.want)
			}
			if got := errors.Is(err, store.ErrRolledBack); got != tc.rolledBack {
				t.Errorf("rolled back = %v, want %v (%v)", got, tc.rolledBack, err)
			}
			if tc.msgPrefix != "" && !strings.HasPrefix(err.Error(), tc.msgPrefix) {
				t.Errorf("errorMsg %q lost its v1 prefix %q", err, tc.msgPrefix)
			}
		})
	}
}

// The health crash loop needs the restart counter to move during the samples.
func TestFailureCode_HealthCrashloop(t *testing.T) {
	app := testApp(t.TempDir())
	if err := os.WriteFile(app.BinaryPath, elfBinary("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	stubHealth(t, &healthScript{activeSeq: []string{"active"}, restartsSeq: []string{"0", "1"}})
	_, err := DeployArtifact(app, "job-loop", "v2", progress.NewProgressTracker(), deployClientWithBody(elfBinary("new-binary")), nil, nil)
	if got := FailureCodeOf(err); got != "health_crashloop" || !errors.Is(err, store.ErrRolledBack) {
		t.Fatalf("FailureCodeOf(%v) = %q rolledBack=%v, want health_crashloop + rolled back", err, got, errors.Is(err, store.ErrRolledBack))
	}
}

// A success has no code; an error the deploy package did not classify is internal_error.
func TestFailureCode_SuccessAndUnclassified(t *testing.T) {
	if got := FailureCodeOf(nil); got != "" {
		t.Errorf("FailureCodeOf(nil) = %q, want empty", got)
	}
	if got := FailureCodeOf(errors.New("something new")); got != "internal_error" {
		t.Errorf("unclassified error = %q, want internal_error", got)
	}
	wrapped := fmt.Errorf("outer: %w", WithFailureCode("download_failed", errors.New("reset")))
	if got := FailureCodeOf(wrapped); got != "download_failed" {
		t.Errorf("wrapped code = %q, want download_failed", got)
	}
}

// Rows whose source arrives with a later task of 003.
func TestFailureCode_LaterRows(t *testing.T) {
	t.Run("unit_write_failed", func(t *testing.T) { t.Skip("source arrives with the atomic config apply (Fase 2, T083)") })
	t.Run("rollback_unhealthy", func(t *testing.T) { t.Skip("source arrives with the post-rollback health check (Fase 2, T082)") })
}
