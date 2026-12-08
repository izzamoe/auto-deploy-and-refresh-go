package main

import (
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/mcp"
)

// 003 Q (FR-059, T102): the generator writes the MCP tool table from the registry, so the guide
// and the tools cannot disagree; a section can place it with {{MCP_TOOLS}}.

func TestMCPToolTable_HasARowPerToolWithItsFullDescription(t *testing.T) {
	table := renderMCPTools()
	for _, e := range mcp.Catalog() {
		if !strings.Contains(table, "`"+e.Name+"`") {
			t.Errorf("the table lacks %s", e.Name)
		}
		if !strings.Contains(table, strings.ReplaceAll(e.Description, "|", `\|`)) {
			t.Errorf("the table lacks the description of %s", e.Name)
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(table), "\n") {
		if !strings.HasPrefix(line, "| ") || strings.Contains(line, "\r") {
			t.Errorf("not a table row: %q", line)
		}
	}
}

func TestMCPToolTable_EscapesPipesAndNeverBreaksARow(t *testing.T) {
	row := toolRow(mcp.CatalogEntry{Name: "autodeploy_x", Description: "a | b\nc", Scopes: []string{"apps:read"}})
	if strings.Contains(row, "\n") || !strings.Contains(row, `a \| b c`) {
		t.Errorf("row = %q", row)
	}
}

func TestParseSection_PlacesTheToolTable(t *testing.T) {
	s, err := parseSection("07-x.md", "# Title\n\n> summary\n\nbefore\n\n{{MCP_TOOLS}}\n\nafter\n")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(s.Body, "{{MCP_TOOLS}}") || !strings.Contains(s.Body, "`autodeploy_get_context`") || !strings.Contains(s.Body, "before") || !strings.Contains(s.Body, "after") {
		t.Errorf("body = %q", s.Body)
	}
}
