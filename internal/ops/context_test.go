package ops

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 G (FR-038, FR-061, FR-065, NFR-013): the agent context tells a token what it is
// allowed to do and what exists; the app context is everything an agent needs to know about
// one app. Neither widens access (FL1) and neither carries a secret value or the webhook
// secret.

type ctxFixture struct {
	*opsFixture
	ctx   *Context
	other *store.App
}

func newCtxFixture(t *testing.T, cfg ContextConfig) *ctxFixture {
	t.Helper()
	f := newOpsFixture(t)
	other, err := f.apps.Create("other", "synthetic-secret-bbbbbbbbbbbbbbbbbbbbbbbb", "/opt/other/other", "other.service", "owner/other", "other-linux")
	if err != nil {
		t.Fatal(err)
	}
	args, err := store.NewAppArgsStore(f.queue.DB())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Inspect == nil {
		cfg.Inspect = func(store.App) deploy.UnitInspection {
			return deploy.UnitInspection{Present: true, Managed: true}
		}
	}
	if cfg.Service == nil {
		cfg.Service = func(string) deploy.ServiceDetails {
			return deploy.ServiceDetails{ActiveState: "active", SubState: "running"}
		}
	}
	c := NewContext(f.apps, f.queue, f.env, f.flags, args, cfg)
	return &ctxFixture{opsFixture: f, ctx: c, other: other}
}

func (f *ctxFixture) finish(t *testing.T, appID, tag, trigger, status string) string {
	t.Helper()
	var id string
	var err error
	switch trigger {
	case "manual_retry":
		// a retry needs an original job
		orig, e := f.queue.EnqueueWithID(appID, tag+"-orig")
		if e != nil {
			t.Fatal(e)
		}
		if _, _, e = f.queue.DequeueNext(appID); e != nil {
			t.Fatal(e)
		}
		if _, e = f.queue.MarkTerminal(store.TerminalUpdate{ID: orig, Status: "failed", FailureCode: "download_failed"}); e != nil {
			t.Fatal(e)
		}
		id, err = f.queue.CreateRetryJob(orig, appID, tag)
	default:
		id, err = f.queue.EnqueueManualWithID(appID, tag)
	}
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err := f.queue.DequeueNext(appID); err != nil || got != id {
		t.Fatalf("dequeue: %q %v, want %s", got, err, id)
	}
	if _, err := f.queue.MarkTerminal(store.TerminalUpdate{ID: id, Status: status, FailureCode: map[string]string{"failed": "download_failed"}[status]}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestContext_InstalledTagCountsManualTriggers(t *testing.T) {
	f := newCtxFixture(t, ContextConfig{})
	f.finish(t, f.app.ID, "v1", "manual_deploy", "succeeded")
	f.finish(t, f.app.ID, "v2", "manual_retry", "succeeded") // the last success was a retry
	f.finish(t, f.app.ID, "v3", "manual_deploy", "failed")
	ac, err := f.ctx.App(context.Background(), f.app.ID, Caller{Scoped: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if ac.InstalledTag == nil || *ac.InstalledTag != "v2" {
		t.Fatalf("installedTag = %v, want v2 (the newest succeeded job, even a manual retry)", ac.InstalledTag)
	}
	g := Grant{Kind: "scoped", Scopes: []string{"apps:read"}, AppIDs: []string{"*"}}
	agent, err := f.ctx.Agent(g, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range agent.Apps {
		if a.AppID == f.app.ID && (a.InstalledTag == nil || *a.InstalledTag != "v2" || a.LastJob == nil || a.LastJob.Status != "failed" || a.LastJob.FailureCode == nil) {
			t.Errorf("agent context app = %+v, want installed v2 and last job failed with its code", a)
		}
		if a.AppID == f.other.ID && a.InstalledTag != nil {
			t.Errorf("an app without a succeeded job has installedTag %q, want null", *a.InstalledTag)
		}
	}
}

func TestContext_AgentOnlyListsGrantedApps(t *testing.T) {
	f := newCtxFixture(t, ContextConfig{Version: "v9.9.9", PublicURL: "https://deploy.example.test", ListenExposure: true})
	g := Grant{TokenName: "ci agent", TokenPrefix: "abcd1234", Kind: "scoped", Scopes: []string{"apps:read", "deploy"}, AppIDs: []string{f.app.ID}}
	agent, err := f.ctx.Agent(g, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(agent.Apps) != 1 || agent.Apps[0].AppID != f.app.ID {
		t.Fatalf("apps = %+v, want only %s", agent.Apps, f.app.ID)
	}
	if agent.Grant.TokenName != "ci agent" || agent.Grant.Kind != "scoped" || len(agent.Grant.Scopes) != 2 || agent.Grant.AppIDs[0] != f.app.ID {
		t.Errorf("grant = %+v", agent.Grant)
	}
	if agent.Server.Version != "v9.9.9" || agent.Server.PublicURL != "https://deploy.example.test" || agent.Server.Goos == "" || agent.Server.Goarch == "" {
		t.Errorf("server = %+v", agent.Server)
	}
	if agent.Server.ListenExposure != nil {
		t.Errorf("listenExposure is shown in the concise context: %v", *agent.Server.ListenExposure)
	}
	if agent.PendingProposals == nil {
		t.Errorf("pendingProposals must be an empty array, not null (the schema requires it)")
	}
	detailed, _ := f.ctx.Agent(g, true)
	if detailed.Server.ListenExposure == nil || !*detailed.Server.ListenExposure {
		t.Errorf("detailed context must carry listenExposure=true (FR-065): %+v", detailed.Server)
	}
	// An agent never reaches an app outside its grant through the app context either.
	if _, err := f.ctx.AppFor(context.Background(), g, f.other.ID, Caller{Scoped: true}, false); !errors.Is(err, ErrNotFound) {
		t.Errorf("app context of an app outside the grant: %v, want ErrNotFound", err)
	}
}

func TestContext_AppContext(t *testing.T) {
	f := newCtxFixture(t, ContextConfig{
		PublicURL:  "https://deploy.example.test",
		CacheBytes: func(appID string) int64 { return 1234 },
		Inspect: func(store.App) deploy.UnitInspection {
			return deploy.UnitInspection{Present: true, Managed: false, UnitDrift: true, EnvFileDrift: true}
		},
		Service: func(string) deploy.ServiceDetails {
			n := 2
			return deploy.ServiceDetails{ActiveState: "active", SubState: "running", NRestarts: &n}
		},
	})
	e := NewEnv(f.apps, f.env)
	e.SetFlags(f.flags)
	if _, err := e.Patch(f.app.ID, EnvPatch{Set: map[string]string{"API_TOKEN": "synthetic-token-value-1", "LOG_LEVEL": "info"}}, Caller{}, false); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 7; i++ {
		f.finish(t, f.app.ID, "v"+string(rune('a'+i)), "manual_deploy", "succeeded")
	}
	ac, err := f.ctx.App(context.Background(), f.app.ID, Caller{Scoped: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(ac.RecentJobs) != 5 || ac.RecentJobs[0].Tag != "vg" {
		t.Errorf("recentJobs = %d (newest %q), want the 5 newest", len(ac.RecentJobs), ac.RecentJobs[0].Tag)
	}
	if ac.App.UnitManaged == nil || *ac.App.UnitManaged {
		t.Errorf("unitManaged = %v, want false for a hand-written unit (LV-04)", ac.App.UnitManaged)
	}
	if ac.DriftPending == nil || !ac.DriftPending.EnvChangedSinceUnitApply || !ac.DriftPending.ArgsChangedSinceUnitApply {
		t.Errorf("driftPending = %+v", ac.DriftPending)
	}
	if ac.Service.ActiveState != "active" || ac.Service.NRestarts == nil || *ac.Service.NRestarts != 2 {
		t.Errorf("service = %+v", ac.Service)
	}
	if ac.CacheBytes != nil {
		t.Errorf("cacheBytes shown in the concise context: %v", *ac.CacheBytes)
	}
	detailed, _ := f.ctx.App(context.Background(), f.app.ID, Caller{Scoped: true}, true)
	if detailed.CacheBytes == nil || *detailed.CacheBytes != 1234 {
		t.Errorf("detailed cacheBytes = %v, want 1234 (NFR-013)", detailed.CacheBytes)
	}
	var token, level *EnvVarView
	for i := range ac.Env {
		switch ac.Env[i].Name {
		case "API_TOKEN":
			token = &ac.Env[i]
		case "LOG_LEVEL":
			level = &ac.Env[i]
		}
	}
	if token == nil || token.Value != nil || !token.Secret || token.Fingerprint == "" {
		t.Errorf("secret variable for a scoped caller = %+v, want null value and a fingerprint", token)
	}
	if level == nil || level.Value == nil || *level.Value != "info" {
		t.Errorf("plain variable = %+v", level)
	}
	if ac.Webhook.URL != "https://deploy.example.test/webhook" || ac.Webhook.Header == "" {
		t.Errorf("webhook = %+v", ac.Webhook)
	}
	if ac.Build.HostGoarch == "" || ac.Build.RustTarget == "" || !strings.Contains(ac.Build.BuildCommand, ac.Build.RustTarget) {
		t.Errorf("build = %+v", ac.Build)
	}
	raw, _ := json.Marshal(ac)
	for _, banned := range []string{"synthetic-token-value-1", "synthetic-secret-aaaaaaaa", "webhook_secret", "webhookSecret"} {
		if strings.Contains(string(raw), banned) {
			t.Errorf("the app context contains %q: a secret leaked", banned)
		}
	}
	for _, want := range []string{"/webhook", "/deploy/v1/jobs/", "DEPLOY_TOKEN", "Idempotency-Key"} {
		if !strings.Contains(ac.CISnippet, want) {
			t.Errorf("ciSnippet lacks %q:\n%s", want, ac.CISnippet)
		}
	}
	if _, err := f.ctx.App(context.Background(), "no-such-app", Caller{}, false); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown app: %v", err)
	}
}
