package admin

import (
	"errors"
	"strings"

	"github.com/izzamoe/auto-deploy/internal/events"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// ---- gitlab.config ----------------------------------------------------------------------
//
// The GitLab settings of PR #4 (PUT /admin/api/v1/settings/gitlab) are global settings that
// decide where GitLab apps are downloaded from and with which token, the same class as the
// GitHub settings (github.config): a scoped token proposes, the owner approves with the
// password (highest class), then the token that proposed executes. The params take the
// fields of the PUT body; the token is held as the proposal's secret and only its fingerprint
// is stored, shown and audited.

type gitlabConfigAction struct{ h *GitLabConfigHandler }

type gitlabParams struct {
	BaseURL          string `json:"baseUrl,omitempty"`
	Token            string `json:"token,omitempty"`            // input only; never stored
	TokenFingerprint string `json:"tokenFingerprint,omitempty"` // stored in place of the token
	ClearToken       bool   `json:"clearToken,omitempty"`
}

func (a *gitlabConfigAction) Name() string        { return "gitlab.config" }
func (a *gitlabConfigAction) ResultEvent() string { return "settings.gitlab_changed" }

func (a *gitlabConfigAction) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	if err := noApp(in.AppID); err != nil {
		return nil, err
	}
	var p gitlabParams
	if err := strictParams(in.Params, &p); err != nil {
		return nil, err
	}
	if p.TokenFingerprint != "" {
		return nil, paramsInvalid("give the token, not its fingerprint")
	}
	token := strings.TrimSpace(p.Token)
	base := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	if token != "" && p.ClearToken {
		return nil, paramsInvalid("the token is either set or cleared")
	}
	if token == "" && base == "" && !p.ClearToken {
		return nil, paramsInvalid("give baseUrl, token or clearToken:true")
	}
	if base != "" && !validateGitLabBaseURL(base) {
		return nil, &ops.ValidationError{Fields: []ops.FieldError{{Field: "params.baseUrl",
			Message: "GitLab base URL must be an absolute http(s) URL such as https://gitlab.com"}}}
	}
	pr := &ops.Prepared{Class: store.ProposalClassHighest, Params: map[string]any{}}
	if base != "" {
		pr.Params["baseUrl"] = base
	}
	if token != "" {
		pr.Params["tokenFingerprint"] = ops.Fingerprint(token)
		pr.Secret = token
	}
	if p.ClearToken {
		pr.Params["clearToken"] = true
	}
	pr.Summary, pr.Diff = a.Describe("", pr.Params)
	return pr, nil
}

func (a *gitlabConfigAction) Describe(_ string, params map[string]any) (string, []ops.DiffField) {
	var diff []ops.DiffField
	if base, _ := params["baseUrl"].(string); base != "" {
		from := ""
		if cur, err := a.h.store.Get(); err == nil {
			from, _ = a.h.effective(*cur)
		}
		diff = append(diff, ops.DiffField{Field: "gitlabBaseUrl", From: &from, To: str(base)})
	}
	switch fp, _ := params["tokenFingerprint"].(string); {
	case params["clearToken"] == true:
		diff = append(diff, ops.DiffField{Field: "gitlabToken", From: str("•••"), To: nil, Secret: true})
	case fp != "":
		diff = append(diff, ops.DiffField{Field: "gitlabToken", From: str("•••"), To: str("••• (changed, fingerprint " + fp + ")"), Secret: true})
	}
	return "Change the GitLab settings", diff
}

func (a *gitlabConfigAction) Fingerprint(string, map[string]any) (string, error) {
	cur, err := a.h.store.Get()
	if err != nil {
		return "", err
	}
	return hashParts("gitlab", cur.BaseURL, ops.Fingerprint(cur.Token)), nil
}

func (a *gitlabConfigAction) Run(in ops.RunInput) (*ops.ActionResult, error) {
	cur, err := a.h.store.Get()
	if err != nil {
		return nil, err
	}
	next := *cur
	if base, _ := in.Params["baseUrl"].(string); base != "" {
		next.BaseURL = base
	}
	if fp, _ := in.Params["tokenFingerprint"].(string); fp != "" {
		if in.Secret == "" {
			return nil, &actionError{"secret_missing", errors.New("the proposed value is gone")}
		}
		next.Token = in.Secret
	}
	if in.Params["clearToken"] == true {
		next.Token = ""
	}
	if err := a.h.store.Save(next); err != nil {
		return nil, err
	}
	a.h.apply(next)
	resp := a.h.responseFor(next)
	return &ops.ActionResult{
		Event:  "settings.gitlab_changed",
		Body:   map[string]any{"status": "updated", "baseUrl": resp.BaseURL, "tokenSet": resp.TokenSet, "tokenSource": resp.TokenSource},
		Stored: map[string]any{"baseUrl": resp.BaseURL, "hasToken": next.Token != ""},
		Events: []events.Event{events.SettingsChanged(events.SectionGitLab)},
	}, nil
}
