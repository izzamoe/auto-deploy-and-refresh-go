package deploy

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/progress"
)

// 003 NC-26 (FR-029): when systemd does not report NRestarts the crash-loop part of the
// health check cannot run. That must be visible — a structured warning
// "crashloop_check_skipped" on the job's progress and in the log with the job id — instead
// of silently passing. The deploy itself still succeeds (a warning, not a failure), and the
// warning is not written to the job's deploy_log (that is the app's untrusted journal).

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type snapshotSink struct {
	mu    sync.Mutex
	snaps []progress.ProgressSnapshot
}

func (s *snapshotSink) PublishProgress(p progress.ProgressSnapshot) {
	s.mu.Lock()
	s.snaps = append(s.snaps, p)
	s.mu.Unlock()
}

func TestHealth_NRestartsUnreadableRecorded(t *testing.T) {
	a := testApp(t.TempDir())
	if err := os.WriteFile(a.BinaryPath, elfBinary("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	stubHealth(t, &healthScript{activeSeq: []string{"active"}}) // "show" fails: NRestarts unreadable

	logs := &syncBuffer{}
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(orig) })

	tracker := progress.NewProgressTracker()
	sink := &snapshotSink{}
	tracker.SetProgressSink(sink)
	if _, err := DeployArtifact(a, "job-nc26", "v2", tracker, deployClientWithBody(elfBinary("new-binary")), nil, nil); err != nil {
		t.Fatalf("a deploy whose crash-loop check was skipped must still succeed: %v", err)
	}

	var logged bool
	for line := range strings.SplitSeq(logs.String(), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if rec["level"] == "WARN" && strings.Contains(rec["msg"].(string), "crashloop_check_skipped") && rec["job_id"] == "job-nc26" {
			logged = true
		}
	}
	if !logged {
		t.Errorf("no WARN log with crashloop_check_skipped and job_id=job-nc26:\n%s", logs.String())
	}

	sink.mu.Lock()
	defer sink.mu.Unlock()
	var shown bool
	for _, s := range sink.snaps {
		if s.JobID == "job-nc26" && s.Message == "crashloop_check_skipped" {
			shown = true
		}
	}
	if !shown {
		t.Errorf("the job's progress never carried the crashloop_check_skipped warning (%d snapshots)", len(sink.snaps))
	}
}
