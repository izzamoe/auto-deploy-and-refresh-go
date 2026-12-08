package store

import (
	"errors"
	"strings"
	"testing"
)

// T101 (data-model §1.12, FR-058): outgoing webhooks. The HMAC key is returned once, at creation;
// a list never carries it; only enabled webhooks that subscribed to an event are sent it; the
// number of webhooks is bounded.

func newOutgoingStore(t *testing.T) *OutgoingWebhookStore {
	t.Helper()
	s, err := NewOutgoingWebhookStore(newHeadDB(t))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestOutgoingStore_CreateReturnsTheSecretOnceAndListHidesIt(t *testing.T) {
	s := newOutgoingStore(t)
	w, err := s.Create("https://hooks.example.test/a", []string{"deploy.finished"}, true)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if w.ID == "" || len(w.Secret) < 32 {
		t.Fatalf("created = %+v, want an id and a secret of at least 32 characters", w)
	}
	list, err := s.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("List = %v, %v", list, err)
	}
	if list[0].Secret != "" || list[0].ID != w.ID || list[0].URL != "https://hooks.example.test/a" || !list[0].Enabled {
		t.Errorf("listed = %+v (the secret must not come back)", list[0])
	}
}

func TestOutgoingStore_NoEventsMeansAllOfThemAndUnknownEventsAreRefused(t *testing.T) {
	s := newOutgoingStore(t)
	w, err := s.Create("https://hooks.example.test/a", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(w.Events, ",") != "crashloop.detected,deploy.finished,proposal.created" {
		t.Errorf("events = %v, want all three, sorted", w.Events)
	}
	if _, err := s.Create("https://hooks.example.test/b", []string{"deploy.finished", "deploy.finished"}, true); err != nil {
		t.Errorf("a duplicated event is folded, not refused: %v", err)
	}
	if _, err := s.Create("https://hooks.example.test/c", []string{"deploy.exploded"}, true); !errors.Is(err, ErrInvalidOutgoingWebhook) {
		t.Errorf("unknown event: err = %v, want ErrInvalidOutgoingWebhook", err)
	}
}

func TestOutgoingStore_ForEventGivesTheSecretOnlyOfEnabledSubscribers(t *testing.T) {
	s := newOutgoingStore(t)
	a, _ := s.Create("https://a.example.test/", []string{"deploy.finished"}, true)
	_, _ = s.Create("https://b.example.test/", []string{"proposal.created"}, true)
	_, _ = s.Create("https://c.example.test/", []string{"deploy.finished"}, false)
	got, err := s.ForEvent("deploy.finished")
	if err != nil || len(got) != 1 {
		t.Fatalf("ForEvent = %v, %v, want only the enabled subscriber", got, err)
	}
	if got[0].ID != a.ID || got[0].Secret != a.Secret {
		t.Errorf("ForEvent = %+v, want the secret to sign with", got[0])
	}
}

func TestOutgoingStore_DeleteAndNotFound(t *testing.T) {
	s := newOutgoingStore(t)
	w, _ := s.Create("https://a.example.test/", nil, true)
	gone, err := s.Delete(w.ID)
	if err != nil || gone.ID != w.ID || gone.Secret != "" {
		t.Fatalf("Delete = %+v, %v (the deleted webhook is described without its secret)", gone, err)
	}
	if _, err := s.Delete(w.ID); !errors.Is(err, ErrOutgoingWebhookNotFound) {
		t.Errorf("second Delete: err = %v, want ErrOutgoingWebhookNotFound", err)
	}
	if list, _ := s.List(); len(list) != 0 {
		t.Errorf("List = %v after the delete", list)
	}
}

func TestOutgoingStore_RecordResultKeepsTheLastStatusAndAShortError(t *testing.T) {
	s := newOutgoingStore(t)
	w, _ := s.Create("https://a.example.test/", nil, true)
	if err := s.RecordResult(w.ID, 502, strings.Repeat("e", 2000)); err != nil {
		t.Fatal(err)
	}
	list, _ := s.List()
	if list[0].LastStatus != 502 || len(list[0].LastError) == 0 || len(list[0].LastError) > 300 {
		t.Errorf("last = %d %q", list[0].LastStatus, list[0].LastError)
	}
	if err := s.RecordResult(w.ID, 200, ""); err != nil {
		t.Fatal(err)
	}
	if list, _ = s.List(); list[0].LastStatus != 200 || list[0].LastError != "" {
		t.Errorf("after a success: %d %q", list[0].LastStatus, list[0].LastError)
	}
}

func TestOutgoingStore_TheNumberOfWebhooksIsBounded(t *testing.T) {
	s := newOutgoingStore(t)
	for i := 0; i < MaxOutgoingWebhooks; i++ {
		if _, err := s.Create("https://a.example.test/", nil, true); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
	}
	if _, err := s.Create("https://a.example.test/", nil, true); !errors.Is(err, ErrTooManyOutgoingWebhooks) {
		t.Errorf("err = %v, want ErrTooManyOutgoingWebhooks", err)
	}
}
