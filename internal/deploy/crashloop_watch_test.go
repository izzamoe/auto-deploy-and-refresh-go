package deploy

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// T096 (FR-054, QV15): the background crash-loop watcher. It runs without any UI
// subscriber, reads NRestarts every 30 s, and tells the owner when an app's counter rises
// OUTSIDE a deploy window. It only notifies: it never restarts, stops or rolls back.

type crashloopHarness struct {
	mu       sync.Mutex
	now      time.Time
	restarts map[string]int  // service -> NRestarts
	hidden   map[string]bool // service -> systemd does not report NRestarts
	deploy   map[string]bool // appID -> a deploy job is active
	apps     map[string]string
	got      []CrashloopDetection
	w        *CrashloopWatcher
}

func newCrashloopHarness(t *testing.T) *crashloopHarness {
	t.Helper()
	h := &crashloopHarness{
		now:      time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC),
		restarts: map[string]int{"a.service": 0, "b.service": 0},
		hidden:   map[string]bool{},
		deploy:   map[string]bool{},
		apps:     map[string]string{"app-a": "a.service", "app-b": "b.service"},
	}
	h.w = NewCrashloopWatcher(CrashloopWatcherConfig{
		Units: func() map[string]string {
			h.mu.Lock()
			defer h.mu.Unlock()
			out := map[string]string{}
			for k, v := range h.apps {
				out[k] = v
			}
			return out
		},
		DeployActive: func(appID string) bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.deploy[appID]
		},
		OnDetected: func(d CrashloopDetection) {
			h.mu.Lock()
			h.got = append(h.got, d)
			h.mu.Unlock()
		},
		ReadRestarts: func(service string) (int, bool) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.hidden[service] {
				return 0, false
			}
			return h.restarts[service], true
		},
		Now: func() time.Time {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.now
		},
	})
	return h
}

func (h *crashloopHarness) set(service string, n int) {
	h.mu.Lock()
	h.restarts[service] = n
	h.mu.Unlock()
}
func (h *crashloopHarness) advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	h.mu.Unlock()
}
func (h *crashloopHarness) detections() []CrashloopDetection {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]CrashloopDetection(nil), h.got...)
}

func TestCrashloopWatch_DefaultsAre30SecondsAnd10Minutes(t *testing.T) {
	if DefaultCrashloopInterval != 30*time.Second {
		t.Errorf("interval = %v, want 30 s", DefaultCrashloopInterval)
	}
	if CrashloopNotifyWindow != 10*time.Minute {
		t.Errorf("notify window = %v, want 10 min", CrashloopNotifyWindow)
	}
}

// The first observation is the baseline, whatever the counter already is.
func TestCrashloopWatch_FirstObservationIsTheBaseline(t *testing.T) {
	h := newCrashloopHarness(t)
	h.set("a.service", 7)
	h.w.Round()
	h.w.Round()
	if got := h.detections(); len(got) != 0 {
		t.Fatalf("detections on a steady counter = %v, want none", got)
	}
}

func TestCrashloopWatch_RiseOutsideADeployNotifiesWithTheDelta(t *testing.T) {
	h := newCrashloopHarness(t)
	h.w.Round()
	h.set("a.service", 3)
	h.w.Round()
	got := h.detections()
	if len(got) != 1 {
		t.Fatalf("detections = %v, want exactly 1", got)
	}
	d := got[0]
	if d.AppID != "app-a" || d.Service != "a.service" || d.Restarts != 3 || d.Total != 3 {
		t.Errorf("detection = %+v, want app-a / a.service / +3 / total 3", d)
	}
	// the other app is untouched
	h.w.Round()
	if n := len(h.detections()); n != 1 {
		t.Errorf("a steady round after a detection added %d more", n-1)
	}
}

// Restarts that happen while a deploy runs (its own health gate and soak own that window)
// are not reported, and the counter is re-read afterwards so they never count later.
func TestCrashloopWatch_RestartsDuringADeployAreNotReportedNorCountedLater(t *testing.T) {
	h := newCrashloopHarness(t)
	h.w.Round()
	h.mu.Lock()
	h.deploy["app-a"] = true
	h.mu.Unlock()
	h.set("a.service", 3)
	h.w.Round()
	h.mu.Lock()
	h.deploy["app-a"] = false
	h.mu.Unlock()
	h.w.Round() // the deploy is over: the counter (3) becomes the baseline, no detection
	if got := h.detections(); len(got) != 0 {
		t.Fatalf("detections for restarts that happened during a deploy: %v", got)
	}
	h.set("a.service", 4)
	h.w.Round()
	if got := h.detections(); len(got) != 1 || got[0].Restarts != 1 {
		t.Fatalf("a rise after the deploy: %v, want one detection of +1", got)
	}
}

// One notification per app per 10-minute window; the next window notifies again.
func TestCrashloopWatch_OncePerTenMinuteWindow(t *testing.T) {
	h := newCrashloopHarness(t)
	h.w.Round()
	h.set("a.service", 1)
	h.w.Round() // notify
	h.advance(30 * time.Second)
	h.set("a.service", 2)
	h.w.Round() // same window
	h.advance(5 * time.Minute)
	h.set("a.service", 5)
	h.w.Round() // same window (5.5 min)
	if n := len(h.detections()); n != 1 {
		t.Fatalf("detections inside the window = %d, want 1", n)
	}
	h.advance(5 * time.Minute) // 10.5 min after the first
	h.set("a.service", 6)
	h.w.Round()
	got := h.detections()
	if len(got) != 2 {
		t.Fatalf("detections after the window = %d, want 2", len(got))
	}
	// the second one counts every restart since the last notice (1 -> 6), including the
	// ones that were held back inside the window
	if got[1].Restarts != 5 || got[1].Total != 6 {
		t.Errorf("second detection = %+v, want +5 restarts since the last notice, total 6", got[1])
	}
}

// Two apps are independent.
func TestCrashloopWatch_WindowsArePerApp(t *testing.T) {
	h := newCrashloopHarness(t)
	h.w.Round()
	h.set("a.service", 1)
	h.set("b.service", 2)
	h.w.Round()
	if got := h.detections(); len(got) != 2 {
		t.Fatalf("detections = %v, want one per app", got)
	}
}

// systemd that does not report NRestarts: nothing to compare, nothing reported, no panic.
func TestCrashloopWatch_UnreportedCounterIsSkipped(t *testing.T) {
	h := newCrashloopHarness(t)
	h.mu.Lock()
	h.hidden["a.service"] = true
	h.mu.Unlock()
	h.w.Round()
	h.w.Round()
	if got := h.detections(); len(got) != 0 {
		t.Fatalf("detections without NRestarts: %v", got)
	}
	// once it is reported the first value is a baseline again
	h.mu.Lock()
	h.hidden["a.service"] = false
	h.restarts["a.service"] = 9
	h.mu.Unlock()
	h.w.Round()
	if got := h.detections(); len(got) != 0 {
		t.Fatalf("the first reported value must be a baseline: %v", got)
	}
}

// A counter that goes down (the unit was reloaded or reset by hand) is a new baseline.
func TestCrashloopWatch_CounterResetIsANewBaseline(t *testing.T) {
	h := newCrashloopHarness(t)
	h.set("a.service", 5)
	h.w.Round()
	h.set("a.service", 0)
	h.w.Round()
	if got := h.detections(); len(got) != 0 {
		t.Fatalf("a reset counter was reported: %v", got)
	}
	h.set("a.service", 2)
	h.w.Round()
	if got := h.detections(); len(got) != 1 || got[0].Restarts != 2 {
		t.Fatalf("a rise after the reset: %v, want one detection of +2", got)
	}
}

// An app that was deleted and one that has no unit name are dropped, and a new app starts with
// a baseline instead of a false alarm.
func TestCrashloopWatch_AppsComeAndGo(t *testing.T) {
	h := newCrashloopHarness(t)
	h.w.Round()
	h.mu.Lock()
	delete(h.apps, "app-b")
	h.apps["app-c"] = "c.service"
	h.restarts["c.service"] = 12
	h.apps["app-d"] = ""
	h.mu.Unlock()
	h.w.Round()
	if got := h.detections(); len(got) != 0 {
		t.Fatalf("a new app with NRestarts 12 was reported: %v", got)
	}
}

// The watcher only observes: with the real NRestarts reader the only systemd command it
// issues is `show`; it never restarts, stops or rolls anything back.
func TestCrashloopWatch_OnlyEverReadsNeverActs(t *testing.T) {
	var mu sync.Mutex
	var cmds []string
	n := 0
	stubSystemctl(t, func(name string, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		cmds = append(cmds, name)
		if name != "show" {
			return nil, fmt.Errorf("unexpected systemctl %s", name)
		}
		n++
		return []byte(fmt.Sprintf("%d\n", n)), nil // NRestarts climbs every read
	})
	var detections int
	w := NewCrashloopWatcher(CrashloopWatcherConfig{
		Units:        func() map[string]string { return map[string]string{"app-a": "a.service"} },
		DeployActive: func(string) bool { return false },
		OnDetected:   func(CrashloopDetection) { detections++ },
	})
	for i := 0; i < 4; i++ {
		w.Round()
	}
	if detections == 0 {
		t.Fatal("a counter that climbs on every read was never reported")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, c := range cmds {
		if c != "show" {
			t.Errorf("the watcher ran systemctl %q; it may only read", c)
		}
	}
}

// The loop runs on its own clock with no subscriber and stops on Stop.
func TestCrashloopWatch_RunsWithoutAnySubscriberAndStops(t *testing.T) {
	h := newCrashloopHarness(t)
	h.w.cfg.Interval = 5 * time.Millisecond
	h.w.Start()
	h.set("a.service", 0)
	time.Sleep(30 * time.Millisecond) // a few rounds: baseline taken
	h.set("a.service", 2)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(h.detections()) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if len(h.detections()) == 0 {
		t.Fatal("the loop never reported a rising counter")
	}
	h.w.Stop()
	h.w.Stop() // idempotent
	h.advance(CrashloopNotifyWindow + time.Minute)
	h.set("a.service", 10)
	time.Sleep(40 * time.Millisecond)
	if n := len(h.detections()); n != 1 {
		t.Errorf("detections after Stop = %d, want 1 (the loop must be stopped)", n)
	}
}
