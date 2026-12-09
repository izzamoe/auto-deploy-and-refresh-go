package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 G (FR-038, FR-039, FR-041, FR-042; contracts/mcp-tools.md §2-§4): the tool registry.

var updateGolden = flag.Bool("update", false, "rewrite testdata/tools-list-*.golden.json")

func scoped(scopes ...string) auth.Principal {
	return auth.Principal{Kind: auth.KindToken, TokenKind: store.TokenKindScoped, TokenID: "t1", TokenName: "agent", Scopes: scopes, AppIDs: []string{"*"}}
}

func names(tools []Tool) []string {
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Name)
	}
	return out
}

// the contract order of §3
var contractOrder = []string{
	"autodeploy_get_context",
	"autodeploy_get_app_context",
	"autodeploy_deploy_and_wait",
	"autodeploy_get_deploy",
	"autodeploy_preflight",
	"autodeploy_diagnose_failed_deploy",
	"autodeploy_get_logs",
	"autodeploy_rollback_to",
	"autodeploy_set_config",
	"autodeploy_service",
	"autodeploy_propose",
	"autodeploy_get_proposal",
	"autodeploy_execute_proposal",
	"autodeploy_plan_manifest",
	"autodeploy_apply_manifest",
	"autodeploy_list_audit",
	"autodeploy_submit_feedback",
}

// ---- tools/list per scope ------------------------------------------------------------------

func TestMCP_ToolsListPerScope(t *testing.T) {
	reg := NewToolRegistry(nil)
	profiles := []struct {
		name   string
		scopes []string
		want   []string
	}{
		{"deploy-only", []string{auth.ScopeDeploy}, []string{
			"autodeploy_get_context", "autodeploy_deploy_and_wait", "autodeploy_rollback_to", "autodeploy_submit_feedback"}},
		{"read-only", []string{auth.ScopeAppsRead, auth.ScopeLogsRead}, []string{
			"autodeploy_get_context", "autodeploy_get_app_context", "autodeploy_get_deploy", "autodeploy_preflight",
			"autodeploy_diagnose_failed_deploy", "autodeploy_get_logs", "autodeploy_service", "autodeploy_get_proposal", "autodeploy_plan_manifest", "autodeploy_submit_feedback"}},
		{"config", []string{auth.ScopeAppsRead, auth.ScopeConfigWrite}, []string{
			"autodeploy_get_context", "autodeploy_get_app_context", "autodeploy_get_deploy", "autodeploy_preflight",
			"autodeploy_diagnose_failed_deploy", "autodeploy_set_config", "autodeploy_service", "autodeploy_get_proposal", "autodeploy_plan_manifest", "autodeploy_apply_manifest", "autodeploy_submit_feedback"}},
		{"dangerous", []string{auth.ScopeAppsRead, auth.ScopeDangerous}, []string{
			"autodeploy_get_context", "autodeploy_get_app_context", "autodeploy_get_deploy", "autodeploy_preflight",
			"autodeploy_diagnose_failed_deploy", "autodeploy_service", "autodeploy_propose", "autodeploy_get_proposal",
			"autodeploy_execute_proposal", "autodeploy_plan_manifest", "autodeploy_submit_feedback"}},
		{"secrets", []string{auth.ScopeSecretsWrite}, []string{
			"autodeploy_get_context", "autodeploy_propose", "autodeploy_execute_proposal", "autodeploy_submit_feedback"}},
		{"audit", []string{auth.ScopeAuditRead}, []string{
			"autodeploy_get_context", "autodeploy_list_audit", "autodeploy_submit_feedback"}},
		{"everything", auth.AllScopes(), contractOrder},
	}
	for _, pr := range profiles {
		t.Run(pr.name, func(t *testing.T) {
			got := reg.List(scoped(pr.scopes...))
			if !reflect.DeepEqual(names(got), pr.want) {
				t.Fatalf("tools = %v\nwant    %v", names(got), pr.want)
			}
			// the golden file pins the full listing (descriptions, schemas, annotations)
			raw, err := json.MarshalIndent(got, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			raw = append(raw, '\n')
			path := filepath.Join("testdata", "tools-list-"+pr.name+".golden.json")
			if *updateGolden {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, raw, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("golden missing: %v (run with -update, then read the file)", err)
			}
			if !bytes.Equal(raw, want) {
				t.Errorf("tools/list for %s drifted from %s (run with -update if intended)", pr.name, path)
			}
		})
	}
}

func TestMCP_ToolsListIsDeterministicAndInContractOrder(t *testing.T) {
	reg := NewToolRegistry(nil)
	p := scoped(auth.AllScopes()...)
	a, _ := json.Marshal(reg.List(p))
	for i := 0; i < 5; i++ {
		b, _ := json.Marshal(NewToolRegistry(nil).List(p))
		if !bytes.Equal(a, b) {
			t.Fatal("tools/list differs between registries or calls")
		}
	}
	if got := names(reg.List(p)); !reflect.DeepEqual(got, contractOrder) {
		t.Errorf("order = %v, want the contract order %v", got, contractOrder)
	}
}

func TestMCP_ToolsListIsEmptyForAPrincipalThatIsNotScoped(t *testing.T) {
	reg := NewToolRegistry(nil)
	for _, p := range []auth.Principal{
		{Kind: auth.KindToken, TokenKind: store.TokenKindLegacyFull},
		{Kind: auth.KindSession},
		{},
	} {
		if got := reg.List(p); len(got) != 0 {
			t.Errorf("%+v got tools %v: only a scoped token has tools", p, names(got))
		}
		if _, ok := reg.Find(p, "autodeploy_get_context"); ok {
			t.Errorf("%+v can find a tool", p)
		}
	}
}

func TestMCP_FindMatchesList(t *testing.T) {
	reg := NewToolRegistry(nil)
	for _, scopes := range [][]string{{auth.ScopeDeploy}, {auth.ScopeAppsRead}, {auth.ScopeAuditRead}, auth.AllScopes(), nil} {
		p := scoped(scopes...)
		listed := map[string]bool{}
		for _, tl := range reg.List(p) {
			listed[tl.Name] = true
			if _, ok := reg.Find(p, tl.Name); !ok {
				t.Errorf("%v: %s is listed but not found", scopes, tl.Name)
			}
		}
		for _, name := range contractOrder {
			if _, ok := reg.Find(p, name); ok != listed[name] {
				t.Errorf("%v: Find(%s) = %v but listed = %v", scopes, name, ok, listed[name])
			}
		}
	}
	if _, ok := reg.Find(scoped(auth.AllScopes()...), "autodeploy_nothing"); ok {
		t.Error("an unknown tool was found")
	}
}

// ---- strict input (TS6, TS7, TS16, PD10) -----------------------------------------------------

// minimalArgs is one valid call per tool; a tool without an entry fails the test below, so a
// new tool cannot skip the strictness checks.
var minimalArgs = map[string]string{
	"autodeploy_get_context":            `{}`,
	"autodeploy_get_app_context":        `{"app":"alpha"}`,
	"autodeploy_deploy_and_wait":        `{"app":"alpha","tag":"v1.2.3"}`,
	"autodeploy_get_deploy":             `{"jobId":"job-1"}`,
	"autodeploy_preflight":              `{"app":"alpha","tag":"v1.2.3"}`,
	"autodeploy_diagnose_failed_deploy": `{"app":"alpha"}`,
	"autodeploy_get_logs":               `{"app":"alpha"}`,
	"autodeploy_rollback_to":            `{"app":"alpha","target":"previous","reason":"the new release crashes"}`,
	"autodeploy_set_config":             `{"app":"alpha","envSet":{"LOG_LEVEL":"debug"}}`,
	"autodeploy_service":                `{"app":"alpha","action":"status"}`,
	"autodeploy_propose":                `{"action":"service.stop","app":"alpha","params":{},"reason":"maintenance"}`,
	"autodeploy_get_proposal":           `{"proposalId":"p1"}`,
	"autodeploy_execute_proposal":       `{"proposalId":"p1"}`,
	"autodeploy_plan_manifest":          `{"manifest":"version: 1\napp:\n  name: alpha\n"}`,
	"autodeploy_apply_manifest":         `{"planId":"plan-1"}`,
	"autodeploy_list_audit":             `{}`,
	"autodeploy_submit_feedback":        `{"text":"the preflight hint was unclear"}`,
}

type recorder struct{ calls []string }

func (r *recorder) handler(name string) Handler {
	return func(_ context.Context, _ auth.Principal, _ json.RawMessage) (CallResult, error) {
		r.calls = append(r.calls, name)
		return CallResult{Content: []Content{{Type: "text", Text: "ok"}}}, nil
	}
}

func recordingRegistry() (*ToolRegistry, *recorder) {
	rec := &recorder{}
	handlers := map[string]Handler{}
	for _, name := range contractOrder {
		handlers[name] = rec.handler(name)
	}
	return NewToolRegistry(handlers), rec
}

func callTool(t *testing.T, reg *ToolRegistry, p auth.Principal, name, args string) CallResult {
	t.Helper()
	tool, ok := reg.Find(p, name)
	if !ok {
		t.Fatalf("%s is not visible to the principal", name)
	}
	res, err := reg.Call(context.Background(), p, tool, json.RawMessage(args))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

func errCode(t *testing.T, res CallResult) string {
	t.Helper()
	if !res.IsError {
		t.Fatalf("result is not a tool error: %+v", res)
	}
	m, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("structuredContent = %T, want the error object", res.StructuredContent)
	}
	for _, k := range []string{"code", "message", "retryable"} {
		if _, ok := m[k]; !ok {
			t.Errorf("tool error has no %q: %v", k, m)
		}
	}
	if len(res.Content) != 1 || !strings.Contains(res.Content[0].Text, `"code"`) {
		t.Errorf("a copy of the error as JSON text is expected: %+v", res.Content)
	}
	return m["code"].(string)
}

func TestMCP_InputRejectsExtraFields(t *testing.T) {
	reg, rec := recordingRegistry()
	all := scoped(auth.AllScopes()...)
	for _, name := range contractOrder {
		t.Run(name, func(t *testing.T) {
			args, ok := minimalArgs[name]
			if !ok {
				t.Fatalf("add a minimal valid call for %s to minimalArgs", name)
			}
			rec.calls = nil
			if res := callTool(t, reg, all, name, args); res.IsError {
				t.Fatalf("the minimal call is refused: %+v", res)
			}
			if len(rec.calls) != 1 {
				t.Fatalf("the valid call did not reach the handler: %v", rec.calls)
			}

			rec.calls = nil
			extra := strings.TrimSuffix(args, "}") + `,"S3CRET-FIELD-NAME":"S3CRET-VALUE-0123456789"}`
			if args == `{}` {
				extra = `{"S3CRET-FIELD-NAME":"S3CRET-VALUE-0123456789"}`
			}
			res := callTool(t, reg, all, name, extra)
			if code := errCode(t, res); code != "validation_failed" {
				t.Errorf("code = %q, want validation_failed", code)
			}
			if len(rec.calls) != 0 {
				t.Errorf("a call with an extra field reached the handler")
			}
			raw, _ := json.Marshal(res)
			if strings.Contains(string(raw), "S3CRET-VALUE") {
				t.Errorf("the validation error repeats the value of the input: %s", raw)
			}
		})
	}
}

func TestMCP_InputRejectsWrongShapes(t *testing.T) {
	reg, rec := recordingRegistry()
	all := scoped(auth.AllScopes()...)
	bad := []struct{ tool, args string }{
		{"autodeploy_get_app_context", `{}`},                                        // app required
		{"autodeploy_get_app_context", `{"app":""}`},                                // not empty
		{"autodeploy_get_app_context", `{"app":"alpha","detail":"everything"}`},     // enum
		{"autodeploy_deploy_and_wait", `{"app":"alpha"}`},                           // tag required
		{"autodeploy_deploy_and_wait", `{"app":"alpha","tag":"v1","timeoutSec":0}`}, // 1..600
		{"autodeploy_deploy_and_wait", `{"app":"alpha","tag":"v1","timeoutSec":601}`},
		{"autodeploy_deploy_and_wait", `{"app":"alpha","tag":"v1","timeoutSec":"5"}`},
		{"autodeploy_deploy_and_wait", `{"app":"alpha","tag":"v1","idempotencyKey":""}`},
		{"autodeploy_get_deploy", `{"jobId":"j","waitSec":601}`},
		{"autodeploy_get_logs", `{"app":"alpha","lines":501}`},
		{"autodeploy_get_logs", `{"app":"alpha","source":"kernel"}`},
		{"autodeploy_get_logs", `{"app":"alpha","grep":"` + strings.Repeat("a", 201) + `"}`},
		{"autodeploy_rollback_to", `{"app":"alpha","target":"previous"}`}, // reason required
		{"autodeploy_rollback_to", `{"app":"alpha","target":"previous","reason":"` + strings.Repeat("r", 501) + `"}`},
		{"autodeploy_set_config", `{"app":"alpha","envSet":{"A":1}}`}, // values are strings
		{"autodeploy_set_config", `{"app":"alpha","envUnset":"A"}`},
		{"autodeploy_service", `{"app":"alpha","action":"stop"}`}, // stop is not an action: propose service.stop
		{"autodeploy_service", `{"app":"alpha","action":"rm -rf"}`},
		{"autodeploy_propose", `{"action":"shell.run","params":{},"reason":"x"}`}, // closed list
		{"autodeploy_propose", `{"action":"service.stop","params":{}}`},           // reason required
		{"autodeploy_list_audit", `{"limit":201}`},
		{"autodeploy_submit_feedback", `{"text":""}`},
		{"autodeploy_submit_feedback", `{"text":"` + strings.Repeat("t", 4001) + `"}`},
	}
	for _, tc := range bad {
		rec.calls = nil
		res := callTool(t, reg, all, tc.tool, tc.args)
		if code := errCode(t, res); code != "validation_failed" {
			t.Errorf("%s %s: code %q, want validation_failed", tc.tool, tc.args, code)
		}
		if len(rec.calls) != 0 {
			t.Errorf("%s %s: reached the handler", tc.tool, tc.args)
		}
	}
	// not JSON / not an object at all
	for _, args := range []string{`[]`, `"x"`, `null`, `{`} {
		if code := errCode(t, callTool(t, reg, all, "autodeploy_get_context", args)); code != "validation_failed" {
			t.Errorf("args %s: code %q, want validation_failed", args, code)
		}
	}
}

func TestMCP_SchemasAreStrict(t *testing.T) {
	reg := NewToolRegistry(nil)
	for _, tool := range reg.List(scoped(auth.AllScopes()...)) {
		var schema any
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			t.Fatalf("%s: inputSchema is not JSON: %v", tool.Name, err)
		}
		root, _ := schema.(map[string]any)
		if root["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
			t.Errorf("%s: $schema = %v, want JSON Schema 2020-12", tool.Name, root["$schema"])
		}
		walkObjects(schema, tool.Name, func(path string, obj map[string]any) {
			if _, fixed := obj["properties"]; fixed && obj["additionalProperties"] != false {
				t.Errorf("%s %s: an object with properties must set additionalProperties:false", tool.Name, path)
			}
		})
		if tool.Description == "" {
			t.Errorf("%s: empty description", tool.Name)
		}
	}
}

func walkObjects(v any, path string, fn func(string, map[string]any)) {
	switch x := v.(type) {
	case map[string]any:
		if x["type"] == "object" {
			fn(path, x)
		}
		for k, c := range x {
			walkObjects(c, path+"/"+k, fn)
		}
	case []any:
		for i, c := range x {
			walkObjects(c, path, fn)
			_ = i
		}
	}
}

// ---- no shell tools (FR-042) -----------------------------------------------------------------

// The contract regexp (?i)exec|shell|run_command would also match autodeploy_execute_proposal,
// a tool of the same contract (§3); what FR-042 forbids is a tool that runs a command, so the
// pattern matches "exec" only as a whole word of the name.
var shellish = regexp.MustCompile(`(?i)shell|run_command|command|(^|_)exec($|_)|(^|_)(bash|sh|eval|system)($|_)`)

func TestMCP_NoShellTools(t *testing.T) {
	reg := NewToolRegistry(nil)
	for _, tool := range reg.List(scoped(auth.AllScopes()...)) {
		if shellish.MatchString(tool.Name) {
			t.Errorf("tool %s looks like a way to run a command (FR-042)", tool.Name)
		}
		if !strings.HasPrefix(tool.Name, "autodeploy_") {
			t.Errorf("tool %s lacks the autodeploy_ prefix (TS11)", tool.Name)
		}
		var schema map[string]any
		_ = json.Unmarshal(tool.InputSchema, &schema)
		props, _ := schema["properties"].(map[string]any)
		for p := range props {
			if shellish.MatchString(p) {
				t.Errorf("tool %s has a parameter %q that looks like a command", tool.Name, p)
			}
		}
	}
	if !shellish.MatchString("autodeploy_run_command") || !shellish.MatchString("autodeploy_exec") || shellish.MatchString("autodeploy_execute_proposal") {
		t.Error("the shell pattern itself is wrong")
	}
}

// ---- annotations (AN2, AN9, FR-041) ----------------------------------------------------------

func b(v bool) *bool { return &v }

func TestMCP_AnnotationsMatchTheContractTable(t *testing.T) {
	// R/D/I/O of contracts/mcp-tools.md §3
	want := map[string][4]bool{
		"autodeploy_get_context":            {true, false, true, false},
		"autodeploy_get_app_context":        {true, false, true, true},
		"autodeploy_deploy_and_wait":        {false, false, false, true},
		"autodeploy_get_deploy":             {true, false, true, false},
		"autodeploy_preflight":              {true, false, true, true},
		"autodeploy_diagnose_failed_deploy": {true, false, true, false},
		"autodeploy_get_logs":               {true, false, true, false},
		"autodeploy_rollback_to":            {false, true, false, false},
		"autodeploy_set_config":             {false, false, false, false},
		"autodeploy_service":                {false, false, false, false},
		"autodeploy_propose":                {false, false, false, false},
		"autodeploy_get_proposal":           {true, false, true, false},
		"autodeploy_execute_proposal":       {false, true, false, false},
		"autodeploy_plan_manifest":          {true, false, true, false},
		"autodeploy_apply_manifest":         {false, false, false, false},
		"autodeploy_list_audit":             {true, false, true, false},
		"autodeploy_submit_feedback":        {false, false, true, false},
	}
	reg := NewToolRegistry(nil)
	for _, tool := range reg.List(scoped(auth.AllScopes()...)) {
		a := tool.Annotations
		if a == nil || a.ReadOnlyHint == nil || a.DestructiveHint == nil || a.IdempotentHint == nil || a.OpenWorldHint == nil {
			t.Errorf("%s: all four hints must be present", tool.Name)
			continue
		}
		got := [4]bool{*a.ReadOnlyHint, *a.DestructiveHint, *a.IdempotentHint, *a.OpenWorldHint}
		if got != want[tool.Name] {
			t.Errorf("%s: R/D/I/O = %v, want %v", tool.Name, got, want[tool.Name])
		}
	}
}

// A hint is advice to the client, never a control: autodeploy_get_logs says readOnlyHint:true
// and a token without logs:read still cannot see or call it (the registry and the service layer
// decide, not the annotation).
func TestMCP_AnnotationsPresentButNotEnforcing(t *testing.T) {
	reg, rec := recordingRegistry()
	noLogs := scoped(auth.ScopeAppsRead)
	if _, ok := reg.Find(noLogs, "autodeploy_get_logs"); ok {
		t.Fatal("a readOnlyHint tool is callable without its scope")
	}
	if got := names(reg.List(noLogs)); contains(got, "autodeploy_get_logs") {
		t.Errorf("tools/list shows get_logs without logs:read: %v", got)
	}
	// through the transport the call is the same "unknown tool" as a name that does not exist
	e := newEnvWith(t, reg)
	for _, name := range []string{"autodeploy_get_logs", "autodeploy_nothing"} {
		e.post(scopedToken, v2025, req(1, "tools/call", `{"name":"`+name+`","arguments":{"app":"alpha"}}`), nil).wantError(t, 200, -32602)
	}
	if len(rec.calls) != 0 {
		t.Errorf("a handler ran: %v", rec.calls)
	}
	// and the reverse: the descriptions state the trust rule of the untrusted* fields
	tools := reg.List(scoped(auth.AllScopes()...))
	for _, tool := range tools {
		if tool.Name == "autodeploy_get_logs" && !strings.Contains(tool.Description, "untrusted") {
			t.Errorf("get_logs must say its output is untrusted: %q", tool.Description)
		}
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestMCP_MutatingToolsCountAgainstTheRateLimit(t *testing.T) {
	reg := NewToolRegistry(nil)
	mutating := map[string]bool{
		"autodeploy_deploy_and_wait": true, "autodeploy_rollback_to": true, "autodeploy_set_config": true,
		"autodeploy_service": true, "autodeploy_propose": true, "autodeploy_execute_proposal": true, "autodeploy_submit_feedback": true,
		"autodeploy_apply_manifest": true,
	}
	for _, tool := range reg.List(scoped(auth.AllScopes()...)) {
		if tool.Mutating != mutating[tool.Name] {
			t.Errorf("%s: Mutating = %v, want %v", tool.Name, tool.Mutating, mutating[tool.Name])
		}
	}
}

func TestMCP_ToolWithoutAHandlerIsAToolErrorNotAPanic(t *testing.T) {
	reg := NewToolRegistry(nil)
	res := callTool(t, reg, scoped(auth.AllScopes()...), "autodeploy_get_context", `{}`)
	if code := errCode(t, res); code != "not_implemented" {
		t.Errorf("code = %q, want not_implemented", code)
	}
}

func TestMCP_HandlerGoErrorIsReturnedForTheTransportToHide(t *testing.T) {
	reg := NewToolRegistry(map[string]Handler{
		"autodeploy_get_context": func(context.Context, auth.Principal, json.RawMessage) (CallResult, error) {
			return CallResult{}, os.ErrInvalid
		},
	})
	tool, _ := reg.Find(scoped(auth.ScopeAppsRead), "autodeploy_get_context")
	if _, err := reg.Call(context.Background(), scoped(auth.ScopeAppsRead), tool, json.RawMessage(`{}`)); err == nil {
		t.Error("a handler error is swallowed")
	}
}
