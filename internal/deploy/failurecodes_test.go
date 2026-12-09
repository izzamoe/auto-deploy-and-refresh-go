package deploy

import (
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// 003 B (FR-029, NFR-010, contracts/failure-codes.md §1): every failure code of the closed
// OpenAPI enum has a static hint (plain text, at most 200 characters, no format verbs)
// and a retryable flag (null only for unknown_legacy); the Go list and the OpenAPI enum
// are the same set.
func TestFailureCodes_TableComplete(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromFile("../../api/admin-api.v1.openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	ref := doc.Components.Schemas["FailureCode"]
	if ref == nil || ref.Value == nil {
		t.Fatal("no FailureCode schema in the OpenAPI document")
	}
	var openapi []string
	for _, v := range ref.Value.Enum {
		openapi = append(openapi, v.(string))
	}
	slices.Sort(openapi)
	goCodes := slices.Clone(AllFailureCodes())
	slices.Sort(goCodes)
	if !slices.Equal(goCodes, openapi) {
		t.Fatalf("Go failure codes %v != OpenAPI enum %v", goCodes, openapi)
	}
	for _, code := range openapi {
		info, ok := FailureCodeInfo(code)
		if !ok {
			t.Errorf("%s has no hint/retryable entry", code)
			continue
		}
		if info.Hint == "" || len(info.Hint) > 200 || strings.Contains(info.Hint, "%") {
			t.Errorf("%s hint %q: want 1-200 characters without %%", code, info.Hint)
		}
		if (info.Retryable == nil) != (code == FailUnknownLegacy) {
			t.Errorf("%s retryable = %v, want null only for unknown_legacy", code, info.Retryable)
		}
	}
	if _, ok := FailureCodeInfo("no_such_code"); ok {
		t.Error("an unknown code has an entry")
	}
	// Spot checks of the contract table.
	for code, want := range map[string]bool{FailDownloadFailed: true, FailHealthCrashloop: false, FailInterrupted: true, FailGitHubAuth: false} {
		if info, _ := FailureCodeInfo(code); info.Retryable == nil || *info.Retryable != want {
			t.Errorf("%s retryable = %v, want %v", code, info.Retryable, want)
		}
	}
}
