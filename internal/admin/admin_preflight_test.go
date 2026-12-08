package admin

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"os/user"
	"runtime"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 I (FR-047): POST /apps/{id}/deploy?dryRun=true answers the preflight of the deploy and
// creates no job. It needs the same scope as a deploy, honours the app grant, and writes the
// audit event deploy.preflight (never deploy.manual).

type preflightAssets struct{ calls int }

func (a *preflightAssets) AssetInfo(ctx context.Context, repo, tag, artifact string) (*ops.AssetInfo, error) {
	a.calls++
	return &ops.AssetInfo{Size: 4 << 20, Digest: "sha256:" + strings.Repeat("ab", 32), DownloadURL: "https://api.example.test/asset"}, nil
}

func preflightELF() []byte {
	b := make([]byte, 64)
	copy(b, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	binary.LittleEndian.PutUint16(b[16:], 2)
	machine := uint16(62)
	if runtime.GOARCH == "arm64" {
		machine = 183
	}
	binary.LittleEndian.PutUint16(b[18:], machine)
	return b
}

func preflightEnv(t *testing.T) (*scopedEnv, *preflightAssets, *store.AuditStore) {
	t.Helper()
	e := newScopedEnv(t)
	audit, err := store.NewAuditStore(e.db)
	mutevMust(t, err)
	t.Cleanup(auth.SetAuditSink(audit))
	assets := &preflightAssets{}
	e.api.SetPreflight(ops.NewPreflight(ops.PreflightConfig{
		Apps: e.apps, Queue: e.queue, Env: e.env, Releases: assets,
		Prefix: func(ctx context.Context, url string, headers map[string]string, n int) (*ops.PrefixResult, error) {
			return &ops.PrefixResult{Bytes: preflightELF(), Size: 4 << 20}, nil
		},
		Inspect:    func(store.App) deploy.UnitInspection { return deploy.UnitInspection{Present: true, Managed: true} },
		LookupUser: func(name string) (*user.User, error) { return &user.User{Username: name}, nil },
	}))
	return e, assets, audit
}

func (e *scopedEnv) postDeploy(t *testing.T, appID, bearer, query, body string, extra ...ut.Header) (int, map[string]any) {
	t.Helper()
	hdr := []ut.Header{{Key: "Content-Type", Value: "application/json"}}
	if bearer != "" {
		hdr = append(hdr, ut.Header{Key: "Authorization", Value: bearer})
	} else {
		hdr = append(hdr, ut.Header{Key: "Cookie", Value: e.cookie}, ut.Header{Key: "X-Admin-Request", Value: "true"}, ut.Header{Key: "Sec-Fetch-Site", Value: "same-origin"})
	}
	hdr = append(hdr, extra...)
	r := ut.PerformRequest(e.h.Engine, "POST", "http://app.test/admin/api/v1/apps/"+appID+"/deploy"+query,
		&ut.Body{Body: strings.NewReader(body), Len: -1}, hdr...).Result()
	var out map[string]any
	_ = json.Unmarshal(r.Body(), &out)
	return r.StatusCode(), out
}

func TestPreflight_DryRunReturnsChecksAndCreatesNoJob(t *testing.T) {
	e, assets, audit := preflightEnv(t)
	a := e.app(t, "alpha")
	tok := e.token(t, []string{auth.ScopeDeploy}, []string{a})

	for who, bearer := range map[string]string{"scoped deploy token": tok, "session": ""} {
		st, out := e.postDeploy(t, a, bearer, "?dryRun=true", `{"tag":"v1.2.3"}`)
		if st != http.StatusOK || out["ok"] != true {
			t.Fatalf("%s: %d %v, want 200 ok", who, st, out)
		}
		checks, _ := out["checks"].([]any)
		if len(checks) != 12 {
			t.Errorf("%s: %d checks, want 12: %v", who, len(checks), out["checks"])
		}
		if out["jobId"] != nil || out["statusUrl"] != nil {
			t.Errorf("%s: a dry run named a job: %v", who, out)
		}
	}
	if assets.calls != 2 {
		t.Errorf("release lookups = %d, want one per preflight", assets.calls)
	}
	if n, _ := e.queue.PendingCount(a); n != 0 {
		t.Errorf("pending jobs = %d after dry runs, want 0", n)
	}
	if h, _ := e.queue.CountHistory(a); h != 0 {
		t.Errorf("history rows = %d after dry runs, want 0", h)
	}
	rows, _, _ := audit.List(store.AuditFilter{}, 0, 100)
	var preflight, manual int
	for _, r := range rows {
		switch r.Event {
		case "deploy.preflight":
			preflight++
		case "deploy.manual":
			manual++
		}
	}
	if preflight != 2 || manual != 0 {
		t.Errorf("audit: %d deploy.preflight and %d deploy.manual rows, want 2 and 0", preflight, manual)
	}
}

func TestPreflight_DryRunFailureStillAnswers200WithTheFailedCheck(t *testing.T) {
	e, _, _ := preflightEnv(t)
	a := e.app(t, "alpha")
	mutevMust(t, e.apps.SetEnabled(a, false))
	st, out := e.postDeploy(t, a, "", "?dryRun=true", `{"tag":"v1.2.3"}`)
	if st != http.StatusOK || out["ok"] != false {
		t.Fatalf("%d %v, want 200 with ok=false (a failed preflight is an answer, not an error)", st, out)
	}
	var found bool
	for _, c := range out["checks"].([]any) {
		m := c.(map[string]any)
		if m["name"] == "app_enabled" {
			found = m["ok"] == false && m["code"] == "app_disabled" && m["hint"] != nil
		}
	}
	if !found {
		t.Errorf("app_enabled failure missing: %v", out["checks"])
	}
}

func TestPreflight_DryRunScopeGrantAndValidation(t *testing.T) {
	e, assets, _ := preflightEnv(t)
	a, b := e.app(t, "alpha"), e.app(t, "beta")
	readOnly := e.token(t, []string{auth.ScopeAppsRead}, []string{a})
	other := e.token(t, []string{auth.ScopeDeploy}, []string{b})
	tok := e.token(t, []string{auth.ScopeDeploy}, []string{a})

	if st, out := e.postDeploy(t, a, readOnly, "?dryRun=true", `{"tag":"v1"}`); st != http.StatusForbidden || out["code"] != "insufficient_scope" {
		t.Errorf("token without deploy: %d %v, want 403 insufficient_scope", st, out)
	}
	if st, _ := e.postDeploy(t, a, other, "?dryRun=true", `{"tag":"v1"}`); st != http.StatusNotFound {
		t.Errorf("app outside the grant: %d, want 404", st)
	}
	if st, _ := e.postDeploy(t, "no-such-app", "", "?dryRun=true", `{"tag":"v1"}`); st != http.StatusNotFound {
		t.Errorf("unknown app: %d, want 404", st)
	}
	for name, tc := range map[string]struct{ query, body string }{
		"empty tag":         {"?dryRun=true", `{"tag":""}`},
		"bad tag":           {"?dryRun=true", `{"tag":"a/../b"}`},
		"unknown field":     {"?dryRun=true", `{"tag":"v1","x":1}`},
		"dryRun not a bool": {"?dryRun=maybe", `{"tag":"v1"}`},
	} {
		if st, out := e.postDeploy(t, a, tok, tc.query, tc.body); st != http.StatusBadRequest {
			t.Errorf("%s: %d %v, want 400", name, st, out)
		}
	}
	if assets.calls != 0 {
		t.Errorf("the release was looked up %d times for refused requests", assets.calls)
	}
}

func TestPreflight_WithoutDryRunStillQueuesTheDeploy(t *testing.T) {
	e, assets, _ := preflightEnv(t)
	a := e.app(t, "alpha")
	tok := e.token(t, []string{auth.ScopeDeploy}, []string{a})
	for _, q := range []string{"", "?dryRun=false"} {
		st, out := e.postDeploy(t, a, tok, q, `{"tag":"v`+strings.TrimPrefix(q, "?dryRun=")+`1"}`)
		if st != http.StatusAccepted || out["jobId"] == nil {
			t.Errorf("deploy %q: %d %v, want 202 with a job", q, st, out)
		}
	}
	if assets.calls != 0 {
		t.Errorf("a real deploy looked up the release %d times", assets.calls)
	}
}

// A dry run changes nothing, so Idempotency-Key does not apply: the same key with other tags is
// two independent answers, never a replay or a conflict.
func TestPreflight_DryRunIgnoresIdempotencyKey(t *testing.T) {
	e, assets, _ := preflightEnv(t)
	e.api.SetIdempotencyStore(store.NewIdempotencyStore(e.db))
	a := e.app(t, "alpha")
	tok := e.token(t, []string{auth.ScopeDeploy}, []string{a})
	key := ut.Header{Key: "Idempotency-Key", Value: "same-key"}
	for _, tag := range []string{"v1", "v2"} {
		if st, out := e.postDeploy(t, a, tok, "?dryRun=true", `{"tag":"`+tag+`"}`, key); st != http.StatusOK {
			t.Fatalf("tag %s: %d %v, want 200", tag, st, out)
		}
	}
	if assets.calls != 2 {
		t.Errorf("release lookups = %d, want 2 (each dry run is answered, none replayed)", assets.calls)
	}
}
