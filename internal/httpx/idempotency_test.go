package httpx

import (
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
)

// 003 FR-029a: the Idempotency-Key header is optional, 1..128 characters of
// [A-Za-z0-9._:-]; the request fingerprint is stable for the same body.
func TestIdempotency_KeyFormatAndFingerprint(t *testing.T) {
	for key, want := range map[string]bool{
		"":                       true,
		"run-123-1":              true,
		"a.b_c:d-e":              true,
		strings.Repeat("k", 128): true,
		strings.Repeat("k", 129): false,
		"has space":              false,
		"slash/not-allowed":      false,
		"unicode-é":              false,
	} {
		c := app.NewContext(0)
		if key != "" {
			c.Request.Header.Set(IdempotencyHeader, key)
		}
		got, ok := IdempotencyKey(c)
		if ok != want || (ok && got != key) {
			t.Errorf("IdempotencyKey(%q) = %q, %v; want ok=%v", key, got, ok, want)
		}
	}
	if RequestFingerprint([]byte(`{"tag":"v1"}`)) != RequestFingerprint([]byte(`{"tag":"v1"}`)) ||
		RequestFingerprint([]byte(`{"tag":"v1"}`)) == RequestFingerprint([]byte(`{"tag":"v2"}`)) {
		t.Error("the fingerprint must be stable for one body and differ between bodies")
	}
}
