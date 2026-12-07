//go:build integration

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/izzamoe/auto-deploy/internal/admin"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
	"github.com/izzamoe/auto-deploy/internal/webhook"
	_ "modernc.org/sqlite"
)

// 003 T056 (research R-A4, NC-37, NFR-005, Q16): a long-poll held for the maximum
// JOB_WAIT_MAX_HOLD (40 s) on the REAL Hertz engine, built with the same server options as
// main (read/write timeout 45 s), reaches the client whole: 200, X-Wait-Timeout: true, a
// complete JSON body, no connection reset. A wait whose job ends mid-hold returns at once.
//
//	go test -tags=integration -count=1 -run TestLongPoll_HoldUnderWriteTimeout -timeout 120s ./cmd/server/

// mainServerOptions are the server.New lines of main.go (the listen address aside); the
// test fails when main changes them, so this engine stays identical to production.
var mainServerOptions = []string{
	"server.WithHostPorts(serviceCfg.ListenAddr),",
	"server.WithReadTimeout(45*time.Second),",
	"server.WithWriteTimeout(45*time.Second),",
	"server.WithIdleTimeout(90*time.Second),",
	"server.WithKeepAliveTimeout(time.Minute),",
	"server.WithMaxRequestBodySize(16*1024*1024),",
	"server.WithMaxHeaderBytes(1<<20),",
	"server.WithMaxKeepBodySize(4*1024*1024),",
	"server.WithReadBufferSize(4*1024),",
	"server.WithKeepAlive(true),",
	"server.WithExitWaitTime(30*time.Second),",
	`server.WithNetwork("tcp"),`,
}

func productionEngine(t *testing.T, addr string) *server.Hertz {
	t.Helper()
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	start := strings.Index(body, "h := server.New(\n")
	end := strings.Index(body[start:], "\n\t)\n")
	if start < 0 || end < 0 {
		t.Fatal("main.go no longer builds the engine with `h := server.New(` … `)`; update this test")
	}
	var got []string
	for _, l := range strings.Split(body[start+len("h := server.New(\n"):start+end], "\n") {
		got = append(got, strings.TrimSpace(l))
	}
	if strings.Join(got, "\n") != strings.Join(mainServerOptions, "\n") {
		t.Fatalf("main.go server options changed; update mainServerOptions and the engine below:\n%s", strings.Join(got, "\n"))
	}
	return server.New(
		server.WithHostPorts(addr),
		server.WithReadTimeout(45*time.Second),
		server.WithWriteTimeout(45*time.Second),
		server.WithIdleTimeout(90*time.Second),
		server.WithKeepAliveTimeout(time.Minute),
		server.WithMaxRequestBodySize(16*1024*1024),
		server.WithMaxHeaderBytes(1<<20),
		server.WithMaxKeepBodySize(4*1024*1024),
		server.WithReadBufferSize(4*1024),
		server.WithKeepAlive(true),
		server.WithExitWaitTime(30*time.Second),
		server.WithNetwork("tcp"),
		server.WithDisablePrintRoute(true),
	)
}

func TestLongPoll_HoldUnderWriteTimeout(t *testing.T) {
	const hold = ops.MaxWaitMaxHold // JOB_WAIT_MAX_HOLD=40s, the largest the config accepts
	if hold != 40*time.Second {
		t.Fatalf("MaxWaitMaxHold = %v, this test proves 40 s", hold)
	}
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "longpoll.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	q, err := store.NewDeployQueue(db, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Migrate(); err != nil {
		t.Fatal(err)
	}
	apps, err := store.NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	a, err := apps.Create("lp", "synthetic-longpoll-secret", "/opt/lp/lp", "lp.service", "o/lp", "lp")
	if err != nil {
		t.Fatal(err)
	}
	held, err := q.EnqueueWithID(a.ID, "v1.0.0") // stays pending: the full hold
	if err != nil {
		t.Fatal(err)
	}
	ends, err := q.EnqueueWithID(a.ID, "v1.0.1") // ends 30 s into its wait
	if err != nil {
		t.Fatal(err)
	}
	w := ops.NewJobWaiter(q, ops.WaitOptions{MaxHold: hold})
	t.Cleanup(q.AddJobObserver(w))

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	h := productionEngine(t, addr)
	admin.SetupMiddlewareWithOptions(h, admin.SecurityHeadersConfig{})
	get, wait := webhook.JobHandlers(webhook.JobsConfig{Apps: apps, Jobs: q, Waiter: w})
	h.GET("/deploy/v1/jobs/:jobId", get)
	h.GET("/deploy/v1/jobs/:jobId/wait", wait)
	go h.Spin()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.Shutdown(ctx)
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond); err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}

	type result struct {
		status  int
		timeout string
		body    map[string]any
		raw     string
		took    time.Duration
		err     error
	}
	call := func(jobID string, out chan<- result) {
		start := time.Now()
		req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/deploy/v1/jobs/"+jobID+"/wait?timeout=600", nil)
		req.Header.Set("Authorization", "Bearer synthetic-longpoll-secret")
		resp, err := (&http.Client{Timeout: 90 * time.Second}).Do(req)
		if err != nil {
			out <- result{err: err, took: time.Since(start)}
			return
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		r := result{status: resp.StatusCode, timeout: resp.Header.Get("X-Wait-Timeout"), raw: string(raw), took: time.Since(start), err: err}
		if err == nil {
			err = json.Unmarshal(raw, &r.body)
			r.err = err
		}
		out <- r
	}
	heldC, endsC := make(chan result, 1), make(chan result, 1)
	go call(held, heldC)
	go call(ends, endsC)

	time.Sleep(30 * time.Second)
	endedAt := time.Now()
	// v1.0.1 is not first in the per-app queue; mark it running directly, then end it.
	if _, err := db.Exec(`UPDATE deploy_jobs SET status = 'in_progress' WHERE id = ?`, ends); err != nil {
		t.Fatal(err)
	}
	if _, err := q.MarkTerminal(store.TerminalUpdate{ID: ends, Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}

	r := <-endsC
	if r.err != nil || r.status != http.StatusOK || r.timeout != "false" || r.body["terminal"] != true || r.body["status"] != "succeeded" {
		t.Fatalf("wait ended mid-hold: %+v", r)
	}
	if lag := time.Since(endedAt); lag > time.Second {
		t.Errorf("wait ended mid-hold returned %v after the terminal row, want < 1 s", lag)
	}
	t.Logf("wait ended by the job after %v: status %d, X-Wait-Timeout %s", r.took.Round(time.Millisecond), r.status, r.timeout)

	r = <-heldC
	if r.err != nil {
		t.Fatalf("the 40 s hold did not reach the client whole (connection reset or timeout?): %v after %v", r.err, r.took)
	}
	if r.status != http.StatusOK || r.timeout != "true" || r.body["terminal"] != false || r.body["jobId"] != held {
		t.Fatalf("40 s hold: %d X-Wait-Timeout=%q body=%s", r.status, r.timeout, r.raw)
	}
	if r.took < hold-time.Second || r.took > hold+5*time.Second {
		t.Errorf("held %v, want about %v", r.took, hold)
	}
	t.Logf("40 s hold under the 45 s write timeout: status %d after %v, X-Wait-Timeout %s, body %d bytes", r.status, r.took.Round(time.Millisecond), r.timeout, len(r.raw))
}
