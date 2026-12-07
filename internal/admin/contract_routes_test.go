package admin

import (
	"os"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// productionRoutesGolden is the production route set. cmd/server
// TestRegisterAll_RouteSetStable pins it to exactly what cmd/server.RegisterAll
// mounts (the function main uses), so checking the file here checks the real server
// without importing package main.
const productionRoutesGolden = "../../cmd/server/testdata/routes.golden"

// undocumentedRouteAllowed lists the routes that are deliberately NOT in
// api/admin-api.v1.openapi.yaml (T004, NC-04). Everything else must be documented.
func undocumentedRouteAllowed(path string) bool {
	switch path {
	case "/llms.txt", "/llms-full.txt", // public docs, not part of the admin API
		"/admin/events/v1/ws", "/admin/events/ws", // event socket (events-ws.v3 schema)
		"/admin", "/admin/*path", // static admin shell
		"/admin/api/v1", "/admin/api/v1/*path", "/admin/api", "/admin/api/*path", // NotFoundHertz catch-alls
		"/mcp": // documented in contracts/mcp-tools.md
		return true
	}
	// Pre-v1 deprecated aliases of v1 routes (internal/admin/admin_api_alias.go).
	return strings.HasPrefix(path, "/admin/api/") && !strings.HasPrefix(path, "/admin/api/v1/")
}

// TestContract_EveryRouteDocumented is the second direction of the contract test: every
// route the server mounts has an operation in the OpenAPI document, except the explicit
// allowlist above (the first direction — every documented operation behaves as
// specified — is TestContract_*).
func TestContract_EveryRouteDocumented(t *testing.T) {
	raw, err := os.ReadFile(productionRoutesGolden)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := openapi3.NewLoader().LoadFromFile(contractSpecPath)
	if err != nil {
		t.Fatal(err)
	}
	documented := map[string]bool{}
	for path, item := range doc.Paths.Map() {
		for method := range item.Operations() {
			documented[method+" "+normalizeRoute(path)] = true
		}
	}
	var undocumented []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		method, path, ok := strings.Cut(line, " ")
		if !ok {
			t.Fatalf("malformed golden line %q", line)
		}
		if undocumentedRouteAllowed(path) {
			continue
		}
		if !documented[method+" "+normalizeRoute(path)] {
			undocumented = append(undocumented, line)
		}
	}
	if len(undocumented) > 0 {
		t.Fatalf("%d route(s) are mounted but have no operation in %s (add the operation, not an allowlist entry):\n  %s",
			len(undocumented), contractSpecPath, strings.Join(undocumented, "\n  "))
	}
}
