package store

import (
	"errors"
	"sync"
	"testing"
	"time"
)

// 003 F (FR-032, FR-034, contracts/proposals.md §2): a proposal moves
// pending -> approved -> executed|failed, or pending -> rejected, or -> expired. Every
// transition is one UPDATE ... WHERE id = ? AND status = ? so a proposal is single-use even
// under concurrent requests, and the proposed secret value never outlives the proposal.

func newProposalStore(t *testing.T) *ProposalStore {
	t.Helper()
	db := newHeadDB(t)
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	s, err := NewProposalStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newProposal(app string, ttl time.Duration, now time.Time) *Proposal {
	return &Proposal{
		Action: "env.secret_set", AppID: app, ParamsJSON: `{"name":"API_TOKEN","fingerprint":"sha256:abc"}`,
		SecretPayload: "synthetic-secret-value", Reason: "rotate the key", ActionHash: "h1", StateFingerprint: "f1",
		Class: ProposalClassHigh, CreatedByToken: "tok1", CreatedAt: now, ExpiresAt: now.Add(ttl),
	}
}

var t0 = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

func TestProposalStore_CreateGet(t *testing.T) {
	s := newProposalStore(t)
	p := newProposal("a1", 30*time.Minute, t0)
	if err := s.Create(p); err != nil {
		t.Fatal(err)
	}
	if len(p.ID) != 32 {
		t.Fatalf("id = %q, want 32 hex chars (16 random bytes)", p.ID)
	}
	got, err := s.Get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ProposalPending || got.Action != "env.secret_set" || got.AppID != "a1" || got.Class != ProposalClassHigh || got.CreatedByToken != "tok1" {
		t.Errorf("proposal = %+v", got)
	}
	if !got.ExpiresAt.Equal(t0.Add(30*time.Minute)) || !got.CreatedAt.Equal(t0) {
		t.Errorf("times = %v %v, want %v +30m", got.CreatedAt, got.ExpiresAt, t0)
	}
	if got.SecretPayload != "" {
		t.Errorf("Get returned the secret payload %q; only SecretPayload(id) may read it", got.SecretPayload)
	}
	if !got.HasSecret {
		t.Errorf("HasSecret = false, want true for a proposal that carries a secret value")
	}
	if v, err := s.SecretPayload(p.ID); err != nil || v != "synthetic-secret-value" {
		t.Errorf("SecretPayload = %q, %v", v, err)
	}
	if _, err := s.Get("nope"); !errors.Is(err, ErrProposalNotFound) {
		t.Errorf("unknown id: %v, want ErrProposalNotFound", err)
	}
}

func TestProposalStore_ApproveRejectAreSingleUse(t *testing.T) {
	s := newProposalStore(t)
	p := newProposal("a1", 30*time.Minute, t0)
	mustNoErr(t, s.Create(p))
	if err := s.Approve(p.ID, "u1", nil, t0.Add(time.Minute)); err != nil {
		t.Fatalf("approve: %v", err)
	}
	got, _ := s.Get(p.ID)
	if got.Status != ProposalApproved || got.DecidedByUser != "u1" || got.DecidedAt == nil {
		t.Errorf("after approve = %+v", got)
	}
	// A second decision loses and says what the state is.
	var st *ProposalStateError
	if err := s.Reject(p.ID, "u1", t0.Add(2*time.Minute)); !errors.As(err, &st) || st.Status != ProposalApproved {
		t.Errorf("reject after approve: %v, want a state error naming approved", err)
	}
	if err := s.Approve(p.ID, "u1", nil, t0.Add(2*time.Minute)); !errors.As(err, &st) {
		t.Errorf("approve twice: %v, want a state error", err)
	}

	p2 := newProposal("a1", 30*time.Minute, t0)
	mustNoErr(t, s.Create(p2))
	mustNoErr(t, s.Reject(p2.ID, "u1", t0.Add(time.Minute)))
	if got, _ := s.Get(p2.ID); got.Status != ProposalRejected {
		t.Errorf("after reject = %+v", got)
	}
	if v, _ := s.SecretPayload(p2.ID); v != "" {
		t.Errorf("a rejected proposal still holds the secret value %q", v)
	}
	if err := s.Approve(p2.ID, "u1", nil, t0); !errors.As(err, &st) || st.Status != ProposalRejected {
		t.Errorf("approve after reject: %v", err)
	}
}

func TestProposalStore_ConcurrentApproveHasOneWinner(t *testing.T) {
	s := newProposalStore(t)
	p := newProposal("a1", 30*time.Minute, t0)
	mustNoErr(t, s.Create(p))
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- s.Approve(p.ID, "u1", nil, t0.Add(time.Minute))
		}()
	}
	wg.Wait()
	close(results)
	wins := 0
	for err := range results {
		if err == nil {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("%d concurrent approvals succeeded, want exactly 1", wins)
	}
}

func TestProposalStore_ExecuteClaimAndFail(t *testing.T) {
	s := newProposalStore(t)
	p := newProposal("a1", 30*time.Minute, t0)
	mustNoErr(t, s.Create(p))
	var st *ProposalStateError
	if err := s.Claim(p.ID, t0.Add(time.Minute)); !errors.As(err, &st) || st.Status != ProposalPending {
		t.Fatalf("claim of a pending proposal: %v, want a state error naming pending", err)
	}
	mustNoErr(t, s.Approve(p.ID, "u1", nil, t0.Add(time.Minute)))
	if err := s.Claim(p.ID, t0.Add(2*time.Minute)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := s.Claim(p.ID, t0.Add(2*time.Minute)); !errors.As(err, &st) || st.Status != ProposalExecuted {
		t.Fatalf("second claim: %v, want a state error naming executed", err)
	}
	got, _ := s.Get(p.ID)
	if got.Status != ProposalExecuted || got.ExecutedAt == nil {
		t.Errorf("after claim = %+v", got)
	}
	if v, _ := s.SecretPayload(p.ID); v != "" {
		t.Errorf("the secret value survives an executed proposal: %q", v)
	}
	mustNoErr(t, s.Finish(p.ID, `{"ok":true}`, ""))
	if got, _ := s.Get(p.ID); got.Status != ProposalExecuted || got.ResultJSON != `{"ok":true}` {
		t.Errorf("after finish = %+v", got)
	}

	p2 := newProposal("a1", 30*time.Minute, t0)
	mustNoErr(t, s.Create(p2))
	mustNoErr(t, s.Approve(p2.ID, "u1", nil, t0))
	mustNoErr(t, s.Claim(p2.ID, t0))
	mustNoErr(t, s.Finish(p2.ID, "", "proposal_stale"))
	if got, _ := s.Get(p2.ID); got.Status != ProposalFailed || got.FailureCode != "proposal_stale" {
		t.Errorf("after a failed execution = %+v, want failed with its code", got)
	}
}

func TestProposalStore_MarkStale(t *testing.T) {
	s := newProposalStore(t)
	p := newProposal("a1", 30*time.Minute, t0)
	mustNoErr(t, s.Create(p))
	mustNoErr(t, s.Approve(p.ID, "u1", nil, t0))
	// A stale proposal fails without being claimed first.
	mustNoErr(t, s.Fail(p.ID, "proposal_stale"))
	got, _ := s.Get(p.ID)
	if got.Status != ProposalFailed || got.FailureCode != "proposal_stale" {
		t.Errorf("after Fail = %+v", got)
	}
	if v, _ := s.SecretPayload(p.ID); v != "" {
		t.Errorf("a failed proposal still holds the secret value %q", v)
	}
	var st *ProposalStateError
	if err := s.Fail(p.ID, "x"); !errors.As(err, &st) {
		t.Errorf("failing a terminal proposal: %v, want a state error", err)
	}
}

func TestProposalStore_ReauthRecorded(t *testing.T) {
	s := newProposalStore(t)
	p := newProposal("a1", 30*time.Minute, t0)
	mustNoErr(t, s.Create(p))
	re := t0.Add(time.Minute)
	mustNoErr(t, s.Approve(p.ID, "u1", &re, re))
	if got, _ := s.Get(p.ID); got.ReauthAt == nil || !got.ReauthAt.Equal(re) {
		t.Errorf("reauth_at = %v, want %v", got.ReauthAt, re)
	}
}

func TestProposalStore_SweepExpired(t *testing.T) {
	s := newProposalStore(t)
	pending := newProposal("a1", 30*time.Minute, t0)
	approved := newProposal("a1", 30*time.Minute, t0)
	executed := newProposal("a1", 30*time.Minute, t0)
	fresh := newProposal("a1", 30*time.Minute, t0.Add(time.Hour))
	for _, p := range []*Proposal{pending, approved, executed, fresh} {
		mustNoErr(t, s.Create(p))
	}
	mustNoErr(t, s.Approve(approved.ID, "u1", nil, t0))
	mustNoErr(t, s.Approve(executed.ID, "u1", nil, t0))
	mustNoErr(t, s.Claim(executed.ID, t0))

	ids, err := s.SweepExpired(t0.Add(45 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 {
		t.Fatalf("swept %v, want the pending and the approved proposal", ids)
	}
	for _, id := range []string{pending.ID, approved.ID} {
		if got, _ := s.Get(id); got.Status != ProposalExpired {
			t.Errorf("%s = %s, want expired", id, got.Status)
		}
		if v, _ := s.SecretPayload(id); v != "" {
			t.Errorf("an expired proposal still holds the secret value")
		}
	}
	if got, _ := s.Get(executed.ID); got.Status != ProposalExecuted {
		t.Errorf("an executed proposal was swept: %s", got.Status)
	}
	if got, _ := s.Get(fresh.ID); got.Status != ProposalPending {
		t.Errorf("a proposal inside its TTL was swept: %s", got.Status)
	}
}

func TestProposalStore_List(t *testing.T) {
	s := newProposalStore(t)
	a := newProposal("a1", time.Hour, t0)
	b := newProposal("a2", time.Hour, t0.Add(time.Minute))
	b.CreatedByToken = "tok2"
	mustNoErr(t, s.Create(a))
	mustNoErr(t, s.Create(b))
	mustNoErr(t, s.Reject(a.ID, "u1", t0))

	all, err := s.List(ProposalFilter{})
	if err != nil || len(all) != 2 || all[0].ID != b.ID {
		t.Fatalf("List() = %v, %v, want both, newest first", ids(all), err)
	}
	if rows, _ := s.List(ProposalFilter{Status: ProposalPending}); len(rows) != 1 || rows[0].ID != b.ID {
		t.Errorf("status=pending: %v", ids(rows))
	}
	if rows, _ := s.List(ProposalFilter{AppID: "a1"}); len(rows) != 1 || rows[0].ID != a.ID {
		t.Errorf("appId=a1: %v", ids(rows))
	}
	if rows, _ := s.List(ProposalFilter{CreatedByToken: "tok2"}); len(rows) != 1 || rows[0].ID != b.ID {
		t.Errorf("a token lists its own proposals only: %v", ids(rows))
	}
	if rows, _ := s.List(ProposalFilter{AppIDs: []string{"a2"}}); len(rows) != 1 || rows[0].ID != b.ID {
		t.Errorf("app id grant filter: %v", ids(rows))
	}
}

func ids(ps []Proposal) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.ID)
	}
	return out
}

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
