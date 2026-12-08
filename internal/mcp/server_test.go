package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 G (FR-037, NFR-004, NFR-016): the /mcp endpoint is a stateless JSON-RPC 2.0 server over
// HTTP POST (Q17: no SDK; Q18: revisions 2025-06-18 and 2026-07-28 of the Streamable HTTP
// transport, reference/notes/06-mcp-transport-spec-fetched.md).

const (
	scopedToken = "adt_scoped-token-for-the-mcp-tests"
	legacyToken = "adt_legacy-token-for-the-mcp-tests"
	oldToken    = "adt_expired-token-for-the-mcp-tests"
	mcpURL      = "http://app.test/mcp"
	v2025       = "2025-06-18"
	v2026       = "2026-07-28"
)

type fakeTokens struct {
	byHash map[string]*store.APIToken
	used   int
}

func (f *fakeTokens) FindActiveByHash(hash string) (*store.APIToken, error) {
	if t, ok := f.byHash[hash]; ok {
		return t, nil
	}
	return nil, store.ErrAPITokenNotFound
}
func (f *fakeTokens) MarkUsed(string, time.Time) error { f.used++; return nil }

type fakeUsers struct{}

func (fakeUsers) GetByID(id string) (*store.AdminUser, error) {
	if id != "u1" {
		return nil, store.ErrAdminUserNotFound
	}
	return &store.AdminUser{ID: "u1", Username: "owner"}, nil
}

// fakeTools is a registry with one read tool and one mutating tool.
type fakeTools struct {
	called []string
}

func (f *fakeTools) List(p auth.Principal) []Tool {
	return []Tool{{Name: "autodeploy_echo", Description: "reads", InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}}
}

func (f *fakeTools) Find(p auth.Principal, name string) (Tool, bool) {
	switch name {
	case "autodeploy_echo":
		return Tool{Name: name}, true
	case "autodeploy_change":
		return Tool{Name: name, Mutating: true}, true
	}
	return Tool{}, false
}

func (f *fakeTools) Call(_ context.Context, _ auth.Principal, t Tool, args json.RawMessage) (CallResult, error) {
	f.called = append(f.called, t.Name)
	if t.Name == "autodeploy_boom" {
		return CallResult{}, errors.New("boom")
	}
	return CallResult{Content: []Content{{Type: "text", Text: "done " + t.Name}}, StructuredContent: map[string]any{"tool": t.Name}}, nil
}

type env struct {
	h     *server.Hertz
	tools *fakeTools
	clock *time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	exp := now.Add(-time.Hour)
	tokens := &fakeTokens{byHash: map[string]*store.APIToken{
		auth.HashToken(scopedToken): {ID: "t1", UserID: "u1", Name: "agent", Kind: store.TokenKindScoped, Scopes: []string{auth.ScopeAppsRead, auth.ScopeDeploy}, AppIDs: []string{"*"}},
		auth.HashToken(legacyToken): {ID: "t2", UserID: "u1", Name: "legacy", Kind: store.TokenKindLegacyFull},
		auth.HashToken(oldToken):    {ID: "t3", UserID: "u1", Name: "old", Kind: store.TokenKindScoped, Scopes: []string{auth.ScopeAppsRead}, AppIDs: []string{"*"}, ExpiresAt: &exp},
	}}
	e := &env{tools: &fakeTools{}, clock: &now}
	clock := func() time.Time { return *e.clock }
	ips := auth.NewClientIPResolver(nil)
	srv := NewServer(Config{
		Auth:           auth.NewTokenAuthenticator(tokens, fakeUsers{}, clock),
		ClientIPs:      ips,
		FailureLimiter: auth.NewWindow(auth.TokenFailureMax, auth.TokenFailureWindow, clock),
		Tools:          e.tools,
		Now:            clock,
		ServerName:     "auto-deploy",
		ServerVersion:  "test",
	})
	e.h = server.New()
	e.h.POST("/mcp", srv.Handle)
	e.h.GET("/mcp", srv.NotAllowed)
	e.h.DELETE("/mcp", srv.NotAllowed)
	return e
}

type reply struct {
	status int
	body   string
	hdr    func(string) string
}

func (e *env) do(method string, hdrs map[string]string, body string) reply {
	var hs []ut.Header
	for k, v := range hdrs {
		hs = append(hs, ut.Header{Key: k, Value: v})
	}
	w := ut.PerformRequest(e.h.Engine, method, mcpURL, &ut.Body{Body: strings.NewReader(body), Len: len(body)}, hs...)
	r := w.Result()
	return reply{status: r.StatusCode(), body: string(r.Body()), hdr: func(k string) string { return string(r.Header.Peek(k)) }}
}

// post sends a JSON-RPC body with the headers of a well-behaved 2025-06-18 client.
func (e *env) post(token, version, body string, extra map[string]string) reply {
	h := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
	if token != "" {
		h["Authorization"] = "Bearer " + token
	}
	if version != "" {
		h["MCP-Protocol-Version"] = version
	}
	for k, v := range extra {
		h[k] = v
	}
	return e.do("POST", h, body)
}

type rpc struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  map[string]any  `json:"result"`
	Error   *struct {
		Code    int            `json:"code"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	} `json:"error"`
}

func (r reply) rpc(t *testing.T) rpc {
	t.Helper()
	var v rpc
	if err := json.Unmarshal([]byte(r.body), &v); err != nil {
		t.Fatalf("body is not JSON-RPC: %v (status %d, body %q)", err, r.status, r.body)
	}
	if v.JSONRPC != "2.0" {
		t.Fatalf("jsonrpc = %q, want 2.0 (%q)", v.JSONRPC, r.body)
	}
	return v
}

func (r reply) wantError(t *testing.T, status, code int) rpc {
	t.Helper()
	v := r.rpc(t)
	if r.status != status || v.Error == nil || v.Error.Code != code {
		t.Fatalf("status/error = %d/%+v, want %d/code %d (body %q)", r.status, v.Error, status, code, r.body)
	}
	return v
}

func req(id int, method, params string) string {
	if params == "" {
		return `{"jsonrpc":"2.0","id":` + itoa(id) + `,"method":"` + method + `"}`
	}
	return `{"jsonrpc":"2.0","id":` + itoa(id) + `,"method":"` + method + `","params":` + params + `}`
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

const initParams = `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}`

// ---- transport ---------------------------------------------------------------------------------

func TestMCP_Transport_InitializeIsStateless(t *testing.T) {
	e := newEnv(t)
	r := e.post(scopedToken, "", req(1, "initialize", initParams), map[string]string{"Mcp-Session-Id": "abc"})
	v := r.rpc(t)
	if r.status != 200 || v.Error != nil {
		t.Fatalf("initialize = %d %q", r.status, r.body)
	}
	if got := v.Result["protocolVersion"]; got != v2025 {
		t.Errorf("protocolVersion = %v, want %s (the client's, which we support)", got, v2025)
	}
	if v.Result["serverInfo"].(map[string]any)["name"] != "auto-deploy" {
		t.Errorf("serverInfo = %v", v.Result["serverInfo"])
	}
	caps := v.Result["capabilities"].(map[string]any)
	if _, ok := caps["tools"]; !ok {
		t.Errorf("capabilities = %v, want tools", caps)
	}
	if got := r.hdr("Mcp-Session-Id"); got != "" {
		t.Errorf("Mcp-Session-Id = %q: a stateless server never mints or echoes a session id", got)
	}
	if !strings.HasPrefix(r.hdr("Content-Type"), "application/json") {
		t.Errorf("Content-Type = %q, want application/json (one JSON object, no SSE)", r.hdr("Content-Type"))
	}
	if r.hdr("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", r.hdr("Cache-Control"))
	}
}

func TestMCP_Transport_InitializeNegotiatesAnUnknownVersionDown(t *testing.T) {
	e := newEnv(t)
	r := e.post(scopedToken, "", req(1, "initialize", `{"protocolVersion":"1999-01-01","capabilities":{},"clientInfo":{"name":"t","version":"1"}}`), nil)
	v := r.rpc(t)
	if v.Error != nil || v.Result["protocolVersion"] != v2026 {
		t.Fatalf("unknown client version: %q, want the latest we support (%s)", r.body, v2026)
	}
}

func TestMCP_Transport_PingAndToolsList(t *testing.T) {
	e := newEnv(t)
	if v := e.post(scopedToken, v2025, req(2, "ping", ""), nil).rpc(t); v.Error != nil || v.Result == nil {
		t.Fatalf("ping = %+v", v)
	}
	r := e.post(scopedToken, v2025, req(3, "tools/list", ""), nil)
	v := r.rpc(t)
	tools, _ := v.Result["tools"].([]any)
	if r.status != 200 || len(tools) != 1 || tools[0].(map[string]any)["name"] != "autodeploy_echo" {
		t.Fatalf("tools/list = %d %q", r.status, r.body)
	}
	if string(v.ID) != "3" {
		t.Errorf("id = %s, want 3", v.ID)
	}
}

func TestMCP_Transport_ToolsCall(t *testing.T) {
	e := newEnv(t)
	r := e.post(scopedToken, v2025, req(4, "tools/call", `{"name":"autodeploy_echo","arguments":{}}`), nil)
	v := r.rpc(t)
	content, _ := v.Result["content"].([]any)
	if r.status != 200 || v.Error != nil || len(content) != 1 || v.Result["structuredContent"] == nil {
		t.Fatalf("tools/call = %d %q", r.status, r.body)
	}
	if len(e.tools.called) != 1 {
		t.Errorf("called = %v", e.tools.called)
	}
}

func TestMCP_Transport_UnknownToolIsInvalidParams(t *testing.T) {
	e := newEnv(t)
	r := e.post(scopedToken, v2025, req(5, "tools/call", `{"name":"autodeploy_nothing","arguments":{}}`), nil)
	r.wantError(t, 200, -32602)
	if len(e.tools.called) != 0 {
		t.Errorf("an unknown tool ran: %v", e.tools.called)
	}
	e.post(scopedToken, v2025, req(6, "tools/call", `{"arguments":{}}`), nil).wantError(t, 200, -32602)
}

func TestMCP_Transport_ToolFailureIsInternalErrorWithoutDetails(t *testing.T) {
	// a tool the registry finds but whose Call returns a Go error (a bug, not a tool error)
	b := newEnvWith(t, &boomTools{})
	v := b.post(scopedToken, v2025, req(7, "tools/call", `{"name":"autodeploy_boom"}`), nil).wantError(t, 200, -32603)
	if strings.Contains(v.Error.Message, "boom") {
		t.Errorf("the internal error leaked its cause: %q", v.Error.Message)
	}
}

type boomTools struct{ fakeTools }

func (b *boomTools) Find(p auth.Principal, name string) (Tool, bool) {
	if name == "autodeploy_boom" {
		return Tool{Name: name}, true
	}
	return b.fakeTools.Find(p, name)
}

func newEnvWith(t *testing.T, tools Registry) *env {
	t.Helper()
	e := newEnv(t)
	now := *e.clock
	clock := func() time.Time { return now }
	tokens := &fakeTokens{byHash: map[string]*store.APIToken{
		auth.HashToken(scopedToken): {ID: "t1", UserID: "u1", Name: "agent", Kind: store.TokenKindScoped, Scopes: []string{auth.ScopeAppsRead}, AppIDs: []string{"*"}},
	}}
	srv := NewServer(Config{
		Auth:           auth.NewTokenAuthenticator(tokens, fakeUsers{}, clock),
		ClientIPs:      auth.NewClientIPResolver(nil),
		FailureLimiter: auth.NewWindow(auth.TokenFailureMax, auth.TokenFailureWindow, clock),
		Tools:          tools,
		Now:            clock,
	})
	e.h = server.New()
	e.h.POST("/mcp", srv.Handle)
	return e
}

func TestMCP_Transport_UnknownMethod(t *testing.T) {
	e := newEnv(t)
	// 2025-06-18: a JSON-RPC error in a 200 answer.
	e.post(scopedToken, v2025, req(8, "resources/list", ""), nil).wantError(t, 200, -32601)
	// 2026-07-28: HTTP 404 with the JSON-RPC error (the spec's way to tell it from a legacy 404).
	e.post(scopedToken, v2026, req(9, "resources/list", `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}`),
		map[string]string{"Mcp-Method": "resources/list"}).wantError(t, 404, -32601)
}

func TestMCP_Transport_NotificationIs202WithNoBody(t *testing.T) {
	e := newEnv(t)
	r := e.post(scopedToken, v2025, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil)
	if r.status != 202 || r.body != "" {
		t.Fatalf("notification = %d %q, want 202 with no body", r.status, r.body)
	}
}

func TestMCP_Transport_GetAndDeleteAre405(t *testing.T) {
	e := newEnv(t)
	for _, m := range []string{"GET", "DELETE"} {
		r := e.do(m, map[string]string{"Authorization": "Bearer " + scopedToken, "Accept": "text/event-stream"}, "")
		if r.status != 405 || r.hdr("Allow") != "POST" {
			t.Errorf("%s /mcp = %d Allow=%q, want 405 Allow: POST (no SSE stream, no session to end)", m, r.status, r.hdr("Allow"))
		}
	}
}

func TestMCP_Transport_MalformedBodies(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		name, body string
		code       int
	}{
		{"not JSON", `{"jsonrpc":`, -32700},
		{"empty", ``, -32700},
		{"batch", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, -32600},
		{"wrong jsonrpc", `{"jsonrpc":"1.0","id":1,"method":"ping"}`, -32600},
		{"no method", `{"jsonrpc":"2.0","id":1}`, -32600},
		{"id is an object", `{"jsonrpc":"2.0","id":{},"method":"ping"}`, -32600},
		{"id is null", `{"jsonrpc":"2.0","id":null,"method":"ping"}`, -32600},
		{"a response from the client", `{"jsonrpc":"2.0","id":1,"result":{}}`, -32600},
		{"params is a string", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":"x"}`, -32600},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e.post(scopedToken, v2025, tc.body, nil).wantError(t, 400, tc.code)
		})
	}
}

func TestMCP_Transport_ContentTypeAcceptAndSize(t *testing.T) {
	e := newEnv(t)
	body := req(1, "ping", "")
	if r := e.do("POST", map[string]string{"Authorization": "Bearer " + scopedToken, "MCP-Protocol-Version": v2025, "Accept": "application/json", "Content-Type": "text/plain"}, body); r.status != 415 {
		t.Errorf("text/plain = %d, want 415", r.status)
	}
	if r := e.do("POST", map[string]string{"Authorization": "Bearer " + scopedToken, "MCP-Protocol-Version": v2025, "Content-Type": "application/json"}, body); r.status != 406 {
		t.Errorf("no Accept = %d, want 406 (the client MUST list application/json)", r.status)
	}
	if r := e.do("POST", map[string]string{"Authorization": "Bearer " + scopedToken, "MCP-Protocol-Version": v2025, "Content-Type": "application/json", "Accept": "text/event-stream"}, body); r.status != 406 {
		t.Errorf("Accept without application/json = %d, want 406 (answers are one JSON object)", r.status)
	}
	if r := e.do("POST", map[string]string{"Authorization": "Bearer " + scopedToken, "MCP-Protocol-Version": v2025, "Content-Type": "application/json; charset=utf-8", "Accept": "*/*"}, body); r.status != 200 {
		t.Errorf("charset + */* = %d, want 200", r.status)
	}
	big := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"` + strings.Repeat("a", MaxBodyBytes) + `"}}`
	if r := e.post(scopedToken, v2025, big, nil); r.status != 413 {
		t.Errorf("oversized body = %d, want 413", r.status)
	}
}

// ---- protocol version header (Q18) -------------------------------------------------------------

func TestMCP_Transport_ProtocolVersionHeader(t *testing.T) {
	e := newEnv(t)
	// only initialize may omit the header (the version is negotiated by it)
	e.post(scopedToken, "", req(1, "ping", ""), nil).wantError(t, 400, -32020)
	if r := e.post(scopedToken, "", req(1, "initialize", initParams), nil); r.status != 200 {
		t.Errorf("initialize without the header = %d, want 200", r.status)
	}
	// an unsupported version is a 400 that lists the supported ones
	v := e.post(scopedToken, "2024-11-05", req(1, "ping", ""), nil).wantError(t, 400, -32602)
	supported, _ := v.Error.Data["supported"].([]any)
	if len(supported) != 2 || supported[0] != v2026 || supported[1] != v2025 {
		t.Errorf("supported = %v, want [%s %s]", supported, v2026, v2025)
	}
	for _, ver := range []string{v2025, v2026} {
		hdr := map[string]string{}
		params := ""
		if ver == v2026 {
			hdr["Mcp-Method"] = "ping"
			params = `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}`
		}
		if r := e.post(scopedToken, ver, req(1, "ping", params), hdr); r.status != 200 {
			t.Errorf("version %s = %d %q, want 200", ver, r.status, r.body)
		}
	}
}

func TestMCP_Transport_2026HeadersMustMatchTheBody(t *testing.T) {
	e := newEnv(t)
	meta := `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}`
	call := req(1, "tools/call", `{`+meta+`,"name":"autodeploy_echo","arguments":{}}`)
	ok := map[string]string{"Mcp-Method": "tools/call", "Mcp-Name": "autodeploy_echo"}
	if r := e.post(scopedToken, v2026, call, ok); r.status != 200 || r.rpc(t).Error != nil {
		t.Fatalf("matching headers = %d %q", r.status, r.body)
	}
	b64 := "=?base64?" + base64.StdEncoding.EncodeToString([]byte("autodeploy_echo")) + "?="
	if r := e.post(scopedToken, v2026, call, map[string]string{"Mcp-Method": "tools/call", "Mcp-Name": b64}); r.status != 200 {
		t.Errorf("base64 sentinel Mcp-Name = %d %q, want 200 (decoded before comparing)", r.status, r.body)
	}
	for name, hdr := range map[string]map[string]string{
		"missing Mcp-Method":  {"Mcp-Name": "autodeploy_echo"},
		"other Mcp-Method":    {"Mcp-Method": "tools/list", "Mcp-Name": "autodeploy_echo"},
		"missing Mcp-Name":    {"Mcp-Method": "tools/call"},
		"other Mcp-Name":      {"Mcp-Method": "tools/call", "Mcp-Name": "autodeploy_change"},
		"bad base64 Mcp-Name": {"Mcp-Method": "tools/call", "Mcp-Name": "=?base64?***?="},
	} {
		t.Run(name, func(t *testing.T) {
			e.post(scopedToken, v2026, call, hdr).wantError(t, 400, -32020)
		})
	}
	// the version in _meta must be the one of the header
	bad := req(1, "ping", `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2025-06-18"}}`)
	e.post(scopedToken, v2026, bad, map[string]string{"Mcp-Method": "ping"}).wantError(t, 400, -32020)
	none := req(1, "ping", "")
	e.post(scopedToken, v2026, none, map[string]string{"Mcp-Method": "ping"}).wantError(t, 400, -32020)
	if len(e.tools.called) != 1+1 {
		t.Errorf("a request refused for its headers still ran a tool: %v", e.tools.called)
	}
}

// ---- authentication (FR-037, NFR-004, AU7-AU14) -----------------------------------------------

func TestMCP_Auth_NoTokenOrBadToken(t *testing.T) {
	e := newEnv(t)
	const challenge = `Bearer error="invalid_token"`
	for name, token := range map[string]string{"none": "", "unknown": "adt_not-a-real-token", "not a token at all": "hunter2", "expired": oldToken} {
		t.Run(name, func(t *testing.T) {
			r := e.post(token, v2025, req(1, "tools/list", ""), nil)
			r.wantError(t, 401, -32001)
			if got := r.hdr("WWW-Authenticate"); got != challenge {
				t.Errorf("WWW-Authenticate = %q, want %q", got, challenge)
			}
		})
	}
	if len(e.tools.called) != 0 {
		t.Errorf("tools ran without a valid token: %v", e.tools.called)
	}
}

func TestMCP_Auth_OnlyTheBearerSchemeCounts(t *testing.T) {
	e := newEnv(t)
	for _, authz := range []string{"Basic " + base64.StdEncoding.EncodeToString([]byte("x:"+scopedToken)), "Token " + scopedToken, scopedToken} {
		r := e.do("POST", map[string]string{"Authorization": authz, "Content-Type": "application/json", "Accept": "application/json", "MCP-Protocol-Version": v2025}, req(1, "ping", ""))
		r.wantError(t, 401, -32001)
	}
}

func TestMCP_Auth_SessionCookieIsIgnored(t *testing.T) {
	e := newEnv(t)
	r := e.post("", v2025, req(1, "tools/list", ""), map[string]string{"Cookie": "__Host-admin_session=anything; admin_session=anything"})
	r.wantError(t, 401, -32001)
}

func TestMCP_Auth_TokenInTheQueryIs400(t *testing.T) {
	e := newEnv(t)
	for _, q := range []string{"?access_token=" + scopedToken, "?token=" + scopedToken, "?api_key=" + scopedToken, "?anything=" + scopedToken} {
		var hs []ut.Header
		for k, v := range map[string]string{"Authorization": "Bearer " + scopedToken, "Content-Type": "application/json", "Accept": "application/json", "MCP-Protocol-Version": v2025} {
			hs = append(hs, ut.Header{Key: k, Value: v})
		}
		body := req(1, "ping", "")
		w := ut.PerformRequest(e.h.Engine, "POST", mcpURL+q, &ut.Body{Body: strings.NewReader(body), Len: len(body)}, hs...)
		r := w.Result()
		if r.StatusCode() != 400 {
			t.Errorf("%s = %d, want 400 (a token in a URL leaks into logs)", q, r.StatusCode())
		}
		if strings.Contains(string(r.Body()), scopedToken) {
			t.Errorf("%s: the answer repeats the token", q)
		}
	}
}

func TestMCP_Auth_LegacyFullIs403(t *testing.T) {
	e := newEnv(t)
	r := e.post(legacyToken, v2025, req(1, "tools/list", ""), nil)
	v := r.wantError(t, 403, -32003)
	if !strings.Contains(v.Error.Message, "scoped token") {
		t.Errorf("message = %q, want it to say to use a scoped token", v.Error.Message)
	}
	if v.Error.Data["code"] != "insufficient_scope" {
		t.Errorf("data = %v, want code insufficient_scope", v.Error.Data)
	}
	if r.hdr("WWW-Authenticate") != "" {
		t.Errorf("a refused-but-valid token gets no challenge: %q", r.hdr("WWW-Authenticate"))
	}
}

func TestMCP_Auth_ForeignOriginIs403(t *testing.T) {
	e := newEnv(t)
	for _, origin := range []string{"https://evil.example", "http://app.test.evil.example", "null"} {
		r := e.post(scopedToken, v2025, req(1, "ping", ""), map[string]string{"Origin": origin})
		r.wantError(t, 403, -32003)
	}
	// the server's own origin, and no Origin at all (a non-browser client), are fine
	if r := e.post(scopedToken, v2025, req(1, "ping", ""), map[string]string{"Origin": "http://app.test"}); r.status != 200 {
		t.Errorf("own origin = %d, want 200", r.status)
	}
	// the Origin check comes before authentication: a foreign origin never learns whether the token is valid
	if r := e.post("", v2025, req(1, "ping", ""), map[string]string{"Origin": "https://evil.example"}); r.status != 403 {
		t.Errorf("foreign origin without a token = %d, want 403", r.status)
	}
}

func TestMCP_Auth_FailuresAreCountedPerIPAndBlockWith429(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < auth.TokenFailureMax; i++ {
		e.post("adt_wrong", v2025, req(1, "ping", ""), nil).wantError(t, 401, -32001)
	}
	r := e.post("adt_wrong", v2025, req(1, "ping", ""), nil)
	r.wantError(t, 429, -32029)
	if r.hdr("Retry-After") == "" {
		t.Error("429 without Retry-After")
	}
	// FR-066: a VALID token is still served from a blocked IP.
	if r := e.post(scopedToken, v2025, req(1, "ping", ""), nil); r.status != 200 {
		t.Errorf("valid token from a blocked IP = %d, want 200", r.status)
	}
}

func TestMCP_Auth_MutatingCallsAreLimitedTo60PerMinutePerToken(t *testing.T) {
	e := newEnv(t)
	call := req(1, "tools/call", `{"name":"autodeploy_change","arguments":{}}`)
	for i := 0; i < 60; i++ {
		if r := e.post(scopedToken, v2025, call, nil); r.status != 200 {
			t.Fatalf("call %d = %d %q", i+1, r.status, r.body)
		}
	}
	r := e.post(scopedToken, v2025, call, nil)
	r.wantError(t, 429, -32029)
	if r.hdr("Retry-After") == "" {
		t.Error("429 without Retry-After")
	}
	if len(e.tools.called) != 60 {
		t.Errorf("the 61st call ran: %d calls", len(e.tools.called))
	}
	// reads are not counted
	if r := e.post(scopedToken, v2025, req(2, "tools/call", `{"name":"autodeploy_echo","arguments":{}}`), nil); r.status != 200 {
		t.Errorf("a read after the limit = %d, want 200", r.status)
	}
	// the window moves on
	*e.clock = e.clock.Add(61 * time.Second)
	if r := e.post(scopedToken, v2025, call, nil); r.status != 200 {
		t.Errorf("after a minute = %d, want 200", r.status)
	}
}

func TestMCP_Auth_ToolsListIsComputedPerRequestFromThePrincipal(t *testing.T) {
	e := newEnv(t)
	got := 0
	srv := NewServer(Config{
		Auth:           auth.NewTokenAuthenticator(&fakeTokens{byHash: map[string]*store.APIToken{auth.HashToken(scopedToken): {ID: "t1", UserID: "u1", Kind: store.TokenKindScoped, Scopes: []string{auth.ScopeLogsRead}, AppIDs: []string{"a1"}}}}, fakeUsers{}, nil),
		ClientIPs:      auth.NewClientIPResolver(nil),
		FailureLimiter: auth.NewWindow(10, time.Minute, nil),
		Tools:          principalTools{seen: func(p auth.Principal) { got++; _ = p }},
	})
	e.h = server.New()
	e.h.POST("/mcp", srv.Handle)
	e.post(scopedToken, v2025, req(1, "tools/list", ""), nil)
	e.post(scopedToken, v2025, req(2, "tools/list", ""), nil)
	if got != 2 {
		t.Errorf("registry asked %d times for 2 tools/list calls, want one per request", got)
	}
}

type principalTools struct{ seen func(auth.Principal) }

func (p principalTools) List(pr auth.Principal) []Tool {
	p.seen(pr)
	if pr.TokenID != "t1" || len(pr.Scopes) != 1 || pr.Scopes[0] != auth.ScopeLogsRead {
		return nil
	}
	return []Tool{{Name: "autodeploy_get_logs", InputSchema: json.RawMessage(`{}`)}}
}
func (principalTools) Find(auth.Principal, string) (Tool, bool) { return Tool{}, false }
func (principalTools) Call(context.Context, auth.Principal, Tool, json.RawMessage) (CallResult, error) {
	return CallResult{}, nil
}
