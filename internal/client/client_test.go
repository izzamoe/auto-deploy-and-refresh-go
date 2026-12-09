package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 003 N (FR-051): the shared HTTP client of `auto-deploy ctl`. The token goes in the Authorization
// header only (never in the URL), error bodies are decoded into one type, response bodies are
// bounded, and a job wait is a loop over the server's long poll.

const testToken = "synthetic-ctl-token"

func TestClient_BearerHeaderAndTokenNeverInURL(t *testing.T) {
	var gotAuth, gotURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotURL = r.Header.Get("Authorization"), r.URL.String()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apps":[]}`))
	}))
	defer srv.Close()
	c, err := New(srv.URL+"/", testToken)
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := c.JSON(context.Background(), "GET", "/admin/api/v1/apps", url.Values{"lines": {"5"}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer "+testToken {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if strings.Contains(gotURL, testToken) || gotURL != "/admin/api/v1/apps?lines=5" {
		t.Errorf("request URL = %q", gotURL)
	}
	if _, ok := out["apps"]; !ok {
		t.Errorf("decoded body = %v", out)
	}
}

func TestClient_RejectsBadBaseURL(t *testing.T) {
	for _, u := range []string{"", "ftp://x", "not a url", "http://", "http://user:pass@host"} {
		if _, err := New(u, testToken); err == nil {
			t.Errorf("New(%q) accepted", u)
		}
	}
}

func TestClient_APIErrorDecode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"status":"error","code":"approval_required","error":"needs approval","hint":"propose it","requestId":"r1","activeJobId":"j9","retryable":false,"proposeWith":{"method":"POST","path":"/admin/api/v1/proposals","body":{"action":"service.stop"}}}`))
	}))
	defer srv.Close()
	c, _ := New(srv.URL, testToken)
	_, _, err := c.JSON(context.Background(), "POST", "/x", nil, map[string]string{"a": "b"}, nil)
	ae, ok := err.(*APIError)
	if !ok {
		t.Fatalf("err = %T %v, want *APIError", err, err)
	}
	if ae.Status != 403 || ae.Code != "approval_required" || ae.Message != "needs approval" || ae.Hint != "propose it" ||
		ae.RequestID != "r1" || ae.ActiveJobID != "j9" || ae.RetryAfter != 5*time.Second {
		t.Errorf("APIError = %+v", ae)
	}
	if ae.ProposeWith == nil {
		t.Error("proposeWith lost")
	}
	if strings.Contains(ae.Error(), testToken) {
		t.Error("the error text carries the token")
	}
}

func TestClient_NonJSONErrorBodyStillAnAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>bad gateway</html>"))
	}))
	defer srv.Close()
	c, _ := New(srv.URL, testToken)
	_, _, err := c.JSON(context.Background(), "GET", "/x", nil, nil, nil)
	ae, ok := err.(*APIError)
	if !ok || ae.Status != 502 || ae.Code != "" {
		t.Fatalf("err = %#v", err)
	}
	if strings.Contains(ae.Message, "<html>") {
		t.Errorf("the message echoes the raw body: %q", ae.Message)
	}
}

func TestClient_UnexpectedSuccessBodyIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>not json</html>"))
	}))
	defer srv.Close()
	c, _ := New(srv.URL, testToken)
	if _, _, err := c.JSON(context.Background(), "GET", "/x", nil, nil, nil); err == nil {
		t.Fatal("a 200 with an HTML body was accepted")
	} else if _, ok := err.(*UnexpectedResponseError); !ok {
		t.Errorf("err = %T, want *UnexpectedResponseError", err)
	}
}

func TestClient_ResponseBodyIsBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"log":"`))
		chunk := []byte(strings.Repeat("x", 1<<20))
		for i := 0; i < MaxResponseBytes/(1<<20)+2; i++ {
			_, _ = w.Write(chunk)
		}
		_, _ = w.Write([]byte(`"}`))
	}))
	defer srv.Close()
	c, _ := New(srv.URL, testToken)
	_, _, err := c.JSON(context.Background(), "GET", "/x", nil, nil, nil)
	if err == nil {
		t.Fatal("an unbounded response was read to the end")
	}
	if _, ok := err.(*UnexpectedResponseError); !ok {
		t.Errorf("err = %T %v, want *UnexpectedResponseError", err, err)
	}
}

func TestClient_TransportErrorHasNoURLUserinfoOrToken(t *testing.T) {
	c, _ := New("http://127.0.0.1:1", testToken)
	_, _, err := c.JSON(context.Background(), "GET", "/x", nil, nil, nil)
	te, ok := err.(*TransportError)
	if !ok {
		t.Fatalf("err = %T %v, want *TransportError", err, err)
	}
	if strings.Contains(te.Error(), testToken) {
		t.Error("the transport error carries the token")
	}
}

func TestClient_WaitJobLoopsUntilTerminal(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n < 3 {
			w.Header().Set("X-Wait-Timeout", "true")
			_, _ = w.Write([]byte(`{"jobId":"j1","status":"in_progress","terminal":false}`))
			return
		}
		_, _ = w.Write([]byte(`{"jobId":"j1","status":"succeeded","terminal":true}`))
	}))
	defer srv.Close()
	c, _ := New(srv.URL, testToken)
	job, timedOut, err := c.WaitJob(context.Background(), "/admin/api/v1/jobs/j1/wait", 10*time.Second, time.Millisecond)
	if err != nil || timedOut {
		t.Fatalf("err=%v timedOut=%v", err, timedOut)
	}
	if job["status"] != "succeeded" || calls.Load() != 3 {
		t.Errorf("job=%v calls=%d", job, calls.Load())
	}
}

func TestClient_WaitJobGivesUpAtTheDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Wait-Timeout", "true")
		_, _ = w.Write([]byte(`{"jobId":"j1","status":"in_progress","terminal":false}`))
	}))
	defer srv.Close()
	c, _ := New(srv.URL, testToken)
	start := time.Now()
	job, timedOut, err := c.WaitJob(context.Background(), "/w", 300*time.Millisecond, 20*time.Millisecond)
	if err != nil || !timedOut {
		t.Fatalf("err=%v timedOut=%v", err, timedOut)
	}
	if job["status"] != "in_progress" {
		t.Errorf("job = %v: the last status must come back", job)
	}
	if d := time.Since(start); d < 250*time.Millisecond || d > 3*time.Second {
		t.Errorf("waited %v, want about 300ms", d)
	}
}

func TestClient_WaitJobSendsAtMostTheRemainingTimeout(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query().Get("timeout")
		_, _ = w.Write([]byte(`{"jobId":"j1","status":"succeeded","terminal":true}`))
	}))
	defer srv.Close()
	c, _ := New(srv.URL, testToken)
	if _, _, err := c.WaitJob(context.Background(), "/w", 3*time.Second, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if got != "3" {
		t.Errorf("timeout query = %q, want 3", got)
	}
	if _, _, err := c.WaitJob(context.Background(), "/w", 900*time.Second, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if got != "60" {
		t.Errorf("timeout query = %q, want the 60 s ceiling per poll", got)
	}
}

func TestClient_WaitJobStopsOnAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"status":"error","code":"not_found","error":"Job not found"}`))
	}))
	defer srv.Close()
	c, _ := New(srv.URL, testToken)
	_, _, err := c.WaitJob(context.Background(), "/w", 5*time.Second, time.Millisecond)
	if ae, ok := err.(*APIError); !ok || ae.Code != "not_found" {
		t.Fatalf("err = %#v", err)
	}
}

func TestStripControl(t *testing.T) {
	in := "ok\x1b[31mred\x1b[0m\r\nline2\ttab\x00nul‮RTL\x7f"
	got := StripControl(in)
	for _, r := range got {
		if r != '\n' && r != '\t' && (r < 0x20 || r == 0x7f || r == 0x202e) {
			t.Errorf("control rune %U survived in %q", r, got)
		}
	}
	if !strings.Contains(got, "ok") || !strings.Contains(got, "line2") {
		t.Errorf("text lost: %q", got)
	}
}

// The exit code table of contracts/failure-codes.md §3.
func TestExitCodes_FailureCodes(t *testing.T) {
	want := map[string]int{
		"artifact_not_found": 10, "github_auth": 10, "download_failed": 10, "artifact_too_large": 10, "artifact_empty": 10,
		"artifact_invalid_elf": 10, "artifact_arch_mismatch": 10, "artifact_digest_mismatch": 10, "artifact_digest_missing": 10,
		"app_invalid":    10,
		"install_failed": 21, "unit_missing": 21, "unit_write_failed": 21, "restart_failed": 21,
		"health_timeout": 20, "health_crashloop": 20, "health_url_failed": 20,
		"rollback_failed": 30, "rollback_unavailable": 30, "rollback_unhealthy": 30,
		"canceled": 40, "interrupted": 40, "process_crashed": 40, "superseded": 40, "app_disabled": 40,
		"internal_error": 50, "unknown_legacy": 50,
	}
	for code, exit := range want {
		got := ExitForJob(Obj{"status": "failed", "terminal": true, "failureCode": code})
		if got != exit {
			t.Errorf("failureCode %s -> exit %d, want %d", code, got, exit)
		}
	}
	if got := ExitForJob(Obj{"status": "succeeded", "terminal": true}); got != 0 {
		t.Errorf("succeeded -> %d", got)
	}
	if got := ExitForJob(Obj{"status": "canceled", "terminal": true}); got != 40 {
		t.Errorf("canceled -> %d", got)
	}
	if got := ExitForJob(Obj{"status": "failed", "terminal": true}); got != 50 {
		t.Errorf("failed without a code -> %d, want 50", got)
	}
	if got := ExitForJob(Obj{"status": "failed", "terminal": true, "failureCode": "something_new"}); got != 50 {
		t.Errorf("unknown code -> %d, want 50", got)
	}
}

func TestExitCodes_APIErrors(t *testing.T) {
	cases := []struct {
		e    APIError
		want int
	}{
		{APIError{Status: 400, Code: "validation_failed"}, 1},
		{APIError{Status: 400, Code: "invalid_tag"}, 1},
		{APIError{Status: 400, Code: "manifest_invalid"}, 1},
		{APIError{Status: 400, Code: "secret_in_manifest"}, 1},
		{APIError{Status: 400, Code: "rollback_target_invalid"}, 1},
		{APIError{Status: 400, Code: "staging_not_passed"}, 1},
		{APIError{Status: 401, Code: "unauthorized"}, 2},
		{APIError{Status: 401, Code: "token_expired"}, 2},
		{APIError{Status: 403, Code: "insufficient_scope"}, 3},
		{APIError{Status: 403, Code: "forbidden"}, 3},
		{APIError{Status: 403, Code: "reauth_required"}, 3},
		{APIError{Status: 403, Code: "approval_required"}, 4},
		{APIError{Status: 404, Code: "not_found"}, 5},
		{APIError{Status: 409, Code: "duplicate"}, 6},
		{APIError{Status: 409, Code: "idempotency_conflict"}, 6},
		{APIError{Status: 422, Code: "idempotency_conflict"}, 6},
		{APIError{Status: 409, Code: "unit_unmanaged"}, 6},
		{APIError{Status: 409, Code: "staging_not_passed"}, 6},
		{APIError{Status: 409, Code: "proposal_stale"}, 6},
		{APIError{Status: 410, Code: "proposal_expired"}, 6},
		{APIError{Status: 429, Code: "rate_limited"}, 7},
		{APIError{Status: 503, Code: "queue_full"}, 7},
		{APIError{Status: 500, Code: "internal_error"}, 50},
		{APIError{Status: 502}, 50},
		{APIError{Status: 401}, 2},
		{APIError{Status: 403}, 3},
		{APIError{Status: 404}, 5},
		{APIError{Status: 409}, 6},
		{APIError{Status: 429}, 7},
	}
	for _, c := range cases {
		e := c.e
		if got := ExitForAPIError(&e); got != c.want {
			t.Errorf("%d %s -> exit %d, want %d", e.Status, e.Code, got, c.want)
		}
	}
}
