package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"
)

// Outgoing webhooks (003 P, FR-058, data-model §1.12): the owner names an https URL that is told,
// signed with an HMAC key, when a deploy finished, a proposal was created or a crash loop was
// seen. The key is stored (it has to sign) and returned once, at creation; a list never carries it.

// The events an outgoing webhook can subscribe to.
const (
	OutgoingEventDeployFinished  = "deploy.finished"
	OutgoingEventProposalCreated = "proposal.created"
	OutgoingEventCrashloop       = "crashloop.detected"

	// MaxOutgoingWebhooks bounds how many webhooks can exist.
	MaxOutgoingWebhooks = 10

	maxOutgoingLastError       = 300
	outgoingSecretBytes        = 32
	outgoingSecretPrefix       = "owh_"
	maxOutgoingWebhookURLChars = 2048
)

// OutgoingWebhookEvents lists the events, sorted.
var OutgoingWebhookEvents = []string{OutgoingEventCrashloop, OutgoingEventDeployFinished, OutgoingEventProposalCreated}

var (
	// ErrOutgoingWebhookNotFound is returned for an unknown webhook id.
	ErrOutgoingWebhookNotFound = errors.New("outgoing webhook not found")
	// ErrInvalidOutgoingWebhook is returned for an unknown event or an empty URL.
	ErrInvalidOutgoingWebhook = errors.New("invalid outgoing webhook")
	// ErrTooManyOutgoingWebhooks is returned when MaxOutgoingWebhooks exist already.
	ErrTooManyOutgoingWebhooks = errors.New("too many outgoing webhooks")
)

// OutgoingWebhook is one row of outgoing_webhooks. Secret is set only on the value Create
// returns and on the values ForEvent returns (to sign with); List and Delete leave it empty.
type OutgoingWebhook struct {
	ID         string
	URL        string
	Secret     string
	Events     []string
	Enabled    bool
	CreatedAt  time.Time
	LastStatus int
	LastError  string
}

// OutgoingWebhookStore persists outgoing webhooks.
type OutgoingWebhookStore struct {
	db  *sql.DB
	now func() time.Time
}

// NewOutgoingWebhookStore creates the table when it is missing (migration v4 holds the
// definition) and returns the store.
func NewOutgoingWebhookStore(db *sql.DB) (*OutgoingWebhookStore, error) {
	if _, err := db.Exec(outgoingWebhooksDDL); err != nil {
		return nil, fmt.Errorf("outgoing_webhook_store: init: %w", err)
	}
	return &OutgoingWebhookStore{db: db, now: time.Now}, nil
}

// normalizeOutgoingEvents folds duplicates, sorts, and refuses an unknown event; no events means
// all of them.
func normalizeOutgoingEvents(events []string) ([]string, error) {
	if len(events) == 0 {
		return slices.Clone(OutgoingWebhookEvents), nil
	}
	out := make([]string, 0, len(events))
	for _, e := range events {
		if !slices.Contains(OutgoingWebhookEvents, e) {
			return nil, fmt.Errorf("%w: unknown event %q", ErrInvalidOutgoingWebhook, e)
		}
		if !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Create stores a webhook for url (the caller validated it) and returns it with its secret.
func (s *OutgoingWebhookStore) Create(url string, events []string, enabled bool) (*OutgoingWebhook, error) {
	if url == "" || len(url) > maxOutgoingWebhookURLChars {
		return nil, fmt.Errorf("%w: the url is empty or too long", ErrInvalidOutgoingWebhook)
	}
	evs, err := normalizeOutgoingEvents(events)
	if err != nil {
		return nil, err
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM outgoing_webhooks`).Scan(&n); err != nil {
		return nil, fmt.Errorf("outgoing_webhook_store: count: %w", err)
	}
	if n >= MaxOutgoingWebhooks {
		return nil, ErrTooManyOutgoingWebhooks
	}
	id, err := generateJobID()
	if err != nil {
		return nil, err
	}
	raw := make([]byte, outgoingSecretBytes)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("outgoing_webhook_store: secret: %w", err)
	}
	secret := outgoingSecretPrefix + hex.EncodeToString(raw)
	evJSON, err := json.Marshal(evs)
	if err != nil {
		return nil, err
	}
	created := s.now().UTC().Truncate(time.Second)
	if _, err := s.db.Exec(`INSERT INTO outgoing_webhooks (id, url, secret, events, enabled, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		id, url, secret, string(evJSON), boolInt(enabled), dbTime(created)); err != nil {
		return nil, fmt.Errorf("outgoing_webhook_store: create: %w", err)
	}
	return &OutgoingWebhook{ID: id, URL: url, Secret: secret, Events: evs, Enabled: enabled, CreatedAt: created}, nil
}

const outgoingColumns = `id, url, secret, events, enabled, created_at, last_status, last_error`

func scanOutgoing(row interface{ Scan(...any) error }, withSecret bool) (*OutgoingWebhook, error) {
	var (
		w               OutgoingWebhook
		events, created string
		enabled         int
	)
	if err := row.Scan(&w.ID, &w.URL, &w.Secret, &events, &enabled, &created, &w.LastStatus, &w.LastError); err != nil {
		return nil, err
	}
	if !withSecret {
		w.Secret = ""
	}
	if err := json.Unmarshal([]byte(events), &w.Events); err != nil {
		return nil, fmt.Errorf("outgoing_webhook_store: events of %s: %w", w.ID, err)
	}
	w.Enabled = enabled != 0
	t, err := parseDBTime(created)
	if err != nil {
		return nil, err
	}
	w.CreatedAt = t
	return &w, nil
}

// List returns every webhook, oldest first, without secrets.
func (s *OutgoingWebhookStore) List() ([]OutgoingWebhook, error) {
	return s.query(false, `SELECT `+outgoingColumns+` FROM outgoing_webhooks ORDER BY created_at, id`)
}

// ForEvent returns the enabled webhooks that subscribed to event, with the secret to sign with.
func (s *OutgoingWebhookStore) ForEvent(event string) ([]OutgoingWebhook, error) {
	all, err := s.query(true, `SELECT `+outgoingColumns+` FROM outgoing_webhooks WHERE enabled = 1 ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, w := range all {
		if slices.Contains(w.Events, event) {
			out = append(out, w)
		}
	}
	return out, nil
}

func (s *OutgoingWebhookStore) query(withSecret bool, q string, args ...any) ([]OutgoingWebhook, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("outgoing_webhook_store: list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []OutgoingWebhook
	for rows.Next() {
		w, err := scanOutgoing(rows, withSecret)
		if err != nil {
			return nil, err
		}
		out = append(out, *w)
	}
	return out, rows.Err()
}

// Get returns one webhook without its secret.
func (s *OutgoingWebhookStore) Get(id string) (*OutgoingWebhook, error) {
	w, err := scanOutgoing(s.db.QueryRow(`SELECT `+outgoingColumns+` FROM outgoing_webhooks WHERE id = ?`, id), false)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOutgoingWebhookNotFound
	}
	return w, err
}

// Delete removes the webhook and returns what it was (without the secret).
func (s *OutgoingWebhookStore) Delete(id string) (*OutgoingWebhook, error) {
	w, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	res, err := s.db.Exec(`DELETE FROM outgoing_webhooks WHERE id = ?`, id)
	if err != nil {
		return nil, fmt.Errorf("outgoing_webhook_store: delete: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrOutgoingWebhookNotFound
	}
	return w, nil
}

// RecordResult keeps the status of the last delivery (0 = none reached the receiver) and a short
// error text ("" after a success).
func (s *OutgoingWebhookStore) RecordResult(id string, status int, errText string) error {
	if r := []rune(errText); len(r) > maxOutgoingLastError {
		errText = string(r[:maxOutgoingLastError])
	}
	if _, err := s.db.Exec(`UPDATE outgoing_webhooks SET last_status = ?, last_error = ? WHERE id = ?`, status, errText, id); err != nil {
		return fmt.Errorf("outgoing_webhook_store: record result: %w", err)
	}
	return nil
}
