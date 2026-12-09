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

// R-C4 (FR-005): a scoped API token may only use the topic protocol 3 of the event
// socket, which filters per app. Protocol 2 (no query or ?protocol=2) has no per-client
// principal, so a scoped token is closed with 4403 before any frame; the pre-v1 path is
// refused (403) by the scope registry. A legacy_full token keeps the v1.18.0 behaviour.

// eventsTokenForTest stores an API token of the env's admin and returns its value.
func eventsTokenForTest(t *testing.T, e *mutevEnv, kind string, scopes, appIDs []string) string {
	t.Helper()
	tokens, err := store.NewAPITokenStore(e.db)
	mutevMust(t, err)
	full, hash, prefix, err := auth.GenerateToken()
	mutevMust(t, err)
	id, err := store.NewAPITokenID()
	mutevMust(t, err)
	tok := &store.APIToken{ID: id, UserID: e.user.ID, Name: "agent-" + kind, TokenHash: hash, Prefix: prefix, Kind: kind, Scopes: scopes, AppIDs: appIDs}
	if kind == store.TokenKindScoped {
		exp := time.Now().Add(time.Hour)
		tok.ExpiresAt = &exp
	}
	mutevMust(t, tokens.Create(tok))
	return full
}

// dialEventsWithToken returns the first frame type, the close status (-1 when the
// socket stayed open past the first frame) and the HTTP status of a refused upgrade.
func dialEventsWithToken(t *testing.T, e *mutevEnv, pathQuery, token string) (firstType string, closeCode websocket.StatusCode, httpStatus int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, "ws://"+e.addr+pathQuery, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		if resp != nil {
			return "", -1, resp.StatusCode
		}
		t.Fatalf("dial %s: %v", pathQuery, err)
	}
	defer func() { _ = conn.CloseNow() }()
	_, raw, err := conn.Read(ctx)
	if err != nil {
		return "", websocket.CloseStatus(err), http.StatusSwitchingProtocols
	}
	var f struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(raw, &f)
	return f.Type, -1, http.StatusSwitchingProtocols
}

func TestEventsScopedToken_Protocol2Closes4403(t *testing.T) {
	e := newMutevEnv(t)
	scoped := eventsTokenForTest(t, e, store.TokenKindScoped, []string{auth.ScopeAppsRead}, []string{"*"})
	for _, pq := range []string{"/admin/events/v1/ws", "/admin/events/v1/ws?protocol=2"} {
		if typ, code, _ := dialEventsWithToken(t, e, pq, scoped); code != 4403 {
			t.Errorf("scoped token on %s: first frame %q close %d, want close 4403 before any frame", pq, typ, code)
		}
	}
	if typ, code, _ := dialEventsWithToken(t, e, "/admin/events/v1/ws?protocol=3", scoped); typ != "hello" {
		t.Errorf("scoped token on ?protocol=3: first frame %q close %d, want hello", typ, code)
	}
	if _, _, status := dialEventsWithToken(t, e, "/admin/events/ws?protocol=3", scoped); status != http.StatusForbidden {
		t.Errorf("scoped token on the pre-v1 path: HTTP %d, want 403", status)
	}
}

func TestEventsLegacyToken_Protocol2Unchanged(t *testing.T) {
	e := newMutevEnv(t)
	legacy := eventsTokenForTest(t, e, store.TokenKindLegacyFull, nil, nil)
	for _, pq := range []string{"/admin/events/v1/ws", "/admin/events/ws"} {
		if typ, code, _ := dialEventsWithToken(t, e, pq, legacy); typ != "hello" {
			t.Errorf("legacy_full token on %s: first frame %q close %d, want the protocol-2 hello", pq, typ, code)
		}
	}
}
