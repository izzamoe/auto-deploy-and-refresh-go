package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// T097 (data-model §1.11, FR-055): a manifest plan lives 30 minutes, is applied at most once,
// holds no secret value (the parser refused any), and is swept after it expires.

func newPlanStore(t *testing.T) (*ManifestPlanStore, *time.Time) {
	t.Helper()
	db := newHeadDB(t)
	s, err := NewManifestPlanStore(db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	return s, &now
}

func samplePlan() ManifestPlan {
	return ManifestPlan{
		AppID: "app-1", ManifestYAML: "version: 1\napp:\n  name: web\n", ChangesJSON: `[{"path":"app.healthUrl","class":"safe"}]`,
		StateFingerprint: "fp-1", CreatedByToken: "tok-1",
	}
}

func TestManifestPlanStore_CreateGetRoundTrip(t *testing.T) {
	s, _ := newPlanStore(t)
	created, err := s.Create(samplePlan())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(created.ID) != 32 {
		t.Errorf("plan id = %q, want 32 hex characters", created.ID)
	}
	if got := created.ExpiresAt.Sub(created.CreatedAt); got != ManifestPlanTTL || ManifestPlanTTL != 30*time.Minute {
		t.Errorf("ttl = %v, want 30 minutes", got)
	}
	got, err := s.Get(created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.AppID != "app-1" || got.ManifestYAML != samplePlan().ManifestYAML || got.ChangesJSON != samplePlan().ChangesJSON ||
		got.StateFingerprint != "fp-1" || got.CreatedByToken != "tok-1" || got.AppliedAt != nil {
		t.Errorf("round trip = %+v", got)
	}
	if !got.ExpiresAt.Equal(created.ExpiresAt) {
		t.Errorf("expires %v != %v", got.ExpiresAt, created.ExpiresAt)
	}
}

func TestManifestPlanStore_NewAppPlanHasNoAppID(t *testing.T) {
	s, _ := newPlanStore(t)
	p := samplePlan()
	p.AppID = ""
	created, err := s.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(created.ID); got == nil || got.AppID != "" {
		t.Errorf("a new-app plan = %+v", got)
	}
}

func TestManifestPlanStore_ExpiresAfter30Minutes(t *testing.T) {
	s, now := newPlanStore(t)
	created, _ := s.Create(samplePlan())
	*now = now.Add(29*time.Minute + 59*time.Second)
	if _, err := s.Get(created.ID); err != nil {
		t.Fatalf("a plan 29:59 old: %v", err)
	}
	*now = now.Add(2 * time.Second)
	if _, err := s.Get(created.ID); !errors.Is(err, ErrManifestPlanExpired) {
		t.Fatalf("a plan past 30 minutes: err = %v, want ErrManifestPlanExpired", err)
	}
	if err := s.MarkApplied(created.ID); !errors.Is(err, ErrManifestPlanExpired) {
		t.Fatalf("MarkApplied on an expired plan: err = %v, want ErrManifestPlanExpired", err)
	}
}

func TestManifestPlanStore_UnknownPlan(t *testing.T) {
	s, _ := newPlanStore(t)
	if _, err := s.Get("nope"); !errors.Is(err, ErrManifestPlanNotFound) {
		t.Errorf("Get unknown: %v", err)
	}
	if err := s.MarkApplied("nope"); !errors.Is(err, ErrManifestPlanNotFound) {
		t.Errorf("MarkApplied unknown: %v", err)
	}
}

// A plan is applied at most once: the second MarkApplied (a concurrent or repeated apply) loses.
func TestManifestPlanStore_AppliedAtMostOnce(t *testing.T) {
	s, _ := newPlanStore(t)
	created, _ := s.Create(samplePlan())
	if err := s.MarkApplied(created.ID); err != nil {
		t.Fatalf("first MarkApplied: %v", err)
	}
	if err := s.MarkApplied(created.ID); !errors.Is(err, ErrManifestPlanApplied) {
		t.Fatalf("second MarkApplied: err = %v, want ErrManifestPlanApplied", err)
	}
	got, err := s.Get(created.ID)
	if err != nil || got.AppliedAt == nil {
		t.Fatalf("Get after apply: %+v %v", got, err)
	}
}

func TestManifestPlanStore_SizeLimitAndRequiredFields(t *testing.T) {
	s, _ := newPlanStore(t)
	p := samplePlan()
	p.ManifestYAML = strings.Repeat("a", MaxManifestYAML+1)
	if _, err := s.Create(p); err == nil {
		t.Error("a manifest over 64 KiB was stored")
	}
	p = samplePlan()
	p.ManifestYAML = ""
	if _, err := s.Create(p); err == nil {
		t.Error("an empty manifest was stored")
	}
	p = samplePlan()
	p.CreatedByToken = ""
	if _, err := s.Create(p); err != nil {
		t.Errorf("a plan made by a session (no token id) must be storable: %v", err)
	}
}

func TestManifestPlanStore_DeleteExpiredKeepsLivePlans(t *testing.T) {
	s, now := newPlanStore(t)
	old, _ := s.Create(samplePlan())
	*now = now.Add(2 * time.Hour)
	fresh, _ := s.Create(samplePlan())
	n, err := s.DeleteExpired(time.Hour) // expired for more than an hour
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("deleted %d, want 1", n)
	}
	if _, err := s.Get(old.ID); !errors.Is(err, ErrManifestPlanNotFound) {
		t.Errorf("the old plan is still there: %v", err)
	}
	if _, err := s.Get(fresh.ID); err != nil {
		t.Errorf("the fresh plan was swept: %v", err)
	}
}
