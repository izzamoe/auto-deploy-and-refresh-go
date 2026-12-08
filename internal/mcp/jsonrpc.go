// Package mcp is the MCP server of 003 (G): JSON-RPC 2.0 over HTTP POST on /mcp, stateless,
// with its own minimal implementation (Q17: no SDK, no new dependency). The tools are a Registry
// the service layer (internal/ops) backs; this package knows the protocol and the transport.
package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
)

// JSON-RPC 2.0 and MCP error codes this server answers with.
const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
	// MCP header validation (Streamable HTTP, revision 2026-07-28): the HTTP headers do not
	// match the body, or a required one is missing.
	codeHeaderMismatch = -32020
	// Transport-level refusals; JSON-RPC reserves -32000..-32099 for the server.
	codeUnauthorized = -32001
	codeForbidden    = -32003
	codeRateLimited  = -32029
)

// Protocol revisions of the Streamable HTTP transport this server speaks (Q18), newest first.
const (
	Version20260728 = "2026-07-28"
	Version20250618 = "2025-06-18"
)

// SupportedVersions lists the revisions in preference order; the first is the latest.
func SupportedVersions() []string { return []string{Version20260728, Version20250618} }

func supportedVersion(v string) bool {
	for _, s := range SupportedVersions() {
		if s == v {
			return true
		}
	}
	return false
}

// message is one incoming JSON-RPC object. id is the raw member: absent (nil) means a
// notification, "null" is an invalid id.
type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  *string         `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

// rpcError is the error member of a response.
type rpcError struct {
	Code    int            `json:"code"`
	Message string         `json:"message"`
	Data    map[string]any `json:"data,omitempty"`
}

// response is one outgoing JSON-RPC object.
type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// validID reports whether raw is a JSON-RPC id MCP allows: a string or a number (never null).
func validID(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return false
	}
	switch raw[0] {
	case '"':
		return true
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return true
	}
	return false
}

// isNotification: a request object without an id member.
func (m message) isNotification() bool { return m.ID == nil }

// paramsObject returns params as a JSON object, or ok=false when it is present but not an object.
func (m message) paramsObject() (json.RawMessage, bool) {
	p := bytes.TrimSpace(m.Params)
	if len(p) == 0 {
		return json.RawMessage(`{}`), true
	}
	if p[0] != '{' {
		return nil, false
	}
	return p, true
}

const (
	base64Open  = "=?base64?"
	base64Close = "?="
)

// decodeHeaderValue decodes an Mcp-Name value: plain ASCII as is, or the Base64 sentinel form
// =?base64?<b64 of UTF-8>?= . ok=false for a malformed sentinel.
func decodeHeaderValue(v string) (string, bool) {
	if strings.HasPrefix(v, base64Open) && strings.HasSuffix(v, base64Close) && len(v) >= len(base64Open)+len(base64Close) {
		raw, err := base64.StdEncoding.DecodeString(v[len(base64Open) : len(v)-len(base64Close)])
		if err != nil {
			return "", false
		}
		return string(raw), true
	}
	return v, true
}
