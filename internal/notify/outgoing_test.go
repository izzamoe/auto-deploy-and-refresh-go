package notify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// T101 (FR-058, R-P1): outgoing webhooks. A delivery is signed with HMAC-SHA256 over
// "<timestamp>.<body>", goes only to https (loopback http for tests), is retried with a backoff
// when the receiver is down, never follows a redirect, and its body is redacted.

const testSecret = "owh_test_secret_0123456789abcdef0123456789abcdef"

type fakeRegistry struct {
	mu      sync.Mutex
	targets []Target
	results []result
}

type result struct {
	id     string
	status int
	err    string
}

func (r *fakeRegistry) Targets(event string) ([]Target, error) { return r.targets, nil }
func (r *fakeRegistry) Result(id string, status int, errText string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.results = append(r.results, result{id, status, errText})
}
func (r *fakeRegistry) last() result {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.results) == 0 {
		return result{}
	}
	return r.results[len(r.results)-1]
}

type receiver struct {
	mu       sync.Mutex
	statuses []int // answered in turn; the last one repeats
	calls    int
	headers  []http.Header
	bodies   []string
	srv      *httptest.Server
}

func newReceiver(t *testing.T, statuses ...int) *receiver {
	t.Helper()
	r := &receiver{statuses: statuses}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		i := r.calls
		r.calls++
		r.headers = append(r.headers, req.Header.Clone())
		r.bodies = append(r.bodies, string(body))
		st := r.statuses[min(i, len(r.statuses)-1)]
		r.mu.Unlock()
		w.WriteHeader(st)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

type sleeps struct {
	mu sync.Mutex
	d  []time.Duration
}

func (s *sleeps) sleep(d time.Duration) {
	s.mu.Lock()
	s.d = append(s.d, d)
	s.mu.Unlock()
}

func newDispatcher(reg *fakeRegistry, sl *sleeps) *Dispatcher {
	return NewDispatcher(Config{Registry: reg, AllowLoopbackHTTP: true, Sleep: sl.sleep,
		Now: func() time.Time { return time.Unix(1_800_000_000, 0) }})
}

func TestOutgoing_DeliverySignsTheTimestampAndBodyWithHMACSHA256(t *testing.T) {
	rcv := newReceiver(t, 200)
	reg := &fakeRegistry{targets: []Target{{ID: "w1", URL: rcv.srv.URL, Secret: testSecret}}}
	d := newDispatcher(reg, &sleeps{})
	d.Send("deploy.finished", map[string]any{"app": "alpha", "jobId": "j1"})
	if rcv.count() != 1 {
		t.Fatalf("%d deliveries, want 1", rcv.count())
	}
	h, body := rcv.headers[0], rcv.bodies[0]
	ts := h.Get("X-AutoDeploy-Timestamp")
	if ts != strconv.FormatInt(1_800_000_000, 10) {
		t.Errorf("timestamp = %q", ts)
	}
	mac := hmac.New(sha256.New, []byte(testSecret))
	mac.Write([]byte(ts + "." + body))
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got := h.Get("X-AutoDeploy-Signature"); got != want {
		t.Errorf("signature = %q, want %q", got, want)
	}
	if h.Get("X-AutoDeploy-Event") != "deploy.finished" || h.Get("Content-Type") != "application/json" || h.Get("X-AutoDeploy-Delivery") == "" {
		t.Errorf("headers = %v", h)
	}
	var env struct {
		Event      string         `json:"event"`
		DeliveryID string         `json:"deliveryId"`
		Data       map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil || env.Event != "deploy.finished" || env.Data["jobId"] != "j1" || env.DeliveryID != h.Get("X-AutoDeploy-Delivery") {
		t.Errorf("body = %s (%v)", body, err)
	}
	if strings.Contains(body, testSecret) {
		t.Error("the body carries the signing key")
	}
	if got := reg.last(); got.status != 200 || got.err != "" {
		t.Errorf("recorded = %+v", got)
	}
}

func TestOutgoing_ASlowReceiverIsRetriedWithABackoffAndKeepsTheDeliveryID(t *testing.T) {
	rcv := newReceiver(t, 500, 503, 200)
	reg := &fakeRegistry{targets: []Target{{ID: "w1", URL: rcv.srv.URL, Secret: testSecret}}}
	sl := &sleeps{}
	newDispatcher(reg, sl).Send("deploy.finished", map[string]any{"jobId": "j1"})
	if rcv.count() != 3 {
		t.Fatalf("%d attempts, want 3 (two failures then the success)", rcv.count())
	}
	if len(sl.d) != 2 || sl.d[0] <= 0 || sl.d[1] <= sl.d[0] {
		t.Errorf("backoff = %v, want two growing waits", sl.d)
	}
	if rcv.headers[0].Get("X-AutoDeploy-Delivery") != rcv.headers[2].Get("X-AutoDeploy-Delivery") {
		t.Error("a retry changed the delivery id")
	}
	if got := reg.last(); got.status != 200 || got.err != "" {
		t.Errorf("recorded = %+v", got)
	}
}

func TestOutgoing_ItGivesUpAfterThreeRetriesAndRecordsTheFailure(t *testing.T) {
	rcv := newReceiver(t, 503)
	reg := &fakeRegistry{targets: []Target{{ID: "w1", URL: rcv.srv.URL, Secret: testSecret}}}
	sl := &sleeps{}
	newDispatcher(reg, sl).Send("deploy.finished", nil)
	if rcv.count() != 4 || len(sl.d) != 3 {
		t.Errorf("%d attempts, %d waits, want 1+3 attempts and 3 waits", rcv.count(), len(sl.d))
	}
	if got := reg.last(); got.status != 503 || got.err == "" {
		t.Errorf("recorded = %+v, want the last status and an error", got)
	}
}

func TestOutgoing_AClientErrorIsNotRetried(t *testing.T) {
	rcv := newReceiver(t, 400)
	reg := &fakeRegistry{targets: []Target{{ID: "w1", URL: rcv.srv.URL, Secret: testSecret}}}
	sl := &sleeps{}
	newDispatcher(reg, sl).Send("deploy.finished", nil)
	if rcv.count() != 1 || len(sl.d) != 0 {
		t.Errorf("%d attempts, %d waits, want one attempt", rcv.count(), len(sl.d))
	}
	if got := reg.last(); got.status != 400 || got.err == "" {
		t.Errorf("recorded = %+v", got)
	}
}

func TestOutgoing_ARedirectIsNotFollowed(t *testing.T) {
	elsewhere := newReceiver(t, 200)
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.srv.URL, http.StatusFound)
	}))
	t.Cleanup(redirecting.Close)
	reg := &fakeRegistry{targets: []Target{{ID: "w1", URL: redirecting.URL, Secret: testSecret}}}
	newDispatcher(reg, &sleeps{}).Send("deploy.finished", nil)
	if elsewhere.count() != 0 {
		t.Error("the redirect was followed: the signed body went somewhere the owner did not name")
	}
	if got := reg.last(); got.status != 302 || got.err == "" {
		t.Errorf("recorded = %+v", got)
	}
}

func TestOutgoing_TheBodyIsRedactedBeforeItIsSigned(t *testing.T) {
	rcv := newReceiver(t, 200)
	reg := &fakeRegistry{targets: []Target{{ID: "w1", URL: rcv.srv.URL, Secret: testSecret}}}
	d := NewDispatcher(Config{Registry: reg, AllowLoopbackHTTP: true, Sleep: func(time.Duration) {},
		Redact: func(s string) string { return strings.ReplaceAll(s, "hunter2-hunter2", "[redacted]") }})
	d.Send("deploy.finished", map[string]any{"error": "the app printed hunter2-hunter2", "nested": map[string]any{"list": []any{"x hunter2-hunter2"}}})
	if body := rcv.bodies[0]; strings.Contains(body, "hunter2") || !strings.Contains(body, "[redacted]") {
		t.Errorf("body = %s", body)
	}
}

func TestOutgoing_ValidateURLAcceptsOnlyHTTPSAndLoopbackHTTPInTests(t *testing.T) {
	good := []string{"https://hooks.example.test/in", "https://hooks.example.test:8443/a?b=c"}
	for _, u := range good {
		if err := ValidateURL(u, false); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	bad := []string{"", "http://hooks.example.test/in", "ftp://hooks.example.test/", "https://", "https://user:pw@hooks.example.test/", "//hooks.example.test/",
		"https://hooks.example.test/#frag", "javascript:alert(1)", "https://hooks.example.test/" + strings.Repeat("a", 2100), "https://exa mple.test/"}
	for _, u := range bad {
		if err := ValidateURL(u, false); err == nil {
			t.Errorf("%q was accepted", u)
		}
	}
	for _, u := range []string{"http://127.0.0.1:9/x", "http://localhost/x", "http://[::1]:8080/x"} {
		if err := ValidateURL(u, false); err == nil {
			t.Errorf("%s: loopback http must be refused unless the tests allow it", u)
		}
		if err := ValidateURL(u, true); err != nil {
			t.Errorf("%s with loopback allowed: %v", u, err)
		}
	}
	if err := ValidateURL("http://hooks.example.test/", true); err == nil {
		t.Error("plain http to a non-loopback host was accepted")
	}
}

func TestOutgoing_ANonHTTPSTargetIsNeverCalled(t *testing.T) {
	rcv := newReceiver(t, 200)
	reg := &fakeRegistry{targets: []Target{{ID: "w1", URL: rcv.srv.URL, Secret: testSecret}}}
	d := NewDispatcher(Config{Registry: reg, Sleep: func(time.Duration) {}}) // loopback http NOT allowed
	d.Send("deploy.finished", nil)
	if rcv.count() != 0 {
		t.Error("an http target was called")
	}
	if got := reg.last(); got.err == "" {
		t.Errorf("recorded = %+v, want an error", got)
	}
}

func TestOutgoing_EmitDoesNotBlockTheCaller(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	t.Cleanup(srv.Close)
	reg := &fakeRegistry{targets: []Target{{ID: "w1", URL: srv.URL, Secret: testSecret}}}
	d := newDispatcher(reg, &sleeps{})
	done := make(chan struct{})
	go func() { d.Emit("deploy.finished", nil); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Emit waited for the receiver")
	}
	close(release)
	d.Wait()
	if got := reg.last(); got.status != 200 {
		t.Errorf("recorded = %+v", got)
	}
}

func TestOutgoing_NoTargetsMeansNoRequest(t *testing.T) {
	reg := &fakeRegistry{}
	d := newDispatcher(reg, &sleeps{})
	d.Send("deploy.finished", nil) // must not panic or record
	if len(reg.results) != 0 {
		t.Errorf("results = %v", reg.results)
	}
}

func TestOutgoing_SignIsStableAndKeyed(t *testing.T) {
	a := Sign("k1", "100", []byte(`{"a":1}`))
	if a != Sign("k1", "100", []byte(`{"a":1}`)) || a == Sign("k2", "100", []byte(`{"a":1}`)) || a == Sign("k1", "101", []byte(`{"a":1}`)) || !strings.HasPrefix(a, "sha256=") || len(a) != len("sha256=")+64 {
		t.Errorf("Sign = %q", a)
	}
}
