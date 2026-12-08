package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// 003 G (FR-060, FL5, FL15): agent feedback is stored once per (token, requestId), limited to 10 an
// hour per token, at most 4000 characters, and swept after 90 days.

func newFeedbackStore(t *testing.T) (*FeedbackStore, *time.Time) {
	t.Helper()
	db := newTestDB(t)
	if _, err := db.Exec(agentFeedbackDDL); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	s := NewFeedbackStore(db)
	s.now = func() time.Time { return now }
	return s, &now
}

func TestMCP_ToolFeedbackStoreAddsAndDedups(t *testing.T) {
	s, _ := newFeedbackStore(t)
	id1, created, err := s.Submit("tok1", "req-1", "the hint of health_timeout is vague")
	if err != nil || !created || id1 == 0 {
		t.Fatalf("first submit: id=%d created=%v err=%v", id1, created, err)
	}
	id2, created, err := s.Submit("tok1", "req-1", "a different text, same request")
	if err != nil || created || id2 != id1 {
		t.Fatalf("repeat of the same requestId: id=%d created=%v err=%v, want the first id and created=false", id2, created, err)
	}
	if n := s.Count(); n != 1 {
		t.Errorf("%d rows, want 1", n)
	}
	id3, created, err := s.Submit("tok2", "req-1", "another token, same requestId")
	if err != nil || !created || id3 == id1 {
		t.Errorf("another token with the same requestId must be stored: id=%d created=%v err=%v", id3, created, err)
	}
}

func TestMCP_ToolFeedbackStoreWithoutRequestIDNeverCollides(t *testing.T) {
	s, _ := newFeedbackStore(t)
	for i := 0; i < 3; i++ {
		if _, created, err := s.Submit("tok1", "", "no request id"); err != nil || !created {
			t.Fatalf("submit %d: created=%v err=%v", i, created, err)
		}
	}
	if n := s.Count(); n != 3 {
		t.Errorf("%d rows, want 3", n)
	}
}

func TestMCP_ToolFeedbackStoreRateLimit(t *testing.T) {
	s, now := newFeedbackStore(t)
	for i := 0; i < FeedbackPerHour; i++ {
		if _, _, err := s.Submit("tok1", "", "text"); err != nil {
			t.Fatalf("submit %d: %v", i, err)
		}
	}
	if _, _, err := s.Submit("tok1", "", "one too many"); !errors.Is(err, ErrFeedbackRateLimited) {
		t.Fatalf("err = %v, want ErrFeedbackRateLimited", err)
	}
	if _, created, err := s.Submit("tok2", "", "another token"); err != nil || !created {
		t.Errorf("the limit is per token: created=%v err=%v", created, err)
	}
	// A repeat of an old requestId is a dedup hit, not a new row, so it is not counted against the limit.
	*now = now.Add(61 * time.Minute)
	if _, created, err := s.Submit("tok1", "", "an hour later"); err != nil || !created {
		t.Errorf("the window slides: created=%v err=%v", created, err)
	}
}

func TestMCP_ToolFeedbackStoreValidation(t *testing.T) {
	s, _ := newFeedbackStore(t)
	for _, text := range []string{"", "   ", strings.Repeat("x", FeedbackMaxChars+1)} {
		if _, _, err := s.Submit("tok1", "", text); !errors.Is(err, ErrFeedbackInvalid) {
			t.Errorf("text of %d chars: err = %v, want ErrFeedbackInvalid", len(text), err)
		}
	}
	if _, _, err := s.Submit("tok1", "bad request id with spaces!", "text"); !errors.Is(err, ErrFeedbackInvalid) {
		t.Errorf("a bad requestId: err = %v", err)
	}
	if _, _, err := s.Submit("", "", "text"); !errors.Is(err, ErrFeedbackInvalid) {
		t.Errorf("an empty token id: err = %v", err)
	}
	if _, _, err := s.Submit("tok1", "", strings.Repeat("é", FeedbackMaxChars)); err != nil {
		t.Errorf("4000 characters (multi-byte) must fit: %v", err)
	}
}

func TestMCP_ToolFeedbackStoreRedactsBeforeStoring(t *testing.T) {
	s, _ := newFeedbackStore(t)
	secret := "ghp_" + strings.Repeat("a", 36)
	id, _, err := s.Submit("tok1", "", "my token is "+secret+" and Authorization: Bearer abcdefghijklmnop1234567890")
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Text(id)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, secret) || strings.Contains(got, "abcdefghijklmnop1234567890") {
		t.Errorf("a credential was stored: %q", got)
	}
}

func TestMCP_ToolFeedbackStoreSweep(t *testing.T) {
	s, now := newFeedbackStore(t)
	if _, _, err := s.Submit("tok1", "", "old"); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(91 * 24 * time.Hour)
	if _, _, err := s.Submit("tok1", "", "new"); err != nil {
		t.Fatal(err)
	}
	n, err := s.Sweep(now.Add(-FeedbackRetention))
	if err != nil || n != 1 {
		t.Fatalf("swept %d, err %v, want 1", n, err)
	}
	if s.Count() != 1 {
		t.Errorf("%d rows left, want 1", s.Count())
	}
}
