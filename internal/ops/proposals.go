package ops

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/izzamoe/auto-deploy/internal/events"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// Proposals (003 F, FR-030..FR-036, contracts/proposals.md): a scoped token cannot run a
// dangerous action; it proposes it, the owner approves it in a session, and the token that
// proposed it executes it once. The approval is bound to the exact action and to the state
// it was given for (actionHash, anti-TOCTOU), expires after a TTL and is single use.
//
// The service knows no action: each one is an Action registered by the adaptor, which owns the
// validators and stores the action needs. The proposed secret value is held in the store only
// until the proposal is terminal and reaches the action once, at execution.

// DefaultProposalTTL is how long a proposal lives from its creation (approval does not
// extend it; contracts/proposals.md §2).
const DefaultProposalTTL = 30 * time.Minute

const maxReasonLen = 1000

// DiffField is one line of the server-rendered diff of a proposal. A secret value is never
// shown: To names its fingerprint.
type DiffField struct {
	Field  string  `json:"field"`
	From   *string `json:"from"`
	To     *string `json:"to"`
	Secret bool    `json:"secret,omitempty"`
}

// PrepareInput is what an Action validates at proposal time.
type PrepareInput struct {
	AppID  string
	Params json.RawMessage
}

// Prepared is an action's reading of a proposal request: the canonical params (a secret value
// only as its fingerprint), the value itself to hold until execution, the class and the text
// the owner reviews.
type Prepared struct {
	Params  map[string]any
	Secret  string
	Class   string // store.ProposalClassHigh | store.ProposalClassHighest
	Summary string
	Diff    []DiffField
}

// RunInput is what an Action executes: the stored canonical params and the secret value.
type RunInput struct {
	AppID  string
	Params map[string]any
	Secret string
}

// ActionResult is what an execution produced. Body is answered once and may carry a one-time
// secret; Stored is what the proposal keeps (never a secret). Event and Attrs are the audit
// event of the action (e.g. app.deleted); Events are published by the adaptor afterwards.
type ActionResult struct {
	Event  string
	Attrs  []any
	Body   map[string]any
	Stored map[string]any
	Events []events.Event
	// After runs once the adaptor has written the audit row and published Events (e.g. ask the
	// service watcher for an immediate round).
	After func()
}

// ResultEventer is implemented by an action that names its audit event, so a failed execution
// is audited under the same event name as a successful one (with outcome failed).
type ResultEventer interface{ ResultEvent() string }

// Action is one dangerous action of the closed list (contracts/proposals.md §1).
type Action interface {
	Name() string
	// Prepare validates the request strictly and returns its canonical form.
	Prepare(in PrepareInput) (*Prepared, error)
	// Fingerprint is the fingerprint of the state the action acts on, now.
	Fingerprint(appID string, params map[string]any) (string, error)
	// Run executes the action.
	Run(in RunInput) (*ActionResult, error)
}

// Describer is implemented by an action that can render its summary and diff from the stored
// canonical params alone (secret values only as fingerprints). Without it a generic rendering
// of the params is shown.
type Describer interface {
	Describe(appID string, params map[string]any) (string, []DiffField)
}

// FailureCoder is implemented by an action error that names its failure code.
type FailureCoder interface{ FailureCode() string }

// ProposalStateError: a decision lost because the proposal was not in the status it needs.
type ProposalStateError = store.ProposalStateError

// ProposalCreator is the token that made a proposal.
type ProposalCreator struct {
	TokenID   string `json:"tokenId"`
	TokenName string `json:"tokenName,omitempty"`
}

// ProposalView is a proposal as an API answers it (OpenAPI Proposal). It never carries the
// secret value.
type ProposalView struct {
	ID              string          `json:"proposalId"`
	Action          string          `json:"action"`
	AppID           string          `json:"appId,omitempty"`
	AppName         string          `json:"appName,omitempty"`
	Status          string          `json:"status"`
	Class           string          `json:"class"`
	Summary         string          `json:"summary"`
	Diff            []DiffField     `json:"diff"`
	UntrustedReason string          `json:"untrustedReason,omitempty"`
	ActionHash      string          `json:"actionHash"`
	CreatedBy       ProposalCreator `json:"createdBy"`
	CreatedAt       time.Time       `json:"createdAt"`
	ExpiresAt       time.Time       `json:"expiresAt"`
	DecidedAt       *time.Time      `json:"decidedAt"`
	ExecutedAt      *time.Time      `json:"executedAt"`
	FailureCode     string          `json:"failureCode,omitempty"`
}

// ProposeRequest is ProposalCreateRequest.
type ProposeRequest struct {
	Action string
	AppID  string
	Params json.RawMessage
	Reason string
}

// Decision is the owner's decision on a proposal. ReauthAt is the time the owner proved the
// password; it is required to approve a highest-class proposal.
type Decision struct {
	UserID   string
	ReauthAt *time.Time
}

// ProposalListFilter narrows List.
type ProposalListFilter struct {
	Status string
	AppID  string
}

// ExecuteResult is the answer of an execution; Result is nil when the action did not run to
// the end (then the error says why and Proposal shows the recorded status).
type ExecuteResult struct {
	Proposal *ProposalView
	Result   *ActionResult
	// Event is the audit event name of the execution when the action failed (the action's own
	// event, or "proposal.executed" for an action that names none).
	Event string
}

// ExecuteOption adjusts one Execute call.
type ExecuteOption func(*executeOptions)

type executeOptions struct{ beforeRun func() }

// BeforeRun registers f to run once the execution is allowed and just before it starts
// (the adaptor writes its "attempted" audit row there, FR-018). It is not called for a
// refused request.
func BeforeRun(f func()) ExecuteOption { return func(o *executeOptions) { o.beforeRun = f } }

// ProposalsConfig builds the service.
type ProposalsConfig struct {
	Store   *store.ProposalStore
	Apps    AppSource
	Actions []Action
	Now     func() time.Time // default time.Now
	TTL     time.Duration    // default DefaultProposalTTL
	// Notifier is told about every proposal created (Telegram, FR-035); nil = nobody.
	Notifier ProposalAnnouncer
}

// Proposals is the proposal service.
type Proposals struct {
	cfg     ProposalsConfig
	actions map[string]Action
}

// NewProposals builds the service.
func NewProposals(cfg ProposalsConfig) *Proposals {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.TTL <= 0 {
		cfg.TTL = DefaultProposalTTL
	}
	p := &Proposals{cfg: cfg, actions: map[string]Action{}}
	for _, a := range cfg.Actions {
		p.actions[a.Name()] = a
	}
	return p
}

// Has reports whether the action is registered.
func (p *Proposals) Has(action string) bool { _, ok := p.actions[action]; return ok }

// canPropose: a token proposes with the dangerous scope, or with secrets:write for the secret
// variable actions only.
func canPropose(c Caller, action string) bool {
	if c.HasScope(scopeDangerous) {
		return true
	}
	return c.HasScope(scopeSecretsWrite) && (action == "env.secret_set" || action == "env.secret_unset")
}

// Create stores a pending proposal made by the token c.
func (p *Proposals) Create(c Caller, req ProposeRequest) (*ProposalView, error) {
	if c.TokenID == "" {
		return nil, ErrInsufficientScope // a session has no token to execute it with
	}
	act, ok := p.actions[req.Action]
	if !ok {
		return nil, ErrUnsupportedAction
	}
	if !canPropose(c, req.Action) {
		return nil, ErrInsufficientScope
	}
	reason := strings.TrimSpace(req.Reason)
	switch {
	case reason == "":
		return nil, &ValidationError{Fields: []FieldError{{Field: "reason", Message: "reason is required"}}}
	case utf8.RuneCountInString(reason) > maxReasonLen:
		return nil, &ValidationError{Fields: []FieldError{{Field: "reason", Message: "reason must be at most 1000 characters"}}}
	}
	appName := ""
	if req.AppID != "" {
		a, err := p.cfg.Apps.Get(req.AppID)
		if err != nil || a == nil || !c.AllowsApp(req.AppID) {
			return nil, ErrNotFound
		}
		appName = a.Name
	}
	prepared, err := act.Prepare(PrepareInput{AppID: req.AppID, Params: req.Params})
	if err != nil {
		return nil, err
	}
	if prepared.Params == nil {
		prepared.Params = map[string]any{}
	}
	if prepared.Class != store.ProposalClassHigh && prepared.Class != store.ProposalClassHighest {
		return nil, fmt.Errorf("proposals: action %s returned class %q", req.Action, prepared.Class)
	}
	fp, err := act.Fingerprint(req.AppID, prepared.Params)
	if err != nil {
		return nil, err
	}
	var appRef *string
	if req.AppID != "" {
		appRef = &req.AppID
	}
	hash, err := ActionHash(req.Action, appRef, prepared.Params, fp)
	if err != nil {
		return nil, err
	}
	paramsJSON, err := CanonicalJSON(prepared.Params)
	if err != nil {
		return nil, err
	}
	now := p.cfg.Now().UTC()
	rec := &store.Proposal{Action: req.Action, AppID: req.AppID, ParamsJSON: string(paramsJSON), SecretPayload: prepared.Secret,
		Reason: reason, ActionHash: hash, StateFingerprint: fp, Class: prepared.Class, CreatedByToken: c.TokenID,
		CreatedAt: now, ExpiresAt: now.Add(p.cfg.TTL)}
	if err := p.cfg.Store.Create(rec); err != nil {
		return nil, err
	}
	rec.HasSecret = prepared.Secret != ""
	rec.Status = store.ProposalPending
	// The view of a proposal just made shows what the action reviewed; later reads render it
	// again from the stored params.
	view := p.view(rec, appName, c.TokenName)
	view.Summary, view.Diff = prepared.Summary, prepared.Diff
	if view.Diff == nil {
		view.Diff = []DiffField{}
	}
	if p.cfg.Notifier != nil {
		p.cfg.Notifier.ProposalCreated(c.BaseURL, *view)
	}
	return view, nil
}

// effectiveStatus is the status the owner and the token see: a live proposal past its TTL is
// expired even before the sweeper writes it.
func (p *Proposals) effectiveStatus(rec *store.Proposal) string {
	if (rec.Status == store.ProposalPending || rec.Status == store.ProposalApproved) && p.cfg.Now().After(rec.ExpiresAt) {
		return store.ProposalExpired
	}
	return rec.Status
}

func (p *Proposals) view(rec *store.Proposal, appName, tokenName string) *ProposalView {
	v := &ProposalView{ID: rec.ID, Action: rec.Action, AppID: rec.AppID, AppName: appName, Status: p.effectiveStatus(rec),
		Class: rec.Class, UntrustedReason: rec.Reason, ActionHash: rec.ActionHash,
		CreatedBy: ProposalCreator{TokenID: rec.CreatedByToken, TokenName: tokenName},
		CreatedAt: rec.CreatedAt, ExpiresAt: rec.ExpiresAt, DecidedAt: rec.DecidedAt, ExecutedAt: rec.ExecutedAt, FailureCode: rec.FailureCode}
	var params map[string]any
	dec := json.NewDecoder(strings.NewReader(rec.ParamsJSON))
	dec.UseNumber()
	_ = dec.Decode(&params)
	if d, ok := p.actions[rec.Action].(Describer); ok {
		v.Summary, v.Diff = d.Describe(rec.AppID, params)
	} else {
		v.Summary, v.Diff = genericDescribe(rec.Action, appName, params)
	}
	if v.Diff == nil {
		v.Diff = []DiffField{}
	}
	return v
}

// genericDescribe renders canonical params field by field.
func genericDescribe(action, appName string, params map[string]any) (string, []DiffField) {
	summary := action
	if appName != "" {
		summary += " on " + appName
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	diff := make([]DiffField, 0, len(keys))
	for _, k := range keys {
		raw, _ := json.Marshal(params[k])
		to := strings.Trim(string(raw), `"`)
		diff = append(diff, DiffField{Field: k, To: &to, Secret: strings.Contains(strings.ToLower(k), "fingerprint")})
	}
	return summary, diff
}

func (p *Proposals) appName(appID string) string {
	if appID == "" {
		return ""
	}
	if a, err := p.cfg.Apps.Get(appID); err == nil && a != nil {
		return a.Name
	}
	return ""
}

// tokenName is the name of the creating token when the caller is that token.
func (p *Proposals) viewFor(c Caller, rec *store.Proposal) *ProposalView {
	name := ""
	if c.TokenID == rec.CreatedByToken {
		name = c.TokenName
	}
	return p.view(rec, p.appName(rec.AppID), name)
}

func (p *Proposals) load(id string) (*store.Proposal, error) {
	rec, err := p.cfg.Store.Get(id)
	if errors.Is(err, store.ErrProposalNotFound) {
		return nil, ErrNotFound
	}
	return rec, err
}

// owns is the access rule of a token to a proposal: only the one that made it. A session
// (the owner) reaches every proposal.
func owns(c Caller, rec *store.Proposal) bool {
	return c.TokenID == "" || c.TokenID == rec.CreatedByToken
}

// Get returns a proposal to its creator token or to a session.
func (p *Proposals) Get(c Caller, id string) (*ProposalView, error) {
	rec, err := p.load(id)
	if err != nil {
		return nil, err
	}
	if !owns(c, rec) {
		return nil, ErrProposalNotOwner
	}
	return p.viewFor(c, rec), nil
}

// List returns proposals, newest first: a session sees every proposal, a token the ones it
// made.
func (p *Proposals) List(c Caller, f ProposalListFilter) ([]ProposalView, error) {
	sf := store.ProposalFilter{AppID: f.AppID, CreatedByToken: c.TokenID}
	switch f.Status {
	case store.ProposalRejected, store.ProposalExecuted, store.ProposalFailed:
		sf.Status = f.Status
	}
	recs, err := p.cfg.Store.List(sf)
	if err != nil {
		return nil, err
	}
	out := make([]ProposalView, 0, len(recs))
	for i := range recs {
		v := p.viewFor(c, &recs[i])
		if f.Status != "" && v.Status != f.Status {
			continue
		}
		out = append(out, *v)
	}
	return out, nil
}

// decide runs the checks every decision shares and returns the proposal.
func (p *Proposals) decide(id string) (*store.Proposal, error) {
	rec, err := p.load(id)
	if err != nil {
		return nil, err
	}
	if rec.Status != store.ProposalPending {
		return nil, &ProposalStateError{Status: p.effectiveStatus(rec)}
	}
	if p.effectiveStatus(rec) == store.ProposalExpired {
		return nil, ErrProposalExpired
	}
	return rec, nil
}

func (p *Proposals) decided(err error) error {
	var st *ProposalStateError
	if errors.As(err, &st) && st.Status == store.ProposalExpired {
		return ErrProposalExpired
	}
	if errors.Is(err, store.ErrProposalNotFound) {
		return ErrNotFound
	}
	return err
}

// Approve moves a pending proposal to approved. A highest-class proposal needs d.ReauthAt.
func (p *Proposals) Approve(id string, d Decision) (*ProposalView, error) {
	rec, err := p.decide(id)
	if err != nil {
		return nil, p.decided(err)
	}
	if rec.Class == store.ProposalClassHighest && d.ReauthAt == nil {
		return nil, ErrReauthRequired
	}
	if err := p.cfg.Store.Approve(id, d.UserID, d.ReauthAt, p.cfg.Now().UTC()); err != nil {
		return nil, p.decided(err)
	}
	return p.reload(id)
}

// Reject moves a pending proposal to rejected and drops its secret value.
func (p *Proposals) Reject(id, userID string) (*ProposalView, error) {
	if _, err := p.decide(id); err != nil {
		return nil, p.decided(err)
	}
	if err := p.cfg.Store.Reject(id, userID, p.cfg.Now().UTC()); err != nil {
		return nil, p.decided(err)
	}
	return p.reload(id)
}

func (p *Proposals) reload(id string) (*ProposalView, error) {
	rec, err := p.load(id)
	if err != nil {
		return nil, err
	}
	return p.view(rec, p.appName(rec.AppID), ""), nil
}

// Execute runs an approved proposal for the token that made it, once.
func (p *Proposals) Execute(c Caller, id string, opts ...ExecuteOption) (*ExecuteResult, error) {
	var o executeOptions
	for _, opt := range opts {
		opt(&o)
	}
	rec, err := p.load(id)
	if err != nil {
		return nil, err
	}
	if c.TokenID == "" || c.TokenID != rec.CreatedByToken {
		return nil, ErrProposalNotOwner
	}
	act, ok := p.actions[rec.Action]
	if !ok {
		return nil, ErrUnsupportedAction
	}
	// The grant is read again: a scope or an app taken away after the proposal blocks it.
	if !canPropose(c, rec.Action) {
		return nil, ErrInsufficientScope
	}
	if rec.AppID != "" && !c.AllowsApp(rec.AppID) {
		return nil, ErrNotFound
	}
	switch p.effectiveStatus(rec) {
	case store.ProposalPending, store.ProposalRejected:
		return nil, ErrProposalNotApproved
	case store.ProposalExecuted, store.ProposalFailed:
		return nil, ErrProposalAlreadyExecuted
	case store.ProposalExpired:
		return nil, ErrProposalExpired
	}

	// Anti-TOCTOU: the hash is computed again from the stored params and the state NOW.
	var params map[string]any
	dec := json.NewDecoder(strings.NewReader(rec.ParamsJSON))
	dec.UseNumber()
	if err := dec.Decode(&params); err != nil {
		return nil, fmt.Errorf("proposals: stored params: %w", err)
	}
	fp, err := act.Fingerprint(rec.AppID, params)
	if err != nil {
		return nil, err
	}
	var appRef *string
	if rec.AppID != "" {
		appRef = &rec.AppID
	}
	hash, err := ActionHash(rec.Action, appRef, params, fp)
	if err != nil {
		return nil, err
	}
	if hash != rec.ActionHash {
		if err := p.cfg.Store.Fail(id, "proposal_stale"); err != nil {
			var st *ProposalStateError
			if errors.As(err, &st) {
				return nil, ErrProposalAlreadyExecuted
			}
		}
		return nil, ErrProposalStale
	}

	if o.beforeRun != nil {
		o.beforeRun()
	}
	secret, err := p.cfg.Store.SecretPayload(id)
	if err != nil {
		return nil, err
	}
	if err := p.cfg.Store.Claim(id, p.cfg.Now().UTC()); err != nil {
		var st *ProposalStateError
		if errors.As(err, &st) {
			if st.Status == store.ProposalApproved {
				return nil, ErrProposalNotApproved
			}
			return nil, ErrProposalAlreadyExecuted
		}
		return nil, err
	}

	res, runErr := act.Run(RunInput{AppID: rec.AppID, Params: params, Secret: secret})
	if runErr != nil {
		if err := p.cfg.Store.Finish(id, "", failureCodeOf(runErr)); err != nil {
			return nil, fmt.Errorf("proposals: record failure: %w (action error: %v)", err, runErr)
		}
		after, _ := p.load(id)
		out := &ExecuteResult{Event: "proposal.executed"}
		if re, ok := act.(ResultEventer); ok {
			out.Event = re.ResultEvent()
		}
		if after != nil {
			out.Proposal = p.viewFor(c, after)
		}
		return out, runErr
	}
	stored := ""
	if res != nil && res.Stored != nil {
		raw, err := CanonicalJSON(res.Stored)
		if err != nil {
			return nil, err
		}
		stored = string(bytes.TrimSpace(raw))
	}
	if err := p.cfg.Store.Finish(id, stored, ""); err != nil {
		return nil, fmt.Errorf("proposals: record result: %w", err)
	}
	after, err := p.load(id)
	if err != nil {
		return nil, err
	}
	return &ExecuteResult{Proposal: p.viewFor(c, after), Result: res}, nil
}

// Sweep marks every live proposal past its TTL expired and returns the ids (for the audit
// rows and notifications).
func (p *Proposals) Sweep() ([]string, error) {
	return p.cfg.Store.SweepExpired(p.cfg.Now().UTC())
}

// failureCodeOf names why an action failed, for the proposal record.
func failureCodeOf(err error) string {
	var fc FailureCoder
	var ve *ValidationError
	switch {
	case errors.As(err, &fc):
		return fc.FailureCode()
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, ErrServiceAction):
		return "service_action_failed"
	case errors.Is(err, ErrUnitUnmanaged):
		return "unit_unmanaged"
	case errors.As(err, &ve):
		return "validation_failed"
	}
	return "execution_failed"
}
