package auth

import (
	"context"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/izzamoe/auto-deploy/internal/httpx"
)

// FR-066 (NC-09): the failed-auth block of an IP must not lock out a VALID token from
// the same IP (behind a proxy without TRUSTED_PROXY_CIDRS every client shares one IP);
// only failures are counted and an invalid token from a blocked IP stays 429.
func TestTokenRateLimit_ValidTokenNotBlocked(t *testing.T) {
	e := newTestEnv(t, false)
	h := server.New(server.WithDisablePrintRoute(true))
	h.Use(httpx.RequestID())
	mw := Middleware(MiddlewareConfig{
		Sessions:     e.mgr,
		Tokens:       e.be,
		TokenLimiter: NewWindow(10, time.Minute, e.clk.Now),
		ClientIP:     NewClientIPResolver(nil),
		Now:          e.clk.Now,
	})
	h.GET("/admin/api/v1/apps", mw, func(ctx context.Context, c *app.RequestContext) { c.Status(200) })
	good, _ := e.be.addToken(t)
	call := func(token string) int {
		return ut.PerformRequest(h.Engine, "GET", "/admin/api/v1/apps", nil, ut.Header{Key: "Authorization", Value: "Bearer " + token}).Result().StatusCode()
	}
	bad := TokenPrefix + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	for i := 0; i < 10; i++ {
		if got := call(bad); got != 401 {
			t.Fatalf("failure %d: status %d, want 401", i+1, got)
		}
	}
	if got := call(bad); got != 429 {
		t.Fatalf("11th failure from the blocked IP: %d, want 429", got)
	}
	if got := call(good); got != 200 {
		t.Fatalf("valid token from the blocked IP: %d, want 200 (FR-066)", got)
	}
	if got := call(bad); got != 429 {
		t.Fatalf("invalid token after a valid one: %d, want 429 (the block stays)", got)
	}
}
