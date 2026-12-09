package deploy

import (
	"bufio"
	"os"
	"slices"
	"strings"
	"testing"
)

// 003 SC-008 (contracts/failure-codes.md §4): the 37 historical failures, classified from
// their stored message alone, each get exactly the expected code, so code + hint tell the
// categories apart without reading logs. ClassifyLegacyErrorMsg only serves reports and
// this fixture: it never writes the database (rule 4).
func TestClassifyLegacy_HistoricalFailures(t *testing.T) {
	f, err := os.Open("testdata/legacy-error-messages.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	known := AllFailureCodes()
	n, matched := 0, 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		want, msg, ok := strings.Cut(line, "\t")
		if !ok {
			t.Fatalf("malformed fixture line %q", line)
		}
		if !slices.Contains(known, want) {
			t.Fatalf("fixture expects an unknown code %q", want)
		}
		n++
		if got := ClassifyLegacyErrorMsg(msg); got != want {
			t.Errorf("ClassifyLegacyErrorMsg(%q) = %q, want %q", msg, got, want)
		} else {
			matched++
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 37 {
		t.Fatalf("fixture has %d messages, want the 37 historical failures", n)
	}
	t.Logf("%d/%d historical failures classified", matched, n)
}

// Messages of today's code paths and of the store map to their codes too; an
// unrecognised or empty message is unknown_legacy / "".
func TestClassifyLegacy_CurrentMessages(t *testing.T) {
	for msg, want := range map[string]string{
		"artifact_arch_mismatch: the artifact is built for EM_AARCH64 but this host is amd64": "artifact_arch_mismatch",
		"artifact validation: invalid binary: not an ELF executable":                          "artifact_invalid_elf",
		"artifact validation: empty artifact":                                                 "artifact_empty",
		"download too large: content length 104857601 exceeds max 104857600":                  "artifact_too_large",
		"recovered: process crashed":                                                          "process_crashed",
		"superseded: duplicate active job removed during migration":                           "superseded",
		"cleanup complete; job canceled safely":                                               "canceled",
		"write tmp file: write /srv/a/a.tmp: no space left on device":                         "install_failed",
		"service failed the health check after deploy: service restarted itself 2 time(s) during the health check (restart loop); rolled back to the previous binary and restarted it: deploy rolled back": "health_crashloop",
		"edit app: binaryPath is invalid (must be absolute); this stored value predates input validation":                                                                                                  "app_invalid",
		"something nobody has seen": "unknown_legacy",
		"":                          "",
	} {
		if got := ClassifyLegacyErrorMsg(msg); got != want {
			t.Errorf("ClassifyLegacyErrorMsg(%q) = %q, want %q", msg, got, want)
		}
	}
}
