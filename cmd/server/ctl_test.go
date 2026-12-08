package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// 003 N (FR-051, Q8 = a subcommand): `auto-deploy ctl` is a non-interactive CLI over the admin API.
// These tests run it against a fake server; no network beyond 127.0.0.1.

var updateCtlGolden = flag.Bool("update-ctl", false, "rewrite testdata/ctl_*.golden.json")

const ctlToken = "synthetic-ctl-token-0001"

type ctlReq struct {
	Method, Path, Query, Auth, IdemKey, Body string
}

type fakeAD struct {
	*httptest.Server
	mu     sync.Mutex
	reqs   []ctlReq
	routes map[string]http.HandlerFunc
}

func newFakeAD(t *testing.T, routes map[string]http.HandlerFunc) *fakeAD {
	t.Helper()
	f := &fakeAD{routes: routes}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, ctlReq{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("Idempotency-Key"), string(body)})
		h := f.routes[r.Method+" "+r.URL.Path]
		f.mu.Unlock()
		if h == nil {
			reply(404, `{"status":"error","code":"not_found","error":"Not found"}`)(w, r)
			return
		}
		h(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeAD) requests() []ctlReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ctlReq(nil), f.reqs...)
}

func (f *fakeAD) count(method, path string) int {
	n := 0
	for _, r := range f.requests() {
		if r.Method == method && r.Path == path {
			n++
		}
	}
	return n
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func replyWait(status int, body string, timedOut bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if timedOut {
			w.Header().Set("X-Wait-Timeout", "true")
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// ctl runs the subcommand against f with the default env (URL + token); env entries override, "" unsets.
func ctl(t *testing.T, f *fakeAD, env map[string]string, args ...string) (code int, out, errOut string) {
	t.Helper()
	e := map[string]string{"AUTODEPLOY_TOKEN": ctlToken}
	if f != nil {
		e["AUTODEPLOY_URL"] = f.URL
	}
	for k, v := range env {
		e[k] = v
	}
	var o, er bytes.Buffer
	code = runCtl(args, func(k string) string { return e[k] }, &o, &er)
	return code, o.String(), er.String()
}

const appsBody = `{"apps":[{"id":"app1","name":"alpha","enabled":true},{"id":"app2","name":"beta","enabled":true}]}`

const (
	jobOK     = `{"jobId":"j1","appId":"app1","appName":"alpha","tag":"v1.0.0","status":"succeeded","terminal":true,"trigger":"manual_deploy","rolledBack":false,"createdAt":"2026-01-02T03:04:05Z"}`
	jobRun    = `{"jobId":"j1","appId":"app1","appName":"alpha","tag":"v1.0.0","status":"in_progress","terminal":false,"trigger":"manual_deploy","rolledBack":false,"createdAt":"2026-01-02T03:04:05Z"}`
	jobFailed = `{"jobId":"j1","appId":"app1","appName":"alpha","tag":"v1.0.0","status":"failed","terminal":true,"trigger":"manual_deploy","failureCode":"%s","hint":"the hint","rolledBack":true,"createdAt":"2026-01-02T03:04:05Z"}`
)

func deployRoutes(jobBody string) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"GET /admin/api/v1/apps":              reply(200, appsBody),
		"POST /admin/api/v1/apps/app1/deploy": reply(202, `{"status":"queued","tag":"v1.0.0","jobId":"j1","statusUrl":"/admin/api/v1/jobs/j1","waitUrl":"/admin/api/v1/jobs/j1/wait"}`),
		"GET /admin/api/v1/jobs/j1/wait":      replyWait(200, jobBody, false),
		"GET /admin/api/v1/jobs/j1":           reply(200, jobBody),
	}
}

func TestCLI_ExitCodes(t *testing.T) {
	failed := func(code string) string { return strings.Replace(jobFailed, "%s", code, 1) }
	canceled := strings.Replace(jobOK, `"status":"succeeded"`, `"status":"canceled"`, 1)
	cases := []struct {
		name string
		want int
		args []string
		rt   map[string]http.HandlerFunc
	}{
		{"0 success", 0, []string{"apps"}, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": reply(200, appsBody)}},
		{"0 job succeeded", 0, []string{"deploy", "alpha", "v1.0.0", "--wait"}, deployRoutes(jobOK)},
		{"1 usage: deploy without a tag", 1, []string{"deploy", "alpha"}, nil},
		{"1 usage: unknown command", 1, []string{"frobnicate"}, nil},
		{"1 usage: no command", 1, nil, nil},
		{"1 validation_failed", 1, []string{"apps"}, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": reply(400, `{"status":"error","code":"validation_failed","error":"Validation failed"}`)}},
		{"1 invalid_tag", 1, []string{"deploy", "alpha", "v1"}, map[string]http.HandlerFunc{
			"GET /admin/api/v1/apps": reply(200, appsBody), "POST /admin/api/v1/apps/app1/deploy": reply(400, `{"status":"error","code":"invalid_tag","error":"Invalid tag"}`)}},
		{"2 unauthorized", 2, []string{"apps"}, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": reply(401, `{"status":"error","code":"unauthorized","error":"Unauthorized"}`)}},
		{"2 token_expired", 2, []string{"apps"}, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": reply(401, `{"status":"error","code":"token_expired","error":"Token expired"}`)}},
		{"3 insufficient_scope", 3, []string{"apps"}, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": reply(403, `{"status":"error","code":"insufficient_scope","error":"Missing scope"}`)}},
		{"3 forbidden", 3, []string{"apps"}, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": reply(403, `{"status":"error","code":"forbidden","error":"Forbidden"}`)}},
		{"4 approval_required", 4, []string{"apps"}, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": reply(403, `{"status":"error","code":"approval_required","error":"Approval required","proposeWith":{"method":"POST","path":"/admin/api/v1/proposals","body":{"action":"service.stop"}}}`)}},
		{"5 not_found", 5, []string{"apps"}, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": reply(404, `{"status":"error","code":"not_found","error":"Not found"}`)}},
		{"5 unknown app name", 5, []string{"deploy", "ghost", "v1.0.0"}, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": reply(200, appsBody)}},
		{"6 duplicate without --wait", 6, []string{"deploy", "alpha", "v1.0.0"}, map[string]http.HandlerFunc{
			"GET /admin/api/v1/apps":              reply(200, appsBody),
			"POST /admin/api/v1/apps/app1/deploy": reply(409, `{"status":"error","code":"duplicate","error":"Already queued","activeJobId":"j1"}`)}},
		{"6 idempotency_conflict", 6, []string{"deploy", "alpha", "v1.0.0"}, map[string]http.HandlerFunc{
			"GET /admin/api/v1/apps":              reply(200, appsBody),
			"POST /admin/api/v1/apps/app1/deploy": reply(422, `{"status":"error","code":"idempotency_conflict","error":"Key reused"}`)}},
		{"6 unit_unmanaged", 6, []string{"apps"}, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": reply(409, `{"status":"error","code":"unit_unmanaged","error":"x"}`)}},
		{"6 proposal_expired 410", 6, []string{"proposal", "p1"}, map[string]http.HandlerFunc{"GET /admin/api/v1/proposals/p1": reply(410, `{"status":"error","code":"proposal_expired","error":"x"}`)}},
		{"7 rate_limited", 7, []string{"apps"}, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": reply(429, `{"status":"error","code":"rate_limited","error":"Slow down"}`)}},
		{"7 queue_full", 7, []string{"apps"}, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": reply(503, `{"status":"error","code":"queue_full","error":"Full"}`)}},
		{"8 wait timeout", 8, []string{"deploy", "alpha", "v1.0.0", "--wait", "--timeout", "1"}, deployRoutesWait(jobRun)},
		{"10 artifact_arch_mismatch", 10, []string{"deploy", "alpha", "v1.0.0", "--wait"}, deployRoutes(failed("artifact_arch_mismatch"))},
		{"10 github_auth", 10, []string{"deploy", "alpha", "v1.0.0", "--wait"}, deployRoutes(failed("github_auth"))},
		{"10 download_failed", 10, []string{"deploy", "alpha", "v1.0.0", "--wait"}, deployRoutes(failed("download_failed"))},
		{"10 app_invalid", 10, []string{"deploy", "alpha", "v1.0.0", "--wait"}, deployRoutes(failed("app_invalid"))},
		{"20 health_timeout", 20, []string{"deploy", "alpha", "v1.0.0", "--wait"}, deployRoutes(failed("health_timeout"))},
		{"20 health_crashloop", 20, []string{"deploy", "alpha", "v1.0.0", "--wait"}, deployRoutes(failed("health_crashloop"))},
		{"21 restart_failed", 21, []string{"deploy", "alpha", "v1.0.0", "--wait"}, deployRoutes(failed("restart_failed"))},
		{"21 unit_missing", 21, []string{"deploy", "alpha", "v1.0.0", "--wait"}, deployRoutes(failed("unit_missing"))},
		{"21 install_failed", 21, []string{"deploy", "alpha", "v1.0.0", "--wait"}, deployRoutes(failed("install_failed"))},
		{"30 rollback_unhealthy", 30, []string{"deploy", "alpha", "v1.0.0", "--wait"}, deployRoutes(failed("rollback_unhealthy"))},
		{"30 rollback_failed", 30, []string{"deploy", "alpha", "v1.0.0", "--wait"}, deployRoutes(failed("rollback_failed"))},
		{"40 canceled status", 40, []string{"deploy", "alpha", "v1.0.0", "--wait"}, deployRoutes(canceled)},
		{"40 interrupted", 40, []string{"deploy", "alpha", "v1.0.0", "--wait"}, deployRoutes(failed("interrupted"))},
		{"40 superseded", 40, []string{"job", "j1"}, map[string]http.HandlerFunc{"GET /admin/api/v1/jobs/j1": reply(200, failed("superseded"))}},
		{"50 internal_error job", 50, []string{"deploy", "alpha", "v1.0.0", "--wait"}, deployRoutes(failed("internal_error"))},
		{"50 server 500", 50, []string{"apps"}, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": reply(500, `{"status":"error","code":"internal_error","error":"x"}`)}},
		{"50 unexpected body", 50, []string{"apps"}, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("<html>proxy</html>")) }}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeAD(t, c.rt)
			code, out, errOut := ctl(t, f, nil, c.args...)
			if code != c.want {
				t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", code, c.want, out, errOut)
			}
			for _, s := range []string{out, errOut} {
				if strings.Contains(s, ctlToken) {
					t.Errorf("the token leaked into the output: %q", s)
				}
			}
		})
	}
}

func deployRoutesWait(jobBody string) map[string]http.HandlerFunc {
	r := deployRoutes(jobBody)
	r["GET /admin/api/v1/jobs/j1/wait"] = replyWait(200, jobBody, true)
	return r
}

func TestCLI_ConnectionRefusedIsExit50(t *testing.T) {
	code, out, errOut := ctl(t, nil, map[string]string{"AUTODEPLOY_URL": "http://127.0.0.1:1"}, "apps")
	if code != 50 {
		t.Fatalf("exit %d, want 50 (out %q err %q)", code, out, errOut)
	}
	if !strings.Contains(errOut, "cannot reach") {
		t.Errorf("stderr = %q", errOut)
	}
}

func TestCLI_ApprovalRequiredJSONCarriesProposeWith(t *testing.T) {
	f := newFakeAD(t, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": reply(403,
		`{"status":"error","code":"approval_required","error":"Approval required","proposeWith":{"method":"POST","path":"/admin/api/v1/proposals","body":{"action":"service.stop"}}}`)})
	code, out, _ := ctl(t, f, nil, "apps", "--json")
	if code != 4 {
		t.Fatalf("exit %d, want 4", code)
	}
	var got struct {
		Code        string         `json:"code"`
		ProposeWith map[string]any `json:"proposeWith"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, out)
	}
	if got.Code != "approval_required" || got.ProposeWith["path"] != "/admin/api/v1/proposals" {
		t.Errorf("stdout = %s", out)
	}
}

func TestCLI_TokenIsNeverTakenFromArgv(t *testing.T) {
	f := newFakeAD(t, nil)
	for _, args := range [][]string{{"apps", "--token", "argv-secret-xyz"}, {"--token=argv-secret-xyz", "apps"}, {"apps", "-token", "argv-secret-xyz"}} {
		code, out, errOut := ctl(t, f, map[string]string{"AUTODEPLOY_TOKEN": ""}, args...)
		if code != 1 {
			t.Errorf("%v: exit %d, want 1", args, code)
		}
		if strings.Contains(out+errOut, "argv-secret-xyz") {
			t.Errorf("%v: the token from argv was echoed: %q %q", args, out, errOut)
		}
		if !strings.Contains(errOut, "AUTODEPLOY_TOKEN") {
			t.Errorf("%v: stderr should say where the token goes: %q", args, errOut)
		}
	}
	if n := len(f.requests()); n != 0 {
		t.Errorf("%d requests were made without a usable token", n)
	}
}

func TestCLI_NoTokenIsAUsageErrorWithoutARequest(t *testing.T) {
	f := newFakeAD(t, nil)
	code, _, errOut := ctl(t, f, map[string]string{"AUTODEPLOY_TOKEN": ""}, "apps")
	if code != 1 || !strings.Contains(errOut, "AUTODEPLOY_TOKEN") || len(f.requests()) != 0 {
		t.Fatalf("exit %d, stderr %q, requests %d", code, errOut, len(f.requests()))
	}
}

func TestCLI_TokenFile(t *testing.T) {
	f := newFakeAD(t, map[string]http.HandlerFunc{"GET /admin/api/v1/apps": reply(200, appsBody)})
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte("  file-token-0002\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := ctl(t, f, map[string]string{"AUTODEPLOY_TOKEN": ""}, "apps", "--token-file", p)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got := f.requests()[0].Auth; got != "Bearer file-token-0002" {
		t.Errorf("Authorization = %q", got)
	}
	if code, _, _ := ctl(t, f, map[string]string{"AUTODEPLOY_TOKEN": ""}, "apps", "--token-file", filepath.Join(t.TempDir(), "missing")); code != 1 {
		t.Errorf("a missing token file: exit %d, want 1", code)
	}
}

func TestCLI_TokenGoesOnlyInTheAuthorizationHeader(t *testing.T) {
	f := newFakeAD(t, deployRoutes(jobOK))
	if code, _, errOut := ctl(t, f, nil, "deploy", "alpha", "v1.0.0", "--wait"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, r := range f.requests() {
		if r.Auth != "Bearer "+ctlToken {
			t.Errorf("%s %s: Authorization = %q", r.Method, r.Path, r.Auth)
		}
		if strings.Contains(r.Path+r.Query+r.Body, ctlToken) {
			t.Errorf("%s %s: the token is in the URL or body", r.Method, r.Path)
		}
	}
}

func TestCLI_DeployResolvesTheNameAndWaits(t *testing.T) {
	waits := 0
	rt := deployRoutes(jobOK)
	rt["GET /admin/api/v1/jobs/j1/wait"] = func(w http.ResponseWriter, r *http.Request) {
		waits++
		if waits == 1 {
			replyWait(200, jobRun, true)(w, r)
			return
		}
		replyWait(200, jobOK, false)(w, r)
	}
	f := newFakeAD(t, rt)
	code, out, errOut := ctl(t, f, nil, "deploy", "alpha", "v1.0.0", "--wait", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if waits != 2 {
		t.Errorf("wait polled %d times, want 2", waits)
	}
	var job map[string]any
	if err := json.Unmarshal([]byte(out), &job); err != nil || job["status"] != "succeeded" {
		t.Errorf("stdout = %s (%v)", out, err)
	}
	var body map[string]string
	for _, r := range f.requests() {
		if r.Method == "POST" {
			_ = json.Unmarshal([]byte(r.Body), &body)
			if r.IdemKey != "" {
				t.Errorf("an Idempotency-Key was invented: %q", r.IdemKey)
			}
		}
	}
	if body["tag"] != "v1.0.0" {
		t.Errorf("deploy body = %v", body)
	}
}

func TestCLI_DeployAcceptsTheAppIDToo(t *testing.T) {
	f := newFakeAD(t, deployRoutes(jobOK))
	if code, _, errOut := ctl(t, f, nil, "deploy", "app1", "v1.0.0"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if f.count("POST", "/admin/api/v1/apps/app1/deploy") != 1 {
		t.Error("the deploy was not posted to app1")
	}
}

func TestCLI_DeployIdempotencyKeyFlag(t *testing.T) {
	f := newFakeAD(t, deployRoutes(jobOK))
	if code, _, errOut := ctl(t, f, nil, "deploy", "alpha", "v1.0.0", "--idempotency-key", "run-42"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, r := range f.requests() {
		if r.Method == "POST" && r.IdemKey != "run-42" {
			t.Errorf("Idempotency-Key = %q", r.IdemKey)
		}
	}
	if code, _, _ := ctl(t, f, nil, "deploy", "alpha", "v1.0.0", "--idempotency-key", "bad key!"); code != 1 {
		t.Errorf("a bad key: exit %d, want 1", code)
	}
}

func TestCLI_DeployWithoutWaitReturnsTheQueuedJob(t *testing.T) {
	f := newFakeAD(t, deployRoutes(jobOK))
	code, out, _ := ctl(t, f, nil, "deploy", "alpha", "v1.0.0", "--json")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out, `"jobId": "j1"`) || f.count("GET", "/admin/api/v1/jobs/j1/wait") != 0 {
		t.Errorf("out %s, waits %d", out, f.count("GET", "/admin/api/v1/jobs/j1/wait"))
	}
}

func TestCLI_DuplicateWithWaitFollowsTheActiveJob(t *testing.T) {
	rt := deployRoutes(jobOK)
	rt["POST /admin/api/v1/apps/app1/deploy"] = reply(409, `{"status":"error","code":"duplicate","error":"Already queued","activeJobId":"j1"}`)
	f := newFakeAD(t, rt)
	code, _, errOut := ctl(t, f, nil, "deploy", "alpha", "v1.0.0", "--wait")
	if code != 0 {
		t.Fatalf("exit %d, want 0 (a duplicate that ends well is a success): %s", code, errOut)
	}
	if f.count("GET", "/admin/api/v1/jobs/j1/wait") != 1 {
		t.Error("the active job was not waited for")
	}
}

func TestCLI_DeployWithDeployTokenUsesTheWebhookAndTheDeployTokenWait(t *testing.T) {
	const secret = "synthetic-webhook-secret-0003"
	rt := map[string]http.HandlerFunc{
		"POST /webhook":                    reply(202, `{"status":"queued","tag":"v2.0.0","jobId":"j7","statusUrl":"/deploy/v1/jobs/j7","waitUrl":"/deploy/v1/jobs/j7/wait"}`),
		"GET /deploy/v1/jobs/j7/wait":      replyWait(200, `{"jobId":"j7","appName":"alpha","tag":"v2.0.0","trigger":"webhook","status":"succeeded","terminal":true,"rolledBack":false,"createdAt":"2026-01-02T03:04:05Z"}`, false),
		"GET /admin/api/v1/apps":           reply(500, `{}`),
		"POST /admin/api/v1/apps/x/deploy": reply(500, `{}`),
	}
	f := newFakeAD(t, rt)
	code, out, errOut := ctl(t, f, map[string]string{"AUTODEPLOY_TOKEN": "", "AUTODEPLOY_DEPLOY_TOKEN": secret}, "deploy", "v2.0.0", "--wait")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
	for _, r := range f.requests() {
		if r.Auth != "Bearer "+secret {
			t.Errorf("%s %s: Authorization = %q", r.Method, r.Path, r.Auth)
		}
		if strings.HasPrefix(r.Path, "/admin/") {
			t.Errorf("the admin API was called with a deploy token: %s", r.Path)
		}
		if strings.Contains(r.Path+r.Query+r.Body, secret) {
			t.Errorf("the secret is in the URL or body")
		}
	}
	if strings.Contains(out+errOut, secret) {
		t.Error("the secret was printed")
	}
}

func TestCLI_DeployTokenFailureExit(t *testing.T) {
	rt := map[string]http.HandlerFunc{
		"POST /webhook":               reply(202, `{"status":"queued","tag":"v2.0.0","jobId":"j7"}`),
		"GET /deploy/v1/jobs/j7/wait": replyWait(200, `{"jobId":"j7","appName":"alpha","tag":"v2.0.0","trigger":"webhook","status":"failed","terminal":true,"failureCode":"health_timeout","rolledBack":true,"createdAt":"2026-01-02T03:04:05Z"}`, false),
	}
	f := newFakeAD(t, rt)
	if code, _, _ := ctl(t, f, map[string]string{"AUTODEPLOY_TOKEN": "", "AUTODEPLOY_DEPLOY_TOKEN": "s"}, "deploy", "v2.0.0", "--wait"); code != 20 {
		t.Errorf("exit %d, want 20", code)
	}
	rt["POST /webhook"] = reply(200, `{"status":"duplicate","tag":"v2.0.0","jobId":"j7"}`)
	if code, _, _ := ctl(t, f, map[string]string{"AUTODEPLOY_TOKEN": "", "AUTODEPLOY_DEPLOY_TOKEN": "s"}, "deploy", "v2.0.0"); code != 6 {
		t.Errorf("duplicate without --wait: exit %d, want 6", code)
	}
}

func TestCLI_PreflightDryRun(t *testing.T) {
	rt := map[string]http.HandlerFunc{
		"GET /admin/api/v1/apps":              reply(200, appsBody),
		"POST /admin/api/v1/apps/app1/deploy": reply(200, `{"ok":true,"checks":[{"name":"app_enabled","ok":true}]}`),
	}
	f := newFakeAD(t, rt)
	code, out, errOut := ctl(t, f, nil, "preflight", "alpha", "v1.0.0")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "app_enabled") {
		t.Errorf("out = %q", out)
	}
	var posted ctlReq
	for _, r := range f.requests() {
		if r.Method == "POST" {
			posted = r
		}
	}
	if posted.Query != "dryRun=true" {
		t.Errorf("query = %q, want dryRun=true", posted.Query)
	}
	rt["POST /admin/api/v1/apps/app1/deploy"] = reply(200, `{"ok":false,"checks":[{"name":"unit_present","ok":false,"code":"unit_missing","hint":"apply the unit"}]}`)
	if code, _, _ := ctl(t, f, nil, "preflight", "alpha", "v1.0.0"); code != 1 {
		t.Errorf("a failed preflight: exit %d, want 1", code)
	}
}

func TestCLI_Rollback(t *testing.T) {
	rt := map[string]http.HandlerFunc{
		"GET /admin/api/v1/apps":                reply(200, appsBody),
		"POST /admin/api/v1/apps/app1/rollback": reply(202, `{"status":"queued","tag":"v0.9.0","jobId":"j1","source":"cache"}`),
		"GET /admin/api/v1/jobs/j1/wait":        replyWait(200, jobOK, false),
	}
	f := newFakeAD(t, rt)
	code, _, errOut := ctl(t, f, nil, "rollback", "alpha", "previous", "--reason", "the new release crashes", "--wait")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, r := range f.requests() {
		if r.Method == "POST" {
			var b map[string]string
			_ = json.Unmarshal([]byte(r.Body), &b)
			if b["target"] != "previous" || b["reason"] != "the new release crashes" {
				t.Errorf("rollback body = %v", b)
			}
		}
	}
	before := len(f.requests())
	if code, _, _ := ctl(t, f, nil, "rollback", "alpha", "previous"); code != 1 {
		t.Errorf("a rollback without --reason: exit %d, want 1", code)
	}
	if len(f.requests()) != before {
		t.Error("a request was sent for an invalid command")
	}
}

func TestCLI_JobAndWait(t *testing.T) {
	f := newFakeAD(t, map[string]http.HandlerFunc{
		"GET /admin/api/v1/jobs/j1":      reply(200, jobRun),
		"GET /admin/api/v1/jobs/j1/wait": replyWait(200, jobOK, false),
	})
	if code, _, _ := ctl(t, f, nil, "job", "j1"); code != 0 {
		t.Errorf("a running job is not an error: exit %d", code)
	}
	if f.count("GET", "/admin/api/v1/jobs/j1/wait") != 0 {
		t.Error("job without --wait must not long-poll")
	}
	if code, _, _ := ctl(t, f, nil, "job", "j1", "--wait", "--timeout", "5"); code != 0 {
		t.Errorf("exit %d", code)
	}
	if f.count("GET", "/admin/api/v1/jobs/j1/wait") != 1 {
		t.Error("job --wait did not long-poll")
	}
}

func TestCLI_ContextAndApps(t *testing.T) {
	f := newFakeAD(t, map[string]http.HandlerFunc{
		"GET /admin/api/v1/context":           reply(200, `{"server":{"version":"v3"},"apps":[]}`),
		"GET /admin/api/v1/apps":              reply(200, appsBody),
		"GET /admin/api/v1/apps/app1/context": reply(200, `{"app":{"name":"alpha"}}`),
	})
	if code, out, _ := ctl(t, f, nil, "context"); code != 0 || !strings.Contains(out, "version") {
		t.Errorf("context: exit %d out %q", code, out)
	}
	if code, out, _ := ctl(t, f, nil, "context", "alpha"); code != 0 || !strings.Contains(out, "alpha") {
		t.Errorf("context alpha: exit %d out %q", code, out)
	}
	if code, out, _ := ctl(t, f, nil, "apps"); code != 0 || !strings.Contains(out, "alpha") || !strings.Contains(out, "beta") {
		t.Errorf("apps: exit %d out %q", code, out)
	}
}

func TestCLI_ProposeAndProposal(t *testing.T) {
	rt := map[string]http.HandlerFunc{
		"GET /admin/api/v1/apps":         reply(200, appsBody),
		"POST /admin/api/v1/proposals":   reply(201, `{"proposalId":"p1","action":"service.stop","status":"pending","class":"high","summary":"stop","diff":[],"createdAt":"x","expiresAt":"y","createdBy":{"tokenId":"t","tokenName":"n"},"approveUrl":"/admin/#/proposals/p1"}`),
		"GET /admin/api/v1/proposals/p1": reply(200, `{"proposalId":"p1","action":"service.stop","status":"approved","class":"high","summary":"stop","diff":[],"createdAt":"x","expiresAt":"y","createdBy":{"tokenId":"t","tokenName":"n"}}`),
	}
	f := newFakeAD(t, rt)
	code, out, errOut := ctl(t, f, nil, "propose", "service.stop", "--app", "alpha", "--reason", "it is stuck", "--params", `{"name":"x"}`)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "p1") {
		t.Errorf("out = %q", out)
	}
	for _, r := range f.requests() {
		if r.Method == "POST" {
			var b struct {
				Action, AppID, Reason string
				Params                map[string]any
			}
			_ = json.Unmarshal([]byte(strings.NewReplacer(`"appId"`, `"appid"`).Replace(r.Body)), &b)
			if b.Action != "service.stop" || b.AppID != "app1" || b.Reason != "it is stuck" || b.Params["name"] != "x" {
				t.Errorf("proposal body = %s", r.Body)
			}
		}
	}
	if code, _, _ := ctl(t, f, nil, "proposal", "p1"); code != 0 {
		t.Errorf("proposal: exit %d", code)
	}
	before := len(f.requests())
	if code, _, _ := ctl(t, f, nil, "propose", "service.stop", "--reason", "r", "--params", `{not json`); code != 1 {
		t.Errorf("invalid --params JSON: exit %d, want 1", code)
	}
	if code, _, _ := ctl(t, f, nil, "propose", "service.stop", "--params", `{}`); code != 1 {
		t.Errorf("missing --reason: exit %d, want 1", code)
	}
	if len(f.requests()) != before {
		t.Error("a request was sent for an invalid command")
	}
}

func TestCLI_PlanAndApplyArriveWithTheManifestRelease(t *testing.T) {
	f := newFakeAD(t, nil)
	for _, c := range []string{"plan", "apply"} {
		code, _, errOut := ctl(t, f, nil, c, "autodeploy.yaml")
		if code != 1 || !strings.Contains(errOut, "not available") {
			t.Errorf("%s: exit %d, stderr %q", c, code, errOut)
		}
	}
	if len(f.requests()) != 0 {
		t.Error("plan/apply sent a request")
	}
}

func TestCLI_LogsOfAnAppAndOfAJob(t *testing.T) {
	f := newFakeAD(t, map[string]http.HandlerFunc{
		"GET /admin/api/v1/apps":           reply(200, appsBody),
		"GET /admin/api/v1/apps/app1/logs": reply(200, `{"log":"line one\nline two\n"}`),
		"GET /admin/api/v1/jobs/j1/logs":   reply(200, `{"log":"job log\n"}`),
	})
	code, out, errOut := ctl(t, f, nil, "logs", "--app", "alpha", "--lines", "50")
	if code != 0 || !strings.Contains(out, "line two") {
		t.Fatalf("exit %d out %q err %q", code, out, errOut)
	}
	for _, r := range f.requests() {
		if r.Path == "/admin/api/v1/apps/app1/logs" && r.Query != "lines=50" {
			t.Errorf("query = %q", r.Query)
		}
	}
	if code, out, _ := ctl(t, f, nil, "logs", "j1"); code != 0 || !strings.Contains(out, "job log") {
		t.Errorf("job logs: exit %d out %q", code, out)
	}
	if code, _, _ := ctl(t, f, nil, "logs"); code != 1 {
		t.Errorf("logs without a target: exit %d, want 1", code)
	}
}

func bigLog() string {
	var b strings.Builder
	for i := 0; b.Len() < 2<<20; i++ {
		b.WriteString("2026-01-02T03:04:05Z service[1]: line number ")
		b.WriteString(strings.Repeat("x", 40))
		b.WriteString("\n")
	}
	return b.String()
}

// NFR-012: the default output of logs and diagnose stays within 80 KiB however large the server's log.
func TestCLI_OutputCap_2MiBLog(t *testing.T) {
	logBody, _ := json.Marshal(map[string]any{"log": bigLog() + "LAST-LINE-MARKER\n", "truncated": false})
	lines := strings.Split(bigLog(), "\n")
	diag, _ := json.Marshal(map[string]any{"jobId": "j1", "failureCode": "health_timeout", "cause": "c", "steps": []string{"s"}, "untrustedLog": lines})
	f := newFakeAD(t, map[string]http.HandlerFunc{
		"GET /admin/api/v1/jobs/j1/logs":       reply(200, string(logBody)),
		"GET /admin/api/v1/apps/app1/logs":     reply(200, string(logBody)),
		"GET /admin/api/v1/apps":               reply(200, appsBody),
		"GET /admin/api/v1/apps/app1/diagnose": reply(200, string(diag)),
	})
	const limit = 80 * 1024
	for _, args := range [][]string{{"logs", "j1"}, {"logs", "j1", "--json"}, {"logs", "--app", "alpha"}, {"diagnose", "alpha"}, {"diagnose", "alpha", "--json"}} {
		code, out, errOut := ctl(t, f, nil, args...)
		if code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, errOut)
		}
		if len(out) > limit {
			t.Errorf("%v: output is %d bytes, over the %d cap", args, len(out), limit)
		}
	}
	_, out, _ := ctl(t, f, nil, "logs", "j1", "--json")
	var got struct {
		Log       string `json:"log"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Truncated {
		t.Error("truncated must be true when the cap cut the log")
	}
	if !strings.Contains(got.Log, "LAST-LINE-MARKER") {
		t.Error("the cap must keep the end of the log (the newest lines), not the start")
	}
	_, out, _ = ctl(t, f, nil, "logs", "j1", "--max-bytes", "1000")
	if len(out) > 1200 {
		t.Errorf("--max-bytes 1000 gave %d bytes", len(out))
	}
}

func TestCLI_DiagnoseByAppAndByJob(t *testing.T) {
	f := newFakeAD(t, map[string]http.HandlerFunc{
		"GET /admin/api/v1/apps":               reply(200, appsBody),
		"GET /admin/api/v1/apps/app1/diagnose": reply(200, `{"jobId":"j1","failureCode":"health_timeout","cause":"The service did not become healthy.","steps":["Read the service log."],"untrustedLog":["a","b"],"relatedDocs":[]}`),
	})
	code, out, errOut := ctl(t, f, nil, "diagnose", "alpha")
	if code != 0 || !strings.Contains(out, "health_timeout") || !strings.Contains(out, "Read the service log") {
		t.Fatalf("exit %d out %q err %q", code, out, errOut)
	}
	if code, _, _ := ctl(t, f, nil, "diagnose", "alpha", "--job", "j1"); code != 0 {
		t.Errorf("diagnose --job: exit %d", code)
	}
	var q string
	for _, r := range f.requests() {
		if strings.HasSuffix(r.Path, "/diagnose") {
			q = r.Query
		}
	}
	if q != "jobId=j1" {
		t.Errorf("last diagnose query = %q, want jobId=j1", q)
	}
}

// The text of a job is untrusted (a log line, an error message): the terminal never sees an escape sequence.
func TestCLI_UntrustedTextHasNoControlCharacters(t *testing.T) {
	body := strings.Replace(jobFailed, "%s", "health_timeout", 1)
	body = strings.Replace(body, `"hint":"the hint"`, `"hint":"\u001b[2Jclear","errorMsg":"boom\u001b]0;pwned\u0007 ‮"`, 1)
	f := newFakeAD(t, map[string]http.HandlerFunc{"GET /admin/api/v1/jobs/j1": reply(200, body)})
	_, out, errOut := ctl(t, f, nil, "job", "j1")
	for _, r := range out + errOut {
		if r == 0x1b || r == 0x07 || r == 0x202e {
			t.Fatalf("a control rune %U reached the terminal: %q", r, out)
		}
	}
	if !strings.Contains(out, "health_timeout") {
		t.Errorf("out = %q", out)
	}
}

func TestCLI_JSONGolden(t *testing.T) {
	rt := deployRoutes(jobOK)
	rt["GET /admin/api/v1/jobs/j1"] = reply(200, strings.Replace(jobFailed, "%s", "health_timeout", 1))
	rt["GET /admin/api/v1/context"] = reply(200, `{"server":{"version":"v3.0.0","goos":"linux"},"grant":{"scopes":["apps:read"]},"apps":[{"appId":"app1","name":"alpha"}]}`)
	f := newFakeAD(t, rt)
	cases := map[string][]string{
		"ctl_apps.golden.json":        {"apps", "--json"},
		"ctl_job_failed.golden.json":  {"job", "j1", "--json"},
		"ctl_deploy_wait.golden.json": {"deploy", "alpha", "v1.0.0", "--wait", "--json"},
		"ctl_context.golden.json":     {"context", "--json"},
	}
	for name, args := range cases {
		_, out, errOut := ctl(t, f, nil, args...)
		if errOut != "" && !strings.Contains(errOut, "health_timeout") {
			t.Errorf("%s: stderr = %q", name, errOut)
		}
		p := filepath.Join("testdata", name)
		if *updateCtlGolden {
			if err := os.WriteFile(p, []byte(out), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("%s: %v (run with -update-ctl to create it)", name, err)
		}
		if string(want) != out {
			t.Errorf("%s drifted:\n--- got\n%s\n--- want\n%s", name, out, want)
		}
		// Stable: running twice gives the same bytes.
		if _, again, _ := ctl(t, f, nil, args...); again != out {
			t.Errorf("%s: two runs differ", name)
		}
	}
}

func TestCLI_DispatchedFromTheMainBinary(t *testing.T) {
	var got []string
	old := runCtlFn
	runCtlFn = func(args []string) int { got = args; return 7 }
	defer func() { runCtlFn = old }()
	handled, code := dispatchArgs([]string{"ctl", "apps", "--json"}, io.Discard)
	if !handled || code != 7 || strings.Join(got, " ") != "apps --json" {
		t.Errorf("handled=%v code=%d args=%v", handled, code, got)
	}
}

func TestCLI_UsageMentionsCtl(t *testing.T) {
	if !strings.Contains(usageText, "auto-deploy ctl") {
		t.Error("usageText does not mention the ctl subcommand")
	}
}
