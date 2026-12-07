package config

import (
	"testing"
	"time"
)

// 003 FR-026 (Q5, Q16): job wait limits; the hold is capped at 40 s (write timeout 45 s).
func TestJobWait_ConfigDefaultsAndCap(t *testing.T) {
	cfg, err := LoadServiceConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JobWaitMaxHold != 25*time.Second || cfg.JobWaitPerCredential != 4 || cfg.JobWaitGlobal != 32 {
		t.Errorf("defaults = %v %d %d", cfg.JobWaitMaxHold, cfg.JobWaitPerCredential, cfg.JobWaitGlobal)
	}
	t.Setenv("JOB_WAIT_MAX_HOLD", "5m")
	if cfg, err := LoadServiceConfig(); err != nil || cfg.JobWaitMaxHold != 40*time.Second {
		t.Errorf("JOB_WAIT_MAX_HOLD=5m -> %v, %v; want the 40 s cap", cfg, err)
	}
	t.Setenv("JOB_WAIT_MAX_HOLD", "soon")
	if _, err := LoadServiceConfig(); err == nil {
		t.Errorf("JOB_WAIT_MAX_HOLD=soon: no error")
	}
	t.Setenv("JOB_WAIT_MAX_HOLD", "")
	t.Setenv("JOB_WAIT_GLOBAL", "0")
	if _, err := LoadServiceConfig(); err == nil {
		t.Errorf("JOB_WAIT_GLOBAL=0: no error")
	}
}
