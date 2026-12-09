package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 B (FR-029a): POST /apps/{id}/deploy honours Idempotency-Key per credential: the same
// key and tag replays the first 202 (same jobId, no second job), another tag is 422.
func TestIdempotency_AdminDeployReplay(t *testing.T) {
	e := newScopedEnv(t)
	e.api.SetIdempotencyStore(store.NewIdempotencyStore(e.db))
	a := e.app(t, "alpha")
	tokA := e.token(t, []string{"deploy"}, []string{a})
	tokB := e.token(t, []string{"deploy"}, []string{a})
	post := func(bearer, key, tag string) (int, map[string]any) {
		r := ut.PerformRequest(e.h.Engine, "POST", "/admin/api/v1/apps/"+a+"/deploy",
			&ut.Body{Body: strings.NewReader(`{"tag":"` + tag + `"}`), Len: -1},
			ut.Header{Key: "Authorization", Value: bearer}, ut.Header{Key: "Content-Type", Value: "application/json"},
			ut.Header{Key: "Idempotency-Key", Value: key}).Result()
		var m map[string]any
		_ = json.Unmarshal(r.Body(), &m)
		return r.StatusCode(), m
	}
	st1, b1 := post(tokA, "agent-run-1", "v1.0.0")
	st2, b2 := post(tokA, "agent-run-1", "v1.0.0")
	if st1 != http.StatusAccepted || st2 != http.StatusAccepted || b1["jobId"] == nil || b2["jobId"] != b1["jobId"] {
		t.Fatalf("replay: %d %v then %d %v, want the same 202 and jobId", st1, b1, st2, b2)
	}
	if st, b := post(tokA, "agent-run-1", "v2.0.0"); st != http.StatusUnprocessableEntity || b["code"] != httpx.CodeIdempotencyConflict {
		t.Errorf("same key, other tag: %d %v, want 422 idempotency_conflict", st, b)
	}
	// Another credential with the same key is not a replay (it reaches the queue: duplicate).
	if st, b := post(tokB, "agent-run-1", "v1.0.0"); st != http.StatusConflict || b["code"] != httpx.CodeDuplicate {
		t.Errorf("other token, same key and tag: %d %v, want 409 duplicate from the queue", st, b)
	}
	var n int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM deploy_jobs WHERE app_id = ?`, a).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d jobs (%v), want 1", n, err)
	}
}
