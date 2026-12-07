package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 C (FR-005, FR-008, R-C5): a protocol-3 socket opened with a scoped API token of app
// A sees nothing of app B (job_status, app.upserted, service, the jobs snapshot), its
// summary is computed from app A only, and the socket closes 4401 once the token expires.
// Frame shapes do not change (events-ws.v3 schema, additionalProperties false).

// dialV3Bearer opens /admin/events/v1/ws?protocol=3 with an API token and reads the hello.
func dialV3Bearer(t *testing.T, e *mutevEnv, token string) *mutevSocket {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, "ws://"+e.addr+"/admin/events/v1/ws?protocol=3", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial ?protocol=3 with a token: %v", err)
	}
	conn.SetReadLimit(1 << 20)
	t.Cleanup(func() { _ = conn.CloseNow() })
	_, raw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("no hello (close status %d): %v", websocket.CloseStatus(err), err)
	}
	s := &mutevSocket{conn: conn, done: make(chan struct{})}
	if err := json.Unmarshal(raw, &s.Hello); err != nil || s.Hello.Type != "hello" {
		t.Fatalf("first frame = %s, want hello", raw)
	}
	s.Hello.Raw = raw
	go s.readLoop()
	return s
}

// scopedTokenFor stores a scoped token of the env's admin that expires after ttl.
func scopedTokenFor(t *testing.T, e *mutevEnv, scopes, apps []string, ttl time.Duration) string {
	t.Helper()
	tokens, err := store.NewAPITokenStore(e.db)
	mutevMust(t, err)
	full, hash, prefix, err := auth.GenerateToken()
	mutevMust(t, err)
	id, err := store.NewAPITokenID()
	mutevMust(t, err)
	exp := time.Now().Add(ttl)
	mutevMust(t, tokens.Create(&store.APIToken{ID: id, UserID: e.user.ID, Name: "agent", TokenHash: hash, Prefix: prefix,
		Kind: store.TokenKindScoped, Scopes: scopes, AppIDs: apps, ExpiresAt: &exp}))
	return full
}

func TestEventsScoped_SocketSeesOnlyItsApp(t *testing.T) {
	sch := compileEventsV3Schema(t)
	e := newMutevEnv(t)
	a := e.createApp(t, mutevAppBody("scoped-a", "Sa1vT6xK0qL4wZ8rB3nH7jD1fG5sM9aE"))
	b := e.createApp(t, mutevAppBody("scoped-b", "Sb2vT6xK0qL4wZ8rB3nH7jD1fG5sM9aE"))
	tok := scopedTokenFor(t, e, []string{auth.ScopeAppsRead}, []string{a}, time.Hour)

	s := dialV3Bearer(t, e, tok)
	ack := s.sub(t, "s1", nil, mutevTopic("summary"), mutevTopic("jobs"), mutevTopic("apps"), mutevTopic("service"))
	var ackBody struct {
		Payload struct {
			Topics []struct {
				Name  string          `json:"name"`
				State json.RawMessage `json:"state"`
			} `json:"topics"`
		} `json:"payload"`
	}
	mutevMust(t, json.Unmarshal(ack.Raw, &ackBody))
	for _, tp := range ackBody.Payload.Topics {
		if tp.Name == "summary" {
			var st struct {
				AppsTotal int `json:"appsTotal"`
			}
			_ = json.Unmarshal(tp.State, &st)
			if st.AppsTotal != 1 {
				t.Errorf("summary ack of a token of one app: appsTotal %d, want 1 (%s)", st.AppsTotal, tp.State)
			}
		}
	}

	m := s.mark()
	e.mustDo(t, "POST", "/apps/"+b+"/deploy", e.cookie, map[string]string{"tag": "v1.0.0"}, http.StatusAccepted)
	e.mustDo(t, "POST", "/apps/"+a+"/deploy", e.cookie, map[string]string{"tag": "v2.0.0"}, http.StatusAccepted)
	s.expect(t, m, "job_status of app A", func(f mutevFrame) bool { return f.Type == "job_status" && f.AppID == a })
	if s.has(m, func(f mutevFrame) bool { return f.AppID == b }, 300*time.Millisecond) {
		t.Errorf("a socket of app A received an event of app B")
	}
	for _, f := range s.snapshot() {
		var v any
		if err := json.Unmarshal(f.Raw, &v); err != nil || sch.Validate(v) != nil {
			t.Errorf("frame violates events-ws.v3.schema.json: %s", f.Raw)
		}
		if f.Type == "snapshot" {
			for _, j := range f.Payload["jobs"].([]any) {
				if j.(map[string]any)["appId"] != a {
					t.Errorf("jobs snapshot of a socket of app A lists %v", j)
				}
			}
		}
		if f.Type == "summary" && f.Payload["appsTotal"] != float64(1) {
			t.Errorf("summary event of a socket of app A counts every app: %s", f.Raw)
		}
	}
}

func TestEventsScoped_ExpiredTokenCloses4401(t *testing.T) {
	old := adminEventSessionCheckInterval
	adminEventSessionCheckInterval = 50 * time.Millisecond
	t.Cleanup(func() { adminEventSessionCheckInterval = old })
	e := newMutevEnv(t)
	a := e.createApp(t, mutevAppBody("scoped-exp", "Se3vT6xK0qL4wZ8rB3nH7jD1fG5sM9aE"))
	tok := scopedTokenFor(t, e, []string{auth.ScopeAppsRead}, []string{a}, 2*time.Second) // expires_at has second precision (LV-10)
	s := dialV3Bearer(t, e, tok)
	s.expectClose(t, 4401, "token expired")
}
