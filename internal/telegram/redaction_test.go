package telegram

import (
	"strings"
	"testing"
)

// 003 E (FR-016): every Telegram message goes through the redactor's patterns, whoever
// queued it (the caller may not know the app's secrets).
func TestRedaction_TelegramNotifyRedactsPatterns(t *testing.T) {
	m := NewManager(Config{})
	m.Notify("deploy failed: token ghp_SYNTHETICSYNTHETICSYNTHETIC00 and https://user:p4ssw0rd@example.invalid/x\nEnvironment=BOT_TOKEN=\"123:abc\"")
	select {
	case text := <-m.jobs:
		for _, leak := range []string{"ghp_SYNTHETIC", "p4ssw0rd", "123:abc"} {
			if strings.Contains(text, leak) {
				t.Errorf("queued Telegram text leaks %q: %q", leak, text)
			}
		}
	default:
		t.Fatal("nothing queued")
	}
}
