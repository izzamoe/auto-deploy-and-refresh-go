package mcp

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/izzamoe/auto-deploy/internal/auth"
)

// plan_manifest / apply_manifest (003 L, FR-055, contracts/mcp-tools.md §4.12): thin adaptors over
// ops.Manifests, which owns the rules (what is safe, what needs the owner, once-only plans).

// planManifest reads and plans a manifest. For the audit log it is a read (nothing of any app
// changes); the plan it stores only lives for 30 minutes.
func (s *Services) planManifest(_ context.Context, p auth.Principal, args json.RawMessage) (CallResult, error) {
	var in struct {
		Manifest string `json:"manifest"`
	}
	decodeArgs(args, &in)
	if s.Manifests == nil {
		return toolError("not_implemented", "Manifests are not available on this server", "", false), nil
	}
	if !p.HasScope(auth.ScopeAppsRead) {
		return errNeedScope(auth.ScopeAppsRead), nil
	}
	v, err := s.Manifests.Plan(s.callerOf(p), in.Manifest)
	if err != nil {
		return mapOpsError(err), nil
	}
	if v.Invalid() {
		fields := make([]map[string]string, 0, len(v.Errors))
		for _, e := range v.Errors {
			fields = append(fields, map[string]string{"field": e.Field, "code": e.Code, "message": e.Message})
		}
		return toolErrorWith(v.ErrorCode(), "The manifest is invalid", "Fix the listed fields; a secret value never goes in a manifest.", false,
			map[string]any{"errors": fields}), nil
	}
	return ok(v), nil
}

func (s *Services) applyManifest(_ context.Context, p auth.Principal, args json.RawMessage) (CallResult, *row, error) {
	var in struct {
		PlanID         string `json:"planId"`
		IdempotencyKey string `json:"idempotencyKey"`
	}
	decodeArgs(args, &in)
	r := row{event: "manifest.applied", params: map[string]any{"planId": in.PlanID}}
	if s.Manifests == nil {
		return toolError("not_implemented", "Manifests are not available on this server", "", false), nil, nil
	}
	if !p.HasScope(auth.ScopeConfigWrite) {
		return errNeedScope(auth.ScopeConfigWrite), &r, nil
	}
	replay := row{event: "manifest.applied", params: map[string]any{"planId": in.PlanID}}
	return s.idempotent(p, "apply_manifest", in.IdempotencyKey, args, replay, func() (CallResult, *row, error) {
		res, err := s.Manifests.Apply(s.callerOf(p), in.PlanID)
		if err != nil {
			return mapOpsError(err), &r, nil
		}
		r.appID = res.AppID
		r.set("applied", strings.Join(res.Applied, ","))
		r.set("proposals", strings.Join(res.Proposals, ","))
		return ok(res), &r, nil
	}, nil)
}
