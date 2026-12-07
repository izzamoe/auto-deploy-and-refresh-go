package main

import (
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/auth"
)

// TestRouteScopeRegistry_AllRoutesMapped is the default-deny gate of 003 (FR-003,
// NFR-001, SC-003): every route the production server mounts (RegisterAll, the same
// function main uses) is either mapped to a scope in auth.ScopeRegistry or explicitly
// classified as public, session-only, webhook-secret or legacy-only. A new route
// without a decision fails here, and a scoped token would get 403 for it anyway.
func TestRouteScopeRegistry_AllRoutesMapped(t *testing.T) {
	var unmapped []string
	for _, r := range newRouteEngine(t).Routes() {
		if _, ok := auth.ClassifyRoute(r.Method, r.Path); !ok {
			unmapped = append(unmapped, r.Method+" "+r.Path)
		}
	}
	if len(unmapped) > 0 {
		t.Fatalf("%d route(s) have no scope decision (add them to internal/auth/scopes.go):\n  %s",
			len(unmapped), strings.Join(unmapped, "\n  "))
	}
}

// TestRouteScopeRegistry_NoStaleEntries: every registry entry names a mounted route, so
// the registry cannot silently drift from the router (a renamed route would otherwise
// keep a dead entry while the new path falls to default deny).
func TestRouteScopeRegistry_NoStaleEntries(t *testing.T) {
	mounted := map[string]bool{}
	for _, r := range newRouteEngine(t).Routes() {
		mounted[r.Method+" "+r.Path] = true
	}
	for key := range auth.ScopeRegistry {
		if !mounted[key] {
			t.Errorf("auth.ScopeRegistry has %q but no such route is mounted", key)
		}
	}
	for _, set := range []map[string]bool{auth.PublicRoutes, auth.SessionOnlyRoutes, auth.WebhookSecretRoutes, auth.LegacyOnlyRoutes} {
		for key := range set {
			if !mounted[key] {
				t.Errorf("route list has %q but no such route is mounted", key)
			}
		}
	}
}
