package config

import (
	"testing"
	"time"
)

// 003 FR-067 (Q20): ARTIFACT_WAIT_SEC defaults to 120 s, 0 turns the wait off, a negative
// or non-numeric value is refused.
func TestArtifactWait_Config(t *testing.T) {
	cfg, err := LoadServiceConfig()
	if err != nil || cfg.ArtifactWait != 120*time.Second {
		t.Fatalf("default = %v, %v; want 120 s", cfg, err)
	}
	t.Setenv("ARTIFACT_WAIT_SEC", "0")
	if cfg, err := LoadServiceConfig(); err != nil || cfg.ArtifactWait != 0 {
		t.Errorf("ARTIFACT_WAIT_SEC=0 -> %v, %v; want off", cfg, err)
	}
	for _, bad := range []string{"-1", "two minutes"} {
		t.Setenv("ARTIFACT_WAIT_SEC", bad)
		if _, err := LoadServiceConfig(); err == nil {
			t.Errorf("ARTIFACT_WAIT_SEC=%q: no error", bad)
		}
	}
}
