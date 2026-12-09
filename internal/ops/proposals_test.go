package ops

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/store"
	_ "modernc.org/sqlite"
)

// 003 F (FR-030..FR-034, contracts/proposals.md): the proposal service. A scoped token
// proposes a dangerous action; the owner approves it in a session; the token executes it once,
// only while the state it was approved against has not changed. The service is tested here
// without HTTP, with a fake action whose state the test controls.

const (
	proposalSecretValue = "synthetic-proposal-secret-0123456789"
	proposalReason      = "rotate the key after the leak"
)

// fakeAction is a dangerous action whose current state ("fingerprint") the test sets.
type fakeAction struct {
	name  string
	class string

	state   string
	runs    int
	runErr  error
	gotSec  string
	gotPrm  map[string]any
	gotApp  string
	prepErr error
}

func (a *fakeAction) Name() string { return a.name }

func (a *fakeAction) Prepare(in PrepareInput) (*Prepared, error) {
	if a.prepErr != nil {
		return nil, a.prepErr
	}
	var p struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(in.Params, &p); err != nil || p.Name == "" {
		return nil, &ValidationError{Fields: []FieldError{{Field: "params.name", Message: "name is required"}}}
	}
	params := map[string]any{"name": p.Name}
	prepared := &Prepared{Params: params, Class: a.class, Summary: "change " + p.Name,
		Diff: []DiffField{{Field: p.Name, To: strp("changed")}}}
	if p.Value != "" {
		params["fingerprint"] = Fingerprint(p.Value)
		prepared.Secret = p.Value
		prepared.Diff = []DiffField{{Field: p.Name, To: strp("••• (changed, fingerprint " + Fingerprint(p.Value) + ")"), Secret: true}}
	}
	return prepared, nil
}

func (a *fakeAction) Fingerprint(appID string, params map[string]any) (string, error) {
	return a.state, nil
}

func (a *fakeAction) Run(in RunInput) (*ActionResult, error) {
	a.runs++
	a.gotSec, a.gotPrm, a.gotApp = in.Secret, in.Params, in.AppID
	if a.runErr != nil {
		return nil, a.runErr
	}
	return &ActionResult{Event: "fake.done", Body: map[string]any{"done": true}, Stored: map[string]any{"done": true}}, nil
}

func strp(s string) *string { return &s }

type proposalFixture struct {
	t       *testing.T
	p       *Proposals
	store   *store.ProposalStore
	apps    *store.AppStore
	app     *store.App
	other   *store.App
	action  *fakeAction
	secrets *fakeAction
	now     time.Time
}

func newProposalFixture(t *testing.T) *proposalFixture {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "proposals.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	queue, err := store.NewDeployQueue(db, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	apps, err := store.NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	ps, err := store.NewProposalStore(db)
	if err != nil {
		t.Fatal(err)
	}
	a, err := apps.Create("alpha", "synthetic-secret-aaaaaaaaaaaaaaaaaaaaaaaa", "/opt/alpha/alpha", "alpha.service", "owner/alpha", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	b, err := apps.Create("beta", "synthetic-secret-bbbbbbbbbbbbbbbbbbbbbbbb", "/opt/beta/beta", "beta.service", "owner/beta", "beta")
	if err != nil {
		t.Fatal(err)
	}
	f := &proposalFixture{t: t, store: ps, apps: apps, app: a, other: b,
		action:  &fakeAction{name: "service.stop", class: store.ProposalClassHigh, state: "state-1"},
		secrets: &fakeAction{name: "env.secret_set", class: store.ProposalClassHigh, state: "state-1"},
		now:     time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
	f.p = NewProposals(ProposalsConfig{Store: ps, Apps: apps, Actions: []Action{f.action, f.secrets}, Now: func() time.Time { return f.now }})
	return f
}

// agent is a scoped token with the given scopes on the given apps.
func agent(id string, scopes []string, apps ...string) Caller {
	return Caller{Scoped: true, TokenID: id, TokenName: "agent-" + id, Scopes: scopes, AppIDs: apps}
}

func (f *proposalFixture) propose(c Caller, action, appID, params string) *ProposalView {
	f.t.Helper()
	v, err := f.p.Create(c, ProposeRequest{Action: action, AppID: appID, Params: json.RawMessage(params), Reason: proposalReason})
	if err != nil {
		f.t.Fatalf("propose %s: %v", action, err)
	}
	return v
}

func TestProposals_OpsProposeApproveExecute(t *testing.T) {
	f := newProposalFixture(t)
	tok := agent("tok1", []string{"dangerous"}, f.app.ID)
	v := f.propose(tok, "service.stop", f.app.ID, `{"name":"x"}`)
	if v.Status != store.ProposalPending || v.Class != store.ProposalClassHigh || v.AppName != "alpha" || v.Action != "service.stop" {
		t.Fatalf("created = %+v", v)
	}
	if v.CreatedBy.TokenID != "tok1" || v.CreatedBy.TokenName != "agent-tok1" {
		t.Errorf("createdBy = %+v", v.CreatedBy)
	}
	if !v.ExpiresAt.Equal(f.now.Add(30 * time.Minute)) {
		t.Errorf("expiresAt = %v, want createdAt + 30 minutes", v.ExpiresAt)
	}
	want, _ := ActionHash("service.stop", &f.app.ID, map[string]any{"name": "x"}, "state-1")
	if v.ActionHash != want {
		t.Errorf("actionHash = %s, want %s (sha256 of the canonical envelope)", v.ActionHash, want)
	}
	if v.UntrustedReason != proposalReason {
		t.Errorf("untrustedReason = %q", v.UntrustedReason)
	}

	if _, err := f.p.Execute(tok, v.ID); !errors.Is(err, ErrProposalNotApproved) {
		t.Fatalf("execute while pending: %v, want ErrProposalNotApproved", err)
	}
	if f.action.runs != 0 {
		t.Fatal("the action ran before approval")
	}
	f.now = f.now.Add(time.Minute)
	ap, err := f.p.Approve(v.ID, Decision{UserID: "u1"})
	if err != nil || ap.Status != store.ProposalApproved || ap.DecidedAt == nil {
		t.Fatalf("approve = %+v, %v", ap, err)
	}
	res, err := f.p.Execute(tok, v.ID)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Proposal.Status != store.ProposalExecuted || res.Proposal.ExecutedAt == nil || res.Result == nil || res.Result.Event != "fake.done" {
		t.Fatalf("execute result = %+v / %+v", res.Proposal, res.Result)
	}
	if f.action.runs != 1 || f.action.gotApp != f.app.ID || f.action.gotPrm["name"] != "x" {
		t.Errorf("action ran %d times with app %q params %v", f.action.runs, f.action.gotApp, f.action.gotPrm)
	}
}

func TestProposals_OpsExecuteTwiceFails(t *testing.T) {
	f := newProposalFixture(t)
	tok := agent("tok1", []string{"dangerous"}, f.app.ID)
	v := f.propose(tok, "service.stop", f.app.ID, `{"name":"x"}`)
	if _, err := f.p.Approve(v.ID, Decision{UserID: "u1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.p.Execute(tok, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.p.Execute(tok, v.ID); !errors.Is(err, ErrProposalAlreadyExecuted) {
		t.Fatalf("second execute: %v, want ErrProposalAlreadyExecuted", err)
	}
	if f.action.runs != 1 {
		t.Errorf("the action ran %d times, want 1 (single use)", f.action.runs)
	}
}

// The approval is bound to the state it was given for: the action does not run, and the
// proposal fails with proposal_stale.
func TestProposals_OpsStaleAfterStateChange(t *testing.T) {
	f := newProposalFixture(t)
	tok := agent("tok1", []string{"dangerous"}, f.app.ID)
	v := f.propose(tok, "service.stop", f.app.ID, `{"name":"x"}`)
	if _, err := f.p.Approve(v.ID, Decision{UserID: "u1"}); err != nil {
		t.Fatal(err)
	}
	f.action.state = "state-2" // the app changed after the approval
	if _, err := f.p.Execute(tok, v.ID); !errors.Is(err, ErrProposalStale) {
		t.Fatalf("execute after a state change: %v, want ErrProposalStale", err)
	}
	if f.action.runs != 0 {
		t.Fatal("a stale proposal ran")
	}
	got, err := f.p.Get(tok, v.ID)
	if err != nil || got.Status != store.ProposalFailed || got.FailureCode != "proposal_stale" {
		t.Fatalf("after stale = %+v, %v, want failed / proposal_stale", got, err)
	}
	// And it stays terminal.
	if _, err := f.p.Execute(tok, v.ID); !errors.Is(err, ErrProposalAlreadyExecuted) {
		t.Errorf("execute of a failed proposal: %v, want ErrProposalAlreadyExecuted", err)
	}
}

func TestProposals_OpsExpired(t *testing.T) {
	f := newProposalFixture(t)
	tok := agent("tok1", []string{"dangerous"}, f.app.ID)
	pending := f.propose(tok, "service.stop", f.app.ID, `{"name":"x"}`)
	approved := f.propose(tok, "service.stop", f.app.ID, `{"name":"y"}`)
	if _, err := f.p.Approve(approved.ID, Decision{UserID: "u1"}); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(31 * time.Minute) // the fake clock passes the TTL; approval does not extend it

	if _, err := f.p.Execute(tok, approved.ID); !errors.Is(err, ErrProposalExpired) {
		t.Errorf("execute after the TTL: %v, want ErrProposalExpired", err)
	}
	if _, err := f.p.Approve(pending.ID, Decision{UserID: "u1"}); !errors.Is(err, ErrProposalExpired) {
		t.Errorf("approve after the TTL: %v, want ErrProposalExpired", err)
	}
	if f.action.runs != 0 {
		t.Fatal("an expired proposal ran")
	}
	for _, id := range []string{pending.ID, approved.ID} {
		if got, _ := f.p.Get(tok, id); got.Status != store.ProposalExpired {
			t.Errorf("%s = %s, want expired", id, got.Status)
		}
	}
}

func TestProposals_OpsSweepExpiresAndReportsIDs(t *testing.T) {
	f := newProposalFixture(t)
	tok := agent("tok1", []string{"dangerous"}, f.app.ID)
	old := f.propose(tok, "service.stop", f.app.ID, `{"name":"x"}`)
	f.now = f.now.Add(40 * time.Minute)
	fresh := f.propose(tok, "service.stop", f.app.ID, `{"name":"y"}`)
	ids, err := f.p.Sweep()
	if err != nil || len(ids) != 1 || ids[0] != old.ID {
		t.Fatalf("Sweep = %v, %v, want only %s", ids, err, old.ID)
	}
	if got, _ := f.p.Get(tok, fresh.ID); got.Status != store.ProposalPending {
		t.Errorf("a proposal inside its TTL was swept: %s", got.Status)
	}
}

func TestProposals_OpsNotOwnerAndScopeRevoked(t *testing.T) {
	f := newProposalFixture(t)
	tok := agent("tok1", []string{"dangerous"}, f.app.ID)
	v := f.propose(tok, "service.stop", f.app.ID, `{"name":"x"}`)
	if _, err := f.p.Approve(v.ID, Decision{UserID: "u1"}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.p.Execute(agent("tok2", []string{"dangerous"}, f.app.ID), v.ID); !errors.Is(err, ErrProposalNotOwner) {
		t.Errorf("another token executes: %v, want ErrProposalNotOwner", err)
	}
	if _, err := f.p.Get(agent("tok2", []string{"dangerous", "apps:read"}, f.app.ID), v.ID); !errors.Is(err, ErrProposalNotOwner) {
		t.Errorf("another token reads: %v, want ErrProposalNotOwner", err)
	}
	// The creator lost the scope after the proposal was approved.
	if _, err := f.p.Execute(agent("tok1", []string{"apps:read"}, f.app.ID), v.ID); !errors.Is(err, ErrInsufficientScope) {
		t.Errorf("scope revoked: %v, want ErrInsufficientScope", err)
	}
	// ... or the app left its grant (hidden, like everywhere else: not found).
	if _, err := f.p.Execute(agent("tok1", []string{"dangerous"}, f.other.ID), v.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("app left the grant: %v, want ErrNotFound", err)
	}
	if f.action.runs != 0 {
		t.Fatal("a refused execution ran the action")
	}
	// The refusals did not burn the proposal: the owner token still executes it.
	if _, err := f.p.Execute(tok, v.ID); err != nil {
		t.Errorf("owner execute after refusals: %v", err)
	}
}

func TestProposals_OpsCreateRules(t *testing.T) {
	f := newProposalFixture(t)
	req := func(action, app, params, reason string) ProposeRequest {
		return ProposeRequest{Action: action, AppID: app, Params: json.RawMessage(params), Reason: reason}
	}
	dangerous := agent("t", []string{"dangerous"}, f.app.ID)
	secretsOnly := agent("t", []string{"secrets:write"}, f.app.ID)
	nothing := agent("t", []string{"apps:read", "deploy"}, f.app.ID)

	if _, err := f.p.Create(nothing, req("service.stop", f.app.ID, `{"name":"x"}`, "r")); !errors.Is(err, ErrInsufficientScope) {
		t.Errorf("a token with neither dangerous nor secrets:write: %v, want ErrInsufficientScope", err)
	}
	if _, err := f.p.Create(secretsOnly, req("service.stop", f.app.ID, `{"name":"x"}`, "r")); !errors.Is(err, ErrInsufficientScope) {
		t.Errorf("secrets:write proposing a non-secret action: %v, want ErrInsufficientScope", err)
	}
	if _, err := f.p.Create(secretsOnly, req("env.secret_set", f.app.ID, `{"name":"x"}`, "r")); err != nil {
		t.Errorf("secrets:write proposing env.secret_set: %v", err)
	}
	if _, err := f.p.Create(dangerous, req("env.secret_set", f.app.ID, `{"name":"x"}`, "r")); err != nil {
		t.Errorf("dangerous proposing env.secret_set: %v", err)
	}
	if _, err := f.p.Create(dangerous, req("service.stop", f.other.ID, `{"name":"x"}`, "r")); !errors.Is(err, ErrNotFound) {
		t.Errorf("an app outside the grant: %v, want ErrNotFound", err)
	}
	if _, err := f.p.Create(dangerous, req("service.stop", "no-such-app", `{"name":"x"}`, "r")); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown app: %v, want ErrNotFound", err)
	}
	if _, err := f.p.Create(dangerous, req("rm.rf", f.app.ID, `{}`, "r")); !errors.Is(err, ErrUnsupportedAction) {
		t.Errorf("an action outside the closed list: %v, want ErrUnsupportedAction", err)
	}
	var ve *ValidationError
	for name, r := range map[string]ProposeRequest{
		"empty reason":   req("service.stop", f.app.ID, `{"name":"x"}`, "  "),
		"long reason":    req("service.stop", f.app.ID, `{"name":"x"}`, strings.Repeat("a", 1001)),
		"invalid params": req("service.stop", f.app.ID, `{}`, "r"),
	} {
		if _, err := f.p.Create(dangerous, r); !errors.As(err, &ve) {
			t.Errorf("%s: %v, want a *ValidationError", name, err)
		}
	}
	// A session cannot create a proposal: there would be no token to execute it.
	if _, err := f.p.Create(Caller{}, req("service.stop", f.app.ID, `{"name":"x"}`, "r")); !errors.Is(err, ErrInsufficientScope) {
		t.Errorf("a session creating a proposal: %v, want ErrInsufficientScope", err)
	}
	// legacy_full (not Scoped, has a token id) may propose.
	if _, err := f.p.Create(Caller{TokenID: "legacy"}, req("service.stop", f.app.ID, `{"name":"x"}`, "r")); err != nil {
		t.Errorf("a legacy_full token proposing: %v", err)
	}
}

func TestProposals_OpsHighestNeedsReauth(t *testing.T) {
	f := newProposalFixture(t)
	f.action.class = store.ProposalClassHighest
	tok := agent("tok1", []string{"dangerous"}, f.app.ID)
	v := f.propose(tok, "service.stop", f.app.ID, `{"name":"x"}`)
	if v.Class != store.ProposalClassHighest {
		t.Fatalf("class = %s", v.Class)
	}
	if _, err := f.p.Approve(v.ID, Decision{UserID: "u1"}); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("approve without re-auth: %v, want ErrReauthRequired", err)
	}
	if got, _ := f.p.Get(tok, v.ID); got.Status != store.ProposalPending {
		t.Errorf("a refused approval changed the status to %s", got.Status)
	}
	re := f.now
	if ap, err := f.p.Approve(v.ID, Decision{UserID: "u1", ReauthAt: &re}); err != nil || ap.Status != store.ProposalApproved {
		t.Errorf("approve with re-auth: %+v, %v", ap, err)
	}
}

func TestProposals_OpsApproveRejectAreOneShot(t *testing.T) {
	f := newProposalFixture(t)
	tok := agent("tok1", []string{"dangerous"}, f.app.ID)
	a := f.propose(tok, "service.stop", f.app.ID, `{"name":"a"}`)
	b := f.propose(tok, "service.stop", f.app.ID, `{"name":"b"}`)
	if _, err := f.p.Reject(a.ID, "u1"); err != nil {
		t.Fatal(err)
	}
	var st *ProposalStateError
	if _, err := f.p.Approve(a.ID, Decision{UserID: "u1"}); !errors.As(err, &st) || st.Status != store.ProposalRejected {
		t.Errorf("approve after reject: %v, want a state error naming rejected", err)
	}
	if _, err := f.p.Execute(tok, a.ID); !errors.Is(err, ErrProposalNotApproved) {
		t.Errorf("execute a rejected proposal: %v, want ErrProposalNotApproved", err)
	}
	if _, err := f.p.Approve(b.ID, Decision{UserID: "u1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.p.Reject(b.ID, "u1"); !errors.As(err, &st) || st.Status != store.ProposalApproved {
		t.Errorf("reject after approve: %v, want a state error naming approved", err)
	}
	if _, err := f.p.Approve("no-such-id", Decision{UserID: "u1"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("approve of an unknown id: %v, want ErrNotFound", err)
	}
}

// The proposed secret value reaches the action once, at execution, and appears nowhere else:
// not in a view, not in the stored params or result, not after the proposal is terminal.
func TestProposals_OpsSecretValueNeverReturned(t *testing.T) {
	f := newProposalFixture(t)
	tok := agent("tok1", []string{"secrets:write"}, f.app.ID)
	params := `{"name":"API_TOKEN","value":"` + proposalSecretValue + `"}`
	v := f.propose(tok, "env.secret_set", f.app.ID, params)
	if raw, _ := json.Marshal(v); strings.Contains(string(raw), proposalSecretValue) {
		t.Fatalf("the created view carries the secret value: %s", raw)
	}
	if len(v.Diff) != 1 || v.Diff[0].To == nil || !strings.Contains(*v.Diff[0].To, Fingerprint(proposalSecretValue)) || !v.Diff[0].Secret {
		t.Errorf("diff = %+v, want a secret field shown by fingerprint", v.Diff)
	}
	if held, _ := f.store.SecretPayload(v.ID); held != proposalSecretValue {
		t.Fatalf("the store holds %q, want the secret value until the proposal is terminal", held)
	}
	list, err := f.p.List(tok, ProposalListFilter{})
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %v, %v", list, err)
	}
	if raw, _ := json.Marshal(list); strings.Contains(string(raw), proposalSecretValue) {
		t.Fatalf("the list carries the secret value: %s", raw)
	}

	if _, err := f.p.Approve(v.ID, Decision{UserID: "u1"}); err != nil {
		t.Fatal(err)
	}
	res, err := f.p.Execute(tok, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if f.secrets.gotSec != proposalSecretValue {
		t.Errorf("the action received %q, want the proposed value", f.secrets.gotSec)
	}
	if raw, _ := json.Marshal(res); strings.Contains(string(raw), proposalSecretValue) {
		t.Fatalf("the execute answer carries the secret value: %s", raw)
	}
	if held, _ := f.store.SecretPayload(v.ID); held != "" {
		t.Errorf("the executed proposal still holds the secret value")
	}
	stored, _ := f.store.Get(v.ID)
	if strings.Contains(stored.ParamsJSON, proposalSecretValue) || strings.Contains(stored.ResultJSON, proposalSecretValue) {
		t.Errorf("params_json/result_json carry the secret value: %s %s", stored.ParamsJSON, stored.ResultJSON)
	}
	if !strings.Contains(stored.ParamsJSON, Fingerprint(proposalSecretValue)) {
		t.Errorf("params_json = %s, want the fingerprint of the value", stored.ParamsJSON)
	}
}

// A failure of the action is recorded on the proposal (failed + its code) and returned.
func TestProposals_OpsActionFailureIsRecorded(t *testing.T) {
	f := newProposalFixture(t)
	tok := agent("tok1", []string{"dangerous"}, f.app.ID)
	v := f.propose(tok, "service.stop", f.app.ID, `{"name":"x"}`)
	if _, err := f.p.Approve(v.ID, Decision{UserID: "u1"}); err != nil {
		t.Fatal(err)
	}
	f.action.runErr = ErrServiceAction
	res, err := f.p.Execute(tok, v.ID)
	if !errors.Is(err, ErrServiceAction) {
		t.Fatalf("execute: %v, want the action's error", err)
	}
	if res == nil || res.Proposal.Status != store.ProposalFailed || res.Proposal.FailureCode == "" {
		t.Fatalf("after a failed run = %+v", res)
	}
	if held, _ := f.store.SecretPayload(v.ID); held != "" {
		t.Errorf("a failed proposal holds the secret value")
	}
}

func TestProposals_OpsListFilters(t *testing.T) {
	f := newProposalFixture(t)
	both := agent("tok1", []string{"dangerous", "apps:read"}, "*")
	one := agent("tok2", []string{"dangerous", "apps:read"}, f.app.ID)
	a := f.propose(both, "service.stop", f.app.ID, `{"name":"a"}`)
	b := f.propose(both, "service.stop", f.other.ID, `{"name":"b"}`)
	c := f.propose(one, "service.stop", f.app.ID, `{"name":"c"}`)

	ids := func(vs []ProposalView, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, v := range vs {
			out = append(out, v.ID)
		}
		return out
	}
	// A token lists the proposals it created, inside its grant.
	if got := ids(f.p.List(one, ProposalListFilter{})); len(got) != 1 || got[0] != c.ID {
		t.Errorf("tok2 lists %v, want only %s", got, c.ID)
	}
	if got := ids(f.p.List(both, ProposalListFilter{AppID: f.other.ID})); len(got) != 1 || got[0] != b.ID {
		t.Errorf("tok1 appId filter lists %v, want only %s", got, b.ID)
	}
	// The owner (a session, Caller{}) lists everything, newest first.
	all := ids(f.p.List(Caller{}, ProposalListFilter{}))
	if len(all) != 3 || all[0] != c.ID {
		t.Errorf("session lists %v, want all three newest first", all)
	}
	if got := ids(f.p.List(Caller{}, ProposalListFilter{Status: store.ProposalPending, AppID: f.app.ID})); len(got) != 2 {
		t.Errorf("session status+app filter lists %v, want %s and %s", got, a.ID, c.ID)
	}
	if _, err := f.p.Reject(a.ID, "u1"); err != nil {
		t.Fatal(err)
	}
	if got := ids(f.p.List(Caller{}, ProposalListFilter{Status: store.ProposalRejected})); len(got) != 1 || got[0] != a.ID {
		t.Errorf("status=rejected lists %v", got)
	}
}
