package mcp

import (
	"strings"
	"testing"
)

// 003 Q (FR-059, T102): the agent guide lists every tool from the registry itself, so the guide
// cannot drift from the tools the server offers.

func TestCatalog_ListsEveryToolOfTheRegistryInOrder(t *testing.T) {
	cat := Catalog()
	if len(cat) != len(toolSpecs) || len(cat) == 0 {
		t.Fatalf("catalog has %d entries, registry has %d tools", len(cat), len(toolSpecs))
	}
	reg := NewToolRegistry(nil)
	for i, tool := range reg.tools {
		e := cat[i]
		if e.Name != tool.Name || e.Description != tool.Description {
			t.Errorf("entry %d = %q, want %q with the same description", i, e.Name, tool.Name)
		}
		if !strings.HasPrefix(e.Name, "autodeploy_") {
			t.Errorf("name %q has no autodeploy_ prefix", e.Name)
		}
	}
}

func TestCatalog_CarriesScopesAndHints(t *testing.T) {
	byName := map[string]CatalogEntry{}
	for _, e := range Catalog() {
		byName[e.Name] = e
	}
	if e := byName["autodeploy_get_logs"]; len(e.Scopes) != 1 || e.Scopes[0] != "logs:read" || !e.ReadOnly || e.Mutating {
		t.Errorf("get_logs = %+v", e)
	}
	if e := byName["autodeploy_rollback_to"]; !e.Destructive || !e.Mutating {
		t.Errorf("rollback_to = %+v", e)
	}
	if e := byName["autodeploy_get_context"]; len(e.Scopes) != 0 {
		t.Errorf("get_context = %+v, want no scope (any scoped token)", e)
	}
}

func TestCatalog_IsACopy(t *testing.T) {
	c := Catalog()
	c[0].Name = "changed"
	if c2 := Catalog(); c2[0].Name == "changed" {
		t.Error("changing the catalog changed the registry")
	}
}
