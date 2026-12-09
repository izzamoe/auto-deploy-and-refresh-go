package main

import (
	"context"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/izzamoe/auto-deploy/internal/auth"
)

// newRouteEngine builds a Hertz engine with the production route set (RegisterAll)
// and placeholder dependencies. Registration only takes method values, so nil
// handlers are enough to enumerate routes; requests must not be served from it.
func newRouteEngine(t *testing.T) *server.Hertz {
	t.Helper()
	h := server.New(server.WithHostPorts("127.0.0.1:0"), server.WithDisablePrintRoute(true))
	pass := func(ctx context.Context, c *app.RequestContext) { c.Next(ctx) }
	RegisterAll(h, Deps{AuthMW: pass, PublicPage: pass, ClientIPs: auth.NewClientIPResolver(nil)})
	return h
}

// routeLines returns the engine's routes as sorted "METHOD /template" lines.
func routeLines(h *server.Hertz) []string {
	var lines []string
	for _, r := range h.Routes() {
		lines = append(lines, r.Method+" "+r.Path)
	}
	sort.Strings(lines)
	return lines
}

// TestRegisterAll_RouteSetStable pins the route set of the server to the golden file
// generated from cmd/server/main.go BEFORE the RegisterAll refactor (T003): the
// refactor must not add, drop or rename a route. Later tasks that add routes on
// purpose update testdata/routes.golden in the same commit.
func TestRegisterAll_RouteSetStable(t *testing.T) {
	raw, err := os.ReadFile("testdata/routes.golden")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	got := routeLines(newRouteEngine(t))

	wantSet := map[string]bool{}
	for _, l := range want {
		wantSet[l] = true
	}
	gotSet := map[string]bool{}
	for _, l := range got {
		gotSet[l] = true
	}
	var missing, extra []string
	for _, l := range want {
		if !gotSet[l] {
			missing = append(missing, l)
		}
	}
	for _, l := range got {
		if !wantSet[l] {
			extra = append(extra, l)
		}
	}
	if len(missing) > 0 || len(extra) > 0 || len(got) != len(want) {
		t.Fatalf("route set drifted from testdata/routes.golden (%d routes, want %d)\nmissing: %v\nextra: %v", len(got), len(want), missing, extra)
	}
}
