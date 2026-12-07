package config

import "testing"

// LEGACY_TOKEN_CREATE (003 HANDOFF §6b.3): default true in this release; false requires
// scopes on every new API token; a typo is a start error like every boolean setting.
func TestLegacyTokenCreate_DefaultAndParse(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    bool
		wantErr bool
	}{
		{"", true, false},
		{"true", true, false},
		{"false", false, false},
		{"0", false, false},
		{"maybe", false, true},
	} {
		t.Setenv("LEGACY_TOKEN_CREATE", tc.value)
		cfg, err := LoadServiceConfig()
		if tc.wantErr {
			if err == nil {
				t.Errorf("LEGACY_TOKEN_CREATE=%q: no error", tc.value)
			}
			continue
		}
		if err != nil || cfg.LegacyTokenCreate != tc.want {
			t.Errorf("LEGACY_TOKEN_CREATE=%q: %v, %v; want %v", tc.value, cfg, err, tc.want)
		}
	}
}
