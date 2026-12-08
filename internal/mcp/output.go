package mcp

import (
	"encoding/json"
)

// ok builds a successful tool result: the structured content of the tool's output schema and a JSON
// copy of it in the text content (contracts/mcp-tools.md §2). The value is round-tripped through JSON
// so structuredContent is always the plain objects a client sees.
func ok(v any) CallResult {
	raw, err := json.Marshal(v)
	if err != nil {
		return toolError("internal_error", "The answer could not be encoded", "", true)
	}
	var plain any
	if err := json.Unmarshal(raw, &plain); err != nil {
		return toolError("internal_error", "The answer could not be encoded", "", true)
	}
	return CallResult{Content: []Content{{Type: "text", Text: string(raw)}}, StructuredContent: plain}
}
