package main

import (
	"context"
	"log/slog"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// startCrashloopWatch runs the background crash-loop watcher (003 J, FR-054) until ctx ends.
// It needs no UI subscriber and only notifies the owner; it never rolls back.
func startCrashloopWatch(ctx context.Context, apps *store.AppStore, q *store.DeployQueue, n *ops.CrashloopNotifier) *deploy.CrashloopWatcher {
	w := newCrashloopWatcher(apps, q, n, nil)
	w.Start()
	go func() {
		<-ctx.Done()
		w.Stop()
	}()
	return w
}

// newCrashloopWatcher wires the watcher to the stores. read is the NRestarts reader (nil =
// the real systemd one); tests pass their own.
func newCrashloopWatcher(apps *store.AppStore, q *store.DeployQueue, n *ops.CrashloopNotifier, read func(service string) (int, bool)) *deploy.CrashloopWatcher {
	return deploy.NewCrashloopWatcher(deploy.CrashloopWatcherConfig{
		Units: func() map[string]string {
			list, err := apps.List()
			if err != nil {
				slog.Warn("crashloop watch: listing apps failed", "err", err)
				return nil
			}
			units := make(map[string]string, len(list))
			for _, a := range list {
				units[a.ID] = a.ServiceName
			}
			return units
		},
		// The deploy owns its window: its health gate and soak watch the restarts.
		DeployActive: q.HasRunningJob,
		ReadRestarts: read,
		OnDetected: func(d deploy.CrashloopDetection) {
			name := d.AppID
			if a, err := apps.Get(d.AppID); err == nil && a != nil {
				name = a.Name
			}
			n.Crashloop(ops.CrashloopNotice{AppID: d.AppID, AppName: name, Service: d.Service, Restarts: d.Restarts, Total: d.Total})
		},
	})
}
