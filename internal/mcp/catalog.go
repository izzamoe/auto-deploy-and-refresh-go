package mcp

// CatalogEntry describes one tool for the agent guide (003 Q, FR-059): the guide is generated
// from the registry, so it lists what the server offers and cannot drift from it.
type CatalogEntry struct {
	Name        string   // with the autodeploy_ prefix
	Description string   // the description tools/list shows
	Scopes      []string // the token needs at least one; empty = any scoped token
	ReadOnly    bool
	Destructive bool
	Mutating    bool // counts against the per-token rate limit
}

// Catalog returns every tool of the registry in contract order. The result is a copy.
func Catalog() []CatalogEntry {
	out := make([]CatalogEntry, 0, len(toolSpecs))
	for _, sp := range toolSpecs {
		out = append(out, CatalogEntry{
			Name: "autodeploy_" + sp.name, Description: sp.description, Scopes: append([]string(nil), sp.scopes...),
			ReadOnly: sp.readOnly, Destructive: sp.destructive, Mutating: sp.mutating,
		})
	}
	return out
}
