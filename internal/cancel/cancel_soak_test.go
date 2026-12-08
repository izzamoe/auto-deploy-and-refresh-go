package cancel

import "testing"

// T095 (FR-053): a cancel requested during the soak window is handled like one during the
// health check: the new binary is already installed and running, so roll back and clean up.
func TestCancelDecision_SoakRollsBackAndCleansUp(t *testing.T) {
	t.Parallel()
	d := cancelDecisionForStatus("job1", JobStatusCancelRequested, DeployPhaseSoak)
	if d.Action != CancelActionRollbackCleanup || !d.RequiresRollback || !d.RequiresCleanup {
		t.Fatalf("soak decision = %+v, want rollback and cleanup", d)
	}
	// without a cancel request the soak just continues
	if d := cancelDecisionForStatus("job1", JobStatusInProgress, DeployPhaseSoak); d.Action != CancelActionContinue {
		t.Fatalf("soak without a cancel request = %+v, want continue", d)
	}
}
