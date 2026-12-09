package main

import (
	"log/slog"

	"github.com/izzamoe/auto-deploy/internal/notify"
	"github.com/izzamoe/auto-deploy/internal/redact"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// outgoingRegistry lets the dispatcher of internal/notify read the outgoing webhooks from the
// store and keep the outcome of each delivery there (003 P, FR-058).
type outgoingRegistry struct{ s *store.OutgoingWebhookStore }

func (r outgoingRegistry) Targets(event string) ([]notify.Target, error) {
	list, err := r.s.ForEvent(event)
	if err != nil {
		return nil, err
	}
	out := make([]notify.Target, 0, len(list))
	for _, w := range list {
		out = append(out, notify.Target{ID: w.ID, URL: w.URL, Secret: w.Secret})
	}
	return out, nil
}

func (r outgoingRegistry) Result(id string, status int, errText string) {
	if err := r.s.RecordResult(id, status, errText); err != nil {
		slog.Warn("outgoing webhooks: the result of a delivery was not kept", "id", id, "err", err)
	}
}

// newOutgoingDispatcher builds the dispatcher that delivers the events of the server to the
// outgoing webhooks. Its payloads are redacted with the credential patterns (a payload that
// names an app has already been through that app's redactor).
func newOutgoingDispatcher(s *store.OutgoingWebhookStore) *notify.Dispatcher {
	return notify.NewDispatcher(notify.Config{Registry: outgoingRegistry{s}, Redact: redact.Text})
}
