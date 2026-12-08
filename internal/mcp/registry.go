package mcp

import (
	"context"
	"encoding/json"

	"github.com/izzamoe/auto-deploy/internal/auth"
)

// Annotations are the MCP tool annotations. They are hints for the client, never a security
// control (FR-041): a tool marked readOnly is still refused without its scope.
type Annotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// Tool is one tool as tools/list shows it.
type Tool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
	Annotations  *Annotations    `json:"annotations,omitempty"`
	// Mutating tools count against the per-token rate limit (60 a minute). It is a property
	// of the tool, not of its annotation.
	Mutating bool `json:"-"`
}

// Content is one block of a tool result.
type Content struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// CallResult is the result of tools/call. A tool failure the caller can act on is a result with
// IsError set (a tool execution error), not a JSON-RPC error.
type CallResult struct {
	Content           []Content `json:"content"`
	StructuredContent any       `json:"structuredContent,omitempty"`
	IsError           bool      `json:"isError,omitempty"`
}

// Registry is the set of tools. List and Find are computed for the caller on every request from
// its grant (SE2): a tool outside the token's scopes is not listed and is unknown to Find. Call
// authorizes again in the service layer (PD7). A Go error from Call is a bug, answered as an
// internal error without its cause.
type Registry interface {
	List(p auth.Principal) []Tool
	Find(p auth.Principal, name string) (Tool, bool)
	Call(ctx context.Context, p auth.Principal, t Tool, args json.RawMessage) (CallResult, error)
}

// emptyRegistry is the registry of a server wired without tools.
type emptyRegistry struct{}

func (emptyRegistry) List(auth.Principal) []Tool               { return nil }
func (emptyRegistry) Find(auth.Principal, string) (Tool, bool) { return Tool{}, false }
func (emptyRegistry) Call(context.Context, auth.Principal, Tool, json.RawMessage) (CallResult, error) {
	return CallResult{}, nil
}
