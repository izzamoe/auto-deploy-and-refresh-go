package httpx

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"regexp"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 B (FR-029a, R-B3): Idempotency-Key for the endpoints that create jobs.

// IdempotencyHeader is the request header; IdempotentReplayHeader marks a replayed answer.
const (
	IdempotencyHeader      = "Idempotency-Key"
	IdempotentReplayHeader = "Idempotent-Replayed"
)

var idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// IdempotencyStore is what RunIdempotent needs (*store.IdempotencyStore).
type IdempotencyStore interface {
	Begin(scope, key, route, requestSHA string) (store.IdempotencyRecord, error)
	Complete(scope, key string, status int, response []byte) error
	Abandon(scope, key string) error
}

// IdempotencyKey reads the header: "" when absent; ok is false for a malformed key
// (1..128 characters of [A-Za-z0-9._:-]).
func IdempotencyKey(c *app.RequestContext) (key string, ok bool) {
	key = string(c.GetHeader(IdempotencyHeader))
	if key == "" {
		return "", true
	}
	return key, idempotencyKeyPattern.MatchString(key)
}

// RequestFingerprint is the hash that tells "the same request" (the raw body).
func RequestFingerprint(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// RunIdempotent runs the handler body run once per (scope, key): a finished earlier
// request with the same route and body is answered again from the store, the same key
// with another request is 422 idempotency_conflict, a key whose first request is still
// running is 409 idempotency_conflict (retryable). fail writes an error in the
// endpoint's own error shape. A 5xx answer frees the key so the client may retry.
func RunIdempotent(c *app.RequestContext, st IdempotencyStore, scope, key, route string, fail func(status int, code, msg string, retryable bool), run func()) {
	rec, err := st.Begin(scope, key, route, RequestFingerprint(c.Request.Body()))
	if err != nil {
		slog.Error("idempotency: reserve failed", "err", err, "request_id", FromContext(c))
		fail(500, CodeInternalError, "internal error", true)
		return
	}
	switch rec.State {
	case store.IdemReplay:
		c.Response.Header.Set(IdempotentReplayHeader, "true")
		c.Data(rec.StatusCode, "application/json; charset=utf-8", rec.Response)
		return
	case store.IdemInFlight:
		fail(409, CodeIdempotencyConflict, "a request with this Idempotency-Key is still being processed; retry", true)
		return
	case store.IdemConflict:
		fail(422, CodeIdempotencyConflict, "this Idempotency-Key was already used for a different request", false)
		return
	}
	run()
	status := c.Response.StatusCode()
	if status >= 500 {
		if err := st.Abandon(scope, key); err != nil {
			slog.Error("idempotency: free key failed", "err", err, "request_id", FromContext(c))
		}
		return
	}
	if err := st.Complete(scope, key, status, append([]byte(nil), c.Response.Body()...)); err != nil {
		slog.Error("idempotency: store answer failed", "err", err, "request_id", FromContext(c))
	}
}
