package progress

import "testing"

// T095 (FR-053): "soak" is a progress stage: the frame encodes, and the phase at the end
// of a job that failed during the soak is soak (not the rollback it triggered).
func TestSoakStage_EncodesAndIsThePhaseAtEnd(t *testing.T) {
	t.Parallel()
	if ProgressStageSoak != "soak" {
		t.Fatalf("ProgressStageSoak = %q, want soak", ProgressStageSoak)
	}
	if _, err := EncodeProgressFrame(ProgressFrame{
		AppID: "app1", JobID: "job1", Tag: "v1", Stage: ProgressStageSoak, Status: ProgressStatusInProgress, Percent: -1,
	}); err != nil {
		t.Fatalf("a soak frame must encode: %v", err)
	}
	pt := NewProgressTracker()
	pt.Start("app1", "job1", "v1")
	pt.SetPhase("app1", ProgressStageHealthcheck)
	pt.SetPhase("app1", ProgressStageSoak)
	if snap, _ := pt.Snapshot("app1"); snap == nil || snap.Phase != ProgressStageSoak {
		t.Fatalf("snapshot = %+v, want phase soak", snap)
	}
	pt.SetPhase("app1", ProgressStageRollback)
	pt.Fail("app1")
	if phase, rolled := pt.PhaseAtEnd("app1", "job1"); phase != ProgressStageSoak || !rolled {
		t.Fatalf("phase at end = %q rolled back = %v, want soak and true", phase, rolled)
	}
}
