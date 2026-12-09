package deploy

import (
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
)

// CrashloopWatcher is the background crash-loop observer (003 J, FR-054). Unlike the
// ServiceWatcher it does not depend on a UI subscriber: it runs on its own clock (every
// DefaultCrashloopInterval) from Start until Stop, reads the NRestarts counter of every
// app's service and reports a rise that happened OUTSIDE a deploy window. A deploy owns its
// own window (the health gate and the soak watch it and roll back); the watcher never
// rolls back, restarts or stops anything: it only reads and tells the owner.
type CrashloopWatcher struct {
	cfg CrashloopWatcherConfig

	roundMu sync.Mutex // one round at a time (loop and Round)
	state   map[string]*crashloopState

	mu   sync.Mutex
	stop chan struct{} // closed by Stop; nil while not running
	done chan struct{}
}

// Defaults of the watcher (FR-054, QV15).
const (
	DefaultCrashloopInterval = 30 * time.Second
	// CrashloopNotifyWindow is the quiet time after a notice: one notice per app per window.
	CrashloopNotifyWindow = 10 * time.Minute
)

// CrashloopDetection is one notice: the app, its unit, the number of restarts since the
// last notice (or since the baseline) and the counter now.
type CrashloopDetection struct {
	AppID    string
	Service  string
	Restarts int
	Total    int
}

// CrashloopWatcherConfig wires the watcher. Zero values take the production behavior.
type CrashloopWatcherConfig struct {
	// Units returns appID -> service name of every app (an empty name = nothing to watch).
	Units func() map[string]string
	// DeployActive reports whether a deploy (any job in progress or waiting) is running for the
	// app; its restarts belong to the deploy's own health gate. nil = never.
	DeployActive func(appID string) bool
	// OnDetected receives each notice. It must not block for long.
	OnDetected func(CrashloopDetection)
	// Interval between rounds (default DefaultCrashloopInterval).
	Interval time.Duration
	// ReadRestarts returns the NRestarts counter of a unit; ok is false when systemd does not
	// report it. nil = the real systemd reader.
	ReadRestarts func(service string) (n int, ok bool)
	// Now is the clock (default time.Now).
	Now func() time.Time
}

type crashloopState struct {
	service  string
	have     bool      // a baseline exists
	last     int       // the counter at the previous round
	ref      int       // the counter at the last notice (or the baseline): the delta of a notice
	notified time.Time // time of the last notice; zero = never
	deploy   bool      // a deploy was running at the previous round: re-read the baseline after it
}

// NewCrashloopWatcher builds an idle watcher.
func NewCrashloopWatcher(cfg CrashloopWatcherConfig) *CrashloopWatcher {
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultCrashloopInterval
	}
	if cfg.ReadRestarts == nil {
		cfg.ReadRestarts = readNRestarts
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &CrashloopWatcher{cfg: cfg, state: make(map[string]*crashloopState)}
}

// Start runs the loop in its own goroutine. Starting a running watcher does nothing.
func (w *CrashloopWatcher) Start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stop != nil {
		return
	}
	stop, done := make(chan struct{}), make(chan struct{})
	w.stop, w.done = stop, done
	interval := w.cfg.Interval
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				w.Round()
			}
		}
	}()
}

// Stop ends the loop and waits for a round in progress. It is safe to call more than once.
func (w *CrashloopWatcher) Stop() {
	w.mu.Lock()
	stop, done := w.stop, w.done
	w.stop, w.done = nil, nil
	w.mu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	<-done
}

// Round makes one observation of every app.
func (w *CrashloopWatcher) Round() {
	w.roundMu.Lock()
	defer w.roundMu.Unlock()

	units := map[string]string{}
	if w.cfg.Units != nil {
		units = w.cfg.Units()
	}
	appIDs := make([]string, 0, len(units))
	for id, unit := range units {
		if strings.TrimSpace(unit) != "" {
			appIDs = append(appIDs, id)
		}
	}
	sort.Strings(appIDs)
	for id := range w.state {
		if strings.TrimSpace(units[id]) == "" {
			delete(w.state, id) // the app is gone (or has no unit any more)
		}
	}

	now := w.cfg.Now()
	var detections []CrashloopDetection
	for _, id := range appIDs {
		st := w.state[id]
		if st == nil || st.service != units[id] {
			st = &crashloopState{service: units[id]} // a new app or a renamed unit: a new baseline
			w.state[id] = st
		}
		if w.cfg.DeployActive != nil && w.cfg.DeployActive(id) {
			st.deploy = true // the deploy owns this window; re-read the counter once it is over
			continue
		}
		n, ok := w.cfg.ReadRestarts(st.service)
		if !ok {
			st.have = false // nothing to compare; the next reported value is a baseline
			continue
		}
		if !st.have || st.deploy || n < st.last {
			// First sight, the end of a deploy window, or a counter that went down (the unit
			// was reset): this value is the baseline, not a crash loop.
			st.have, st.deploy = true, false
			st.last, st.ref = n, n
			continue
		}
		rose := n > st.last
		st.last = n
		if !rose {
			continue
		}
		if !st.notified.IsZero() && now.Sub(st.notified) < CrashloopNotifyWindow {
			continue // the counter is kept in ref: the next notice counts these restarts too
		}
		detections = append(detections, CrashloopDetection{AppID: id, Service: st.service, Restarts: n - st.ref, Total: n})
		st.ref, st.notified = n, now
	}
	if w.cfg.OnDetected != nil {
		for _, d := range detections {
			slog.Warn("crash loop detected", "app", d.AppID, "service", d.Service, "restarts", d.Restarts, "total", d.Total)
			w.cfg.OnDetected(d)
		}
	}
}
