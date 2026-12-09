package config

import "testing"

// 003 FR-045 (R-H1): RELEASE_CACHE_PER_APP defaults to 3, 0 turns the cache off, a negative or
// non-numeric value is refused.
func TestReleaseCache_Config(t *testing.T) {
	cfg, err := LoadServiceConfig()
	if err != nil || cfg.ReleaseCachePerApp != 3 {
		t.Fatalf("default = %+v, %v; want 3", cfg, err)
	}
	t.Setenv("RELEASE_CACHE_PER_APP", "0")
	if cfg, err := LoadServiceConfig(); err != nil || cfg.ReleaseCachePerApp != 0 {
		t.Errorf("0 -> %+v, %v; want off", cfg, err)
	}
	t.Setenv("RELEASE_CACHE_PER_APP", "5")
	if cfg, err := LoadServiceConfig(); err != nil || cfg.ReleaseCachePerApp != 5 {
		t.Errorf("5 -> %+v, %v", cfg, err)
	}
	for _, bad := range []string{"-1", "three", "2.5"} {
		t.Setenv("RELEASE_CACHE_PER_APP", bad)
		if _, err := LoadServiceConfig(); err == nil {
			t.Errorf("RELEASE_CACHE_PER_APP=%q: no error", bad)
		}
	}
}
