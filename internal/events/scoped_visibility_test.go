package events

import (
	"strings"
	"testing"
)

// 003 C (FR-005, R-C5, NC-05, NC-06): a socket opened with a scoped API token of app A
// receives no event of app B — live, on resume, or as a progress frame — and no global
// aggregate (the summary of every app); its own summary arrives as a per-app-set event.

func scopedToken(user string, apps ...string) Principal {
	return Principal{Kind: PrincipalToken, UserID: user, AppIDs: apps}
}

func appsOf(t *testing.T, frames [][]byte) string {
	t.Helper()
	var ids []string
	for _, f := range frames {
		ids = append(ids, decode(t, f).AppID)
	}
	return strings.Join(ids, ",")
}

func TestScopedVisibility_LiveFanOutFiltersByApp(t *testing.T) {
	b := NewBus()
	scoped := NewClient(scopedToken("u1", "A"))
	full := NewClient(Principal{Kind: PrincipalToken, UserID: "u1"}) // legacy_full / "*": AppIDs nil
	for _, c := range []*Client{scoped, full} {
		b.Register(c)
		b.Subscribe(c, sub(TopicJobs, TopicApps, TopicService), nil)
	}
	for _, topic := range []Topic{TopicJobs, TopicApps, TopicService} {
		publish(t, b, topic, "A")
		publish(t, b, topic, "B")
	}
	publish(t, b, TopicApps, "") // an event without an app is not for a restricted socket

	if got := appsOf(t, drainQueue(scoped)); got != "A,A,A" {
		t.Errorf("scoped socket of app A received events of apps %q, want A,A,A", got)
	}
	if got := appsOf(t, drainQueue(full)); got != "A,B,A,B,A,B," {
		t.Errorf("unrestricted token socket received %q, want every event", got)
	}
}

func TestScopedVisibility_ResumeReplayFiltersByApp(t *testing.T) {
	b := NewBus()
	publish(t, b, TopicJobs, "A")
	publish(t, b, TopicJobs, "B")
	publish(t, b, TopicApps, "B")
	publish(t, b, TopicApps, "A")
	c := NewClient(scopedToken("u1", "A"))
	b.Register(c)
	res := b.Subscribe(c, sub(TopicJobs, TopicApps), &Resume{Epoch: b.Epoch(), Seq: 0})
	if !res.Resumed {
		t.Fatalf("resume from seq 0 was not replayed: %+v", res)
	}
	if got := appsOf(t, res.Replay); got != "A,A" {
		t.Errorf("replay for a scoped socket of app A = %q, want A,A", got)
	}
}

func TestScopedVisibility_ProgressFiltersByApp(t *testing.T) {
	b := NewBus()
	scoped := NewClient(scopedToken("u1", "A"))
	b.Register(scoped)
	b.Subscribe(scoped, sub(TopicJobs), nil)
	b.PublishProgressForApp("jobB", "B", func() []byte { return []byte(`{"appId":"B"}`) })
	b.PublishProgressForApp("jobA", "A", func() []byte { return []byte(`{"appId":"A"}`) })
	b.PublishProgress("jobX", func() []byte { return []byte(`{"appId":""}`) }) // app unknown
	frames, _ := scoped.TakeProgress(b.now(), nil)
	if len(frames) != 1 || string(frames[0]) != `{"appId":"A"}` {
		t.Errorf("progress frames of a scoped socket of app A = %q, want only app A's", frames)
	}
}

func TestScopedVisibility_SummaryPerAppSet(t *testing.T) {
	b := NewBus()
	scoped := NewClient(scopedToken("u1", "B", "A"))
	other := NewClient(scopedToken("u1", "C"))
	sess := NewClient(session("u1"))
	for _, c := range []*Client{scoped, other, sess} {
		b.Register(c)
		b.Subscribe(c, sub(TopicSummary), nil)
	}
	// The global summary (every app) never reaches a restricted socket.
	if _, err := b.Publish(Event{Topic: TopicSummary, Type: TypeSummary, Payload: SummaryState{AppsTotal: 9}}); err != nil {
		t.Fatal(err)
	}
	// A summary computed for the app set {A, B} reaches only the sockets of that set.
	if _, err := b.Publish(Event{Topic: TopicSummary, Type: TypeSummary, AppSet: AppSetKey([]string{"A", "B"}), Payload: SummaryState{AppsTotal: 2}}); err != nil {
		t.Fatal(err)
	}
	if got := drainQueue(scoped); len(got) != 1 || !strings.Contains(string(got[0]), `"appsTotal":2`) {
		t.Errorf("scoped {A,B} socket got %q, want only its own summary", got)
	}
	if got := drainQueue(other); len(got) != 0 {
		t.Errorf("scoped {C} socket got %q, want nothing", got)
	}
	if got := drainQueue(sess); len(got) != 1 || !strings.Contains(string(got[0]), `"appsTotal":9`) {
		t.Errorf("session socket got %q, want only the global summary", got)
	}
	sets := b.RestrictedAppSets(TopicSummary)
	if len(sets) != 2 {
		t.Errorf("RestrictedAppSets(summary) = %v, want the two restricted sets", sets)
	}
}
