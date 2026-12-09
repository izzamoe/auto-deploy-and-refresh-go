package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// The tools that only read (contracts/mcp-tools.md §4.1, 4.2, 4.4-4.7, 4.11 get_proposal, 4.13). They
// write no audit row; a refused one is answered as a tool error.

func decodeArgs(args json.RawMessage, into any) {
	_ = json.Unmarshal(args, into) // the input schema already checked the shape
}

// ---- get_context ----------------------------------------------------------------------------

type agentContextOut struct {
	*ops.AgentContext
	Docs map[string]string `json:"docs"`
}

func (s *Services) getContext(_ context.Context, p auth.Principal, _ json.RawMessage) (CallResult, error) {
	if s.Context == nil {
		return toolError("not_implemented", "This tool is not available on this server", "", false), nil
	}
	out, err := s.Context.Agent(grantOf(p), false) // a scoped token never learns how the server is bound
	if err != nil {
		return mapOpsError(err), nil
	}
	return ok(agentContextOut{AgentContext: out, Docs: map[string]string{
		"agentGuide": "/llms-full.txt", "operations": "/llms/07-agent-operations.md",
	}}), nil
}

// ---- get_app_context ------------------------------------------------------------------------

func (s *Services) getAppContext(ctx context.Context, p auth.Principal, args json.RawMessage) (CallResult, error) {
	var in struct {
		App    string `json:"app"`
		Detail string `json:"detail"`
	}
	decodeArgs(args, &in)
	if !p.HasScope(auth.ScopeAppsRead) {
		return errNeedScope(auth.ScopeAppsRead), nil
	}
	if s.Context == nil {
		return toolError("not_implemented", "This tool is not available on this server", "", false), nil
	}
	a, bad := s.app(p, in.App)
	if bad != nil {
		return *bad, nil
	}
	out, err := s.Context.AppFor(ctx, grantOf(p), a.ID, s.callerOf(p), in.Detail == "detailed")
	if err != nil {
		if errors.Is(err, ops.ErrNotFound) {
			return errAppNotFound(), nil
		}
		return mapOpsError(err), nil
	}
	return ok(out), nil
}

// ---- get_deploy -----------------------------------------------------------------------------

// jobOut is a job as the tools show it. The error message of the job travels only as
// untrustedText, and only when asked for.
type jobOut struct {
	JobID         string  `json:"jobId"`
	AppID         string  `json:"appId"`
	AppName       string  `json:"appName"`
	Tag           string  `json:"tag"`
	Status        string  `json:"status"`
	Terminal      bool    `json:"terminal"`
	Trigger       string  `json:"trigger"`
	Phase         string  `json:"phase,omitempty"`
	FailureCode   *string `json:"failureCode"`
	Retryable     *bool   `json:"retryable"`
	Hint          *string `json:"hint"`
	RolledBack    bool    `json:"rolledBack"`
	CreatedAt     string  `json:"createdAt"`
	StartedAt     *string `json:"startedAt"`
	FinishedAt    *string `json:"finishedAt"`
	DurationMs    *int64  `json:"durationMs"`
	UntrustedText string  `json:"untrustedText,omitempty"`
}

func timePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	v := t.UTC().Format(time.RFC3339)
	return &v
}

func (s *Services) jobOut(d *store.JobDetail, appName string, detailed bool) jobOut {
	out := jobOut{
		JobID: d.ID, AppID: d.AppID, AppName: appName, Tag: d.Tag, Status: d.Status, Terminal: store.IsTerminalStatus(d.Status),
		Trigger: d.Trigger, Phase: ops.JobPhase(d), RolledBack: d.RolledBack,
		CreatedAt: d.CreatedAt.UTC().Format(time.RFC3339), StartedAt: timePtr(d.StartedAt), FinishedAt: timePtr(d.FinishedAt),
	}
	if code := ops.JobFailureCode(d); code != "" {
		out.FailureCode = &code
		out.Hint, out.Retryable = ops.JobGuidance(code)
	}
	if d.StartedAt != nil && d.FinishedAt != nil {
		ms := d.FinishedAt.Sub(*d.StartedAt).Milliseconds()
		if ms < 0 {
			ms = 0
		}
		out.DurationMs = &ms
	}
	if detailed && d.ErrorMsg != "" {
		out.UntrustedText = ops.CleanUntrusted(s.redact(d.AppID, d.ErrorMsg), errorTextRunes)
	}
	return out
}

func (s *Services) getDeploy(ctx context.Context, p auth.Principal, args json.RawMessage) (CallResult, error) {
	var in struct {
		JobID   string `json:"jobId"`
		WaitSec int    `json:"waitSec"`
		Detail  string `json:"detail"`
	}
	decodeArgs(args, &in)
	if !p.HasScope(auth.ScopeAppsRead) {
		return errNeedScope(auth.ScopeAppsRead), nil
	}
	d, name, bad := s.job(p, in.JobID)
	if bad != nil {
		return *bad, nil
	}
	if in.WaitSec > 0 && !store.IsTerminalStatus(d.Status) && s.Waiter != nil {
		if w := s.waitJob(ctx, p, d.ID, time.Duration(in.WaitSec)*time.Second); w != nil {
			d = w
		}
	}
	return ok(s.jobOut(d, name, in.Detail == "detailed")), nil
}

// ---- preflight ------------------------------------------------------------------------------

func (s *Services) preflight(ctx context.Context, p auth.Principal, args json.RawMessage) (CallResult, error) {
	var in struct{ App, Tag string }
	decodeArgs(args, &in)
	if !p.HasScope(auth.ScopeAppsRead) {
		return errNeedScope(auth.ScopeAppsRead), nil
	}
	if s.Preflight == nil {
		return toolError("not_implemented", "The preflight is not available on this server", "", false), nil
	}
	a, bad := s.app(p, in.App)
	if bad != nil {
		return *bad, nil
	}
	res, err := s.Preflight.Run(ctx, a.ID, in.Tag)
	if err != nil {
		return mapOpsError(err), nil
	}
	return ok(res), nil
}

// ---- diagnose_failed_deploy -----------------------------------------------------------------

func (s *Services) diagnose(ctx context.Context, p auth.Principal, args json.RawMessage) (CallResult, error) {
	var in struct {
		JobID string `json:"jobId"`
		App   string `json:"app"`
	}
	decodeArgs(args, &in)
	if !p.HasScope(auth.ScopeAppsRead) {
		return errNeedScope(auth.ScopeAppsRead), nil
	}
	if s.Diagnose == nil {
		return toolError("not_implemented", "The diagnosis is not available on this server", "", false), nil
	}
	if in.JobID == "" && in.App == "" {
		return toolError("validation_failed", "Give jobId or app", "app diagnoses the last failed deploy of that app.", false), nil
	}
	req := ops.DiagnoseRequest{WithLog: p.HasScope(auth.ScopeLogsRead), Allowed: p.AllowsApp}
	if in.App != "" {
		a, bad := s.app(p, in.App)
		if bad != nil {
			return *bad, nil
		}
		req.AppID = a.ID
		if in.JobID != "" {
			// the job must be the app's own; another app's job is as unknown as a missing one
			req.AppID, req.JobID = "", in.JobID
			req.Allowed = func(appID string) bool { return appID == a.ID && p.AllowsApp(appID) }
		}
	} else {
		req.JobID = in.JobID
	}
	res, err := s.Diagnose.Run(ctx, req)
	switch {
	case err == nil:
		return ok(res), nil
	case errors.Is(err, ops.ErrNoFailedJob):
		return toolError("not_found", "This app has no failed deploy", "", false), nil
	case errors.Is(err, ops.ErrJobNotFailed):
		return toolError("validation_failed", "That job did not fail", "Use autodeploy_get_deploy to see its status.", false), nil
	}
	return mapOpsError(err), nil
}

// ---- get_logs -------------------------------------------------------------------------------

const (
	errorTextRunes = 2000 // the error message of a job, cleaned
	logMaxLines    = 500
	logLineRunes   = 400
	logReadBytes   = store.MaxJobLogBytes
	logDefaultRead = 100
)

// lineTime reads the time a journalctl line starts with ("Dec 08 22:27:08 host ..."); ok is false
// for a line without one (a continuation), which is then kept.
func lineTime(line string, year int, loc *time.Location) (time.Time, bool) {
	if len(line) < 15 {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("Jan _2 15:04:05", line[:15], loc)
	if err != nil {
		return time.Time{}, false
	}
	return t.AddDate(year, 0, 0), true
}

func (s *Services) getLogs(_ context.Context, p auth.Principal, args json.RawMessage) (CallResult, error) {
	var in struct {
		App    string `json:"app"`
		Source string `json:"source"`
		JobID  string `json:"jobId"`
		Lines  int    `json:"lines"`
		Since  string `json:"since"`
		Grep   string `json:"grep"`
		Cursor string `json:"cursor"`
	}
	decodeArgs(args, &in)
	if !p.HasScope(auth.ScopeLogsRead) {
		return errNeedScope(auth.ScopeLogsRead), nil
	}
	cursor := math.MaxInt
	if in.Cursor != "" {
		n, err := strconv.Atoi(in.Cursor)
		if err != nil || n < 0 {
			return toolError("validation_failed", "cursor must be the nextCursor of a previous get_logs page", "", false), nil
		}
		cursor = n
	}
	a, bad := s.app(p, in.App)
	if bad != nil {
		return *bad, nil
	}
	lines := in.Lines
	if lines <= 0 {
		lines = logDefaultRead
	}
	if lines > logMaxLines {
		lines = logMaxLines
	}
	var since time.Time
	if in.Since != "" {
		t, err := time.Parse(time.RFC3339, in.Since)
		if err != nil {
			return toolError("validation_failed", "since must be an RFC 3339 time", "", false), nil
		}
		since = t
	}

	var text string
	truncated := false
	if in.Source == "job" {
		if in.JobID == "" {
			return toolError("validation_failed", "source job needs jobId", "", false), nil
		}
		d, _, bad := s.job(p, in.JobID)
		if bad != nil {
			return *bad, nil
		}
		if d.AppID != a.ID {
			return errNotFound("Job"), nil
		}
		log, err := s.Queue.GetJobLog(d.ID)
		if err != nil {
			return mapOpsError(err), nil
		}
		text, truncated = log, store.IsTruncatedJobLog(log)
	} else {
		if s.ServiceLog == nil {
			return toolError("not_implemented", "The service log is not available on this server", "", false), nil
		}
		var err error
		text, truncated, err = s.ServiceLog(a.ID, logMaxLines, logReadBytes)
		if err != nil {
			return mapOpsError(err), nil
		}
	}

	// The redactor of an app reads its env and compiles its patterns on every call, so the text is
	// redacted once, not once per line. Redaction replaces text in place; when a replacement spans
	// lines (a key block) the count of lines can differ and the number of redactions is then 1.
	all := strings.Split(strings.TrimRight(text, "\n"), "\n")
	cleanAll := strings.Split(strings.TrimRight(s.redact(a.ID, text), "\n"), "\n")
	if text == "" {
		all, cleanAll = nil, nil
	}
	redactions := 0
	if len(all) != len(cleanAll) {
		redactions = 1
	}
	kept := make([]string, 0, len(all))
	for i, line := range cleanAll {
		clean := line
		if len(all) == len(cleanAll) && clean != all[i] {
			redactions++
		}
		if in.Grep != "" && !strings.Contains(clean, in.Grep) {
			continue
		}
		if !since.IsZero() && in.Source != "job" {
			if t, ok := lineTime(clean, since.Year(), since.Location()); ok && t.Before(since) {
				continue
			}
		}
		kept = append(kept, ops.CleanUntrusted(clean, logLineRunes))
	}
	// A page is the newest `lines` lines before the cursor (the index of the oldest line of the
	// previous page), cut from its old end until it fits the answer budget.
	end := min(len(kept), cursor)
	start := max(0, end-lines)
	for size := pageBytes(kept[start:end]); size > logPageBudget && start < end-1; size = pageBytes(kept[start:end]) {
		start = min(end-1, start+max(1, (size-logPageBudget)/(logLineRunes+8)))
	}
	page := kept[start:end]
	out := map[string]any{"untrustedLog": page, "redactions": redactions}
	if start > 0 {
		truncated = true
		out["nextCursor"] = strconv.Itoa(start)
		out["hint"] = "Older lines remain: pass nextCursor as cursor to read them, or narrow with since, grep or a smaller lines."
	} else if truncated {
		out["hint"] = "The log starts earlier than what is kept; narrow with since or grep to find the part you need."
	}
	out["truncated"] = truncated
	return ok(out), nil
}

// logPageBudget is what the lines of one get_logs page may cost, leaving room in the 80 KiB answer
// for the other fields.
const logPageBudget = MaxResponseBytes - 4096

// pageBytes is what the lines cost once encoded in an answer.
func pageBytes(lines []string) int {
	n := 0
	for _, l := range lines {
		n += len(l) + 3
	}
	return n
}

// ---- get_proposal ---------------------------------------------------------------------------

func (s *Services) getProposal(_ context.Context, p auth.Principal, args json.RawMessage) (CallResult, error) {
	var in struct {
		ProposalID string `json:"proposalId"`
	}
	decodeArgs(args, &in)
	if !p.HasScope(auth.ScopeAppsRead) {
		return errNeedScope(auth.ScopeAppsRead), nil
	}
	if s.Proposals == nil {
		return toolError("not_implemented", "Proposals are not available on this server", "", false), nil
	}
	v, err := s.Proposals.Get(s.callerOf(p), in.ProposalID)
	if err != nil {
		return mapOpsError(err), nil
	}
	return ok(v), nil
}

// ---- list_audit -----------------------------------------------------------------------------

const (
	auditDefaultLimit = 50
	auditMaxLimit     = 200
)

func (s *Services) listAudit(_ context.Context, p auth.Principal, args json.RawMessage) (CallResult, error) {
	var in struct {
		App     string `json:"app"`
		TokenID string `json:"tokenId"`
		Since   string `json:"since"`
		Until   string `json:"until"`
		Limit   int    `json:"limit"`
		Cursor  string `json:"cursor"`
	}
	decodeArgs(args, &in)
	if !p.HasScope(auth.ScopeAuditRead) {
		return errNeedScope(auth.ScopeAuditRead), nil
	}
	if s.Audit == nil {
		return toolError("not_implemented", "The audit log is not available on this server", "", false), nil
	}
	f := store.AuditFilter{TokenID: in.TokenID}
	var bad []string
	parse := func(name, raw string) time.Time {
		if raw == "" {
			return time.Time{}
		}
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			bad = append(bad, name+" must be an RFC 3339 time")
		}
		return t
	}
	f.From, f.To = parse("since", in.Since), parse("until", in.Until)
	var cursor int64
	if in.Cursor != "" {
		n, err := strconv.ParseInt(in.Cursor, 10, 64)
		if err != nil || n < 1 {
			bad = append(bad, "cursor must be the nextCursor of a previous page")
		}
		cursor = n
	}
	if len(bad) > 0 {
		return toolError("validation_failed", strings.Join(bad, "; "), "", false), nil
	}
	limit := in.Limit
	if limit <= 0 {
		limit = auditDefaultLimit
	}
	if limit > auditMaxLimit {
		limit = auditMaxLimit
	}
	if in.App != "" {
		a, res := s.app(p, in.App)
		if res != nil {
			return *res, nil
		}
		f.AppID = a.ID
	}
	// A scoped token reads only the rows of its apps (FR-004).
	f.AppIDs = nil
	if !hasString(p.AppIDs, "*") {
		f.AppIDs = append([]string{}, p.AppIDs...)
	}
	rows, next, err := s.Audit.List(f, cursor, limit)
	if err != nil {
		return errInternal("The audit log could not be read"), nil
	}
	entries := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		params := json.RawMessage(r.ParamsJSON)
		if !json.Valid(params) {
			params = json.RawMessage("{}")
		}
		e := map[string]any{"id": r.ID, "at": r.At, "actorKind": r.ActorKind, "event": r.Event, "params": params, "outcome": r.Outcome}
		for k, v := range map[string]string{
			"userId": r.UserID, "tokenId": r.TokenID, "tokenName": r.TokenName, "agentName": r.AgentName, "agentSession": r.AgentSession,
			"appId": r.AppID, "target": r.Target, "failureCode": r.FailureCode, "requestId": r.RequestID, "ip": r.IP, "proposalId": r.ProposalID,
		} {
			if v != "" {
				e[k] = v
			}
		}
		entries = append(entries, e)
	}
	// A page that would not fit the 80 KiB answer is shortened here, not by ok(), so the cursor
	// continues right after the last row kept and no row is lost between pages.
	size, keep := 0, 0
	for i, e := range entries {
		b, _ := json.Marshal(e)
		if size += len(b) + 1; size > logPageBudget && i > 0 {
			break
		}
		keep = i + 1
	}
	out := map[string]any{}
	if keep < len(entries) {
		entries, next = entries[:keep], rows[keep-1].ID
		out["truncated"] = true
		out["hint"] = "The page was shortened to fit 80 KiB: pass nextCursor as cursor for the rest, or ask for a smaller limit."
	}
	out["entries"] = entries
	if next > 0 {
		out["nextCursor"] = strconv.FormatInt(next, 10)
	}
	return ok(out), nil
}

func hasString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
