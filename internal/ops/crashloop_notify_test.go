package ops

import (
	"strings"
	"sync"
	"testing"
)

// T096 (FR-054): the owner's notice of a crash loop. Short, factual, redacted, and honest
// that nothing was rolled back.

type recordNotifier struct {
	mu   sync.Mutex
	text []string
}

func (r *recordNotifier) Notify(t string) {
	r.mu.Lock()
	r.text = append(r.text, t)
	r.mu.Unlock()
}

func TestNotify_CrashloopMessageNamesTheAppTheCountAndThatNothingWasRolledBack(t *testing.T) {
	rec := &recordNotifier{}
	n := NewCrashloopNotifier(func() Notifier { return rec }, nil)
	n.Crashloop(CrashloopNotice{AppID: "a1", AppName: "web-api", Service: "web-api.service", Restarts: 4, Total: 9})
	if len(rec.text) != 1 {
		t.Fatalf("notices = %v, want 1", rec.text)
	}
	msg := rec.text[0]
	for _, want := range []string{"web-api", "web-api.service", "4", "crash loop", "No rollback"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q does not contain %q", msg, want)
		}
	}
	if strings.ContainsAny(msg, "\n\r") {
		t.Errorf("message must be one line: %q", msg)
	}
}

// Names are untrusted text: control characters and length are cleaned, and the redactor of the
// app runs over the whole message.
func TestNotify_CrashloopMessageIsCleanAndRedacted(t *testing.T) {
	rec := &recordNotifier{}
	var redactedFor string
	n := NewCrashloopNotifier(func() Notifier { return rec }, func(appID, text string) string {
		redactedFor = appID
		return strings.ReplaceAll(text, "TOPSECRET", "[redacted]")
	})
	n.Crashloop(CrashloopNotice{AppID: "a1", AppName: "bad\x1b[31m\nname TOPSECRET " + strings.Repeat("x", 500), Service: "s.service", Restarts: 1, Total: 1})
	if redactedFor != "a1" {
		t.Errorf("redactor was asked for app %q, want a1", redactedFor)
	}
	msg := rec.text[0]
	if strings.Contains(msg, "TOPSECRET") || strings.ContainsAny(msg, "\x1b\n") {
		t.Errorf("message not clean/redacted: %q", msg)
	}
	if len(msg) > 600 {
		t.Errorf("message is %d bytes, want it capped", len(msg))
	}
}

func TestNotify_CrashloopWithoutANotifierDoesNothing(t *testing.T) {
	NewCrashloopNotifier(func() Notifier { return nil }, nil).Crashloop(CrashloopNotice{AppID: "a1", Restarts: 1})
	var none *CrashloopNotifier
	none.Crashloop(CrashloopNotice{AppID: "a1", Restarts: 1}) // a nil notifier is fine
}
