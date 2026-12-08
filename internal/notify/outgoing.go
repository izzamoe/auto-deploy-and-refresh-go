// Package notify sends the outgoing webhooks of 003 P (FR-058): a signed JSON POST to a URL the
// owner named, when a deploy finished, a proposal was created or a crash loop was seen.
//
// A delivery carries
//
//	X-AutoDeploy-Timestamp: <unix seconds>
//	X-AutoDeploy-Signature: sha256=<hex HMAC-SHA256 of "<timestamp>.<body>" keyed with the secret>
//	X-AutoDeploy-Event:     <event>
//	X-AutoDeploy-Delivery:  <id, the same on every retry of one delivery>
//
// so a receiver can check who sent it and refuse an old one. The body is redacted before it is
// signed. Only https is called (loopback http only when the tests allow it); a redirect is never
// followed, so the signed body goes to the URL the owner named and nowhere else; a receiver that
// is down (network error, 5xx, 429) is retried three times with a growing wait, any other answer
// ends the delivery.
package notify

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/izzamoe/auto-deploy/internal/redact"
)

// Target is one webhook a delivery goes to.
type Target struct {
	ID     string
	URL    string
	Secret string
}

// Registry is where the dispatcher finds the webhooks of an event and keeps the outcome.
type Registry interface {
	// Targets returns the enabled webhooks that subscribed to event.
	Targets(event string) ([]Target, error)
	// Result keeps the status of the last delivery (0 = no answer) and an error text ("" = ok).
	Result(id string, status int, errText string)
}

// Config is what NewDispatcher needs.
type Config struct {
	Registry Registry
	// Redact scrubs every string of the payload (nil = redact.Text).
	Redact func(string) string
	// AllowLoopbackHTTP lets a loopback http URL through (tests).
	AllowLoopbackHTTP bool
	// Client overrides the HTTP client (its redirect policy is replaced: never follow).
	Client *http.Client
	// Sleep and Now are seams for the tests.
	Sleep func(time.Duration)
	Now   func() time.Time
}

// Backoff is the wait before each of the three retries.
var Backoff = []time.Duration{2 * time.Second, 10 * time.Second, 50 * time.Second}

const (
	attemptTimeout   = 10 * time.Second
	maxURLLen        = 2048
	maxInFlight      = 16
	maxResponseBytes = 1024
)

// Dispatcher delivers events to the webhooks of a Registry.
type Dispatcher struct {
	reg      Registry
	redact   func(string) string
	loopback bool
	client   *http.Client
	sleep    func(time.Duration)
	now      func() time.Time
	sem      chan struct{}
	wg       sync.WaitGroup
}

// NewDispatcher builds a dispatcher.
func NewDispatcher(cfg Config) *Dispatcher {
	d := &Dispatcher{reg: cfg.Registry, redact: cfg.Redact, loopback: cfg.AllowLoopbackHTTP, sleep: cfg.Sleep, now: cfg.Now,
		sem: make(chan struct{}, maxInFlight)}
	if d.redact == nil {
		d.redact = redact.Text
	}
	if d.sleep == nil {
		d.sleep = time.Sleep
	}
	if d.now == nil {
		d.now = time.Now
	}
	base := http.Client{Timeout: attemptTimeout}
	if cfg.Client != nil {
		base = *cfg.Client
	}
	base.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	d.client = &base
	return d
}

// ValidateURL accepts an https URL without user info or fragment; http only for a loopback host
// and only when allowLoopbackHTTP.
func ValidateURL(raw string, allowLoopbackHTTP bool) error {
	if raw == "" || len(raw) > maxURLLen {
		return errors.New("the url is empty or longer than 2048 characters")
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return errors.New("the url contains whitespace")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return errors.New("the url is not a valid absolute url")
	}
	if u.User != nil {
		return errors.New("the url must not carry a user name or password")
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return errors.New("the url must not have a fragment")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if allowLoopbackHTTP && isLoopback(u.Hostname()) {
			return nil
		}
		return errors.New("the url must be https")
	}
	return errors.New("the url must be https")
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Sign is the signature header value for a delivery.
func Sign(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Emit delivers the event in the background and returns at once. A burst beyond the number of
// deliveries in flight is dropped (and noted on the webhook), never queued without bound.
func (d *Dispatcher) Emit(event string, data map[string]any) {
	if d == nil || d.reg == nil {
		return
	}
	targets, err := d.reg.Targets(event)
	if err != nil {
		slog.Warn("outgoing webhooks: cannot list the targets", "event", event, "err", err)
		return
	}
	for _, t := range targets {
		select {
		case d.sem <- struct{}{}:
		default:
			d.reg.Result(t.ID, 0, "dropped: too many deliveries in flight")
			continue
		}
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			defer func() { <-d.sem }()
			d.deliver(t, event, data)
		}()
	}
}

// Send delivers the event and returns when every delivery (retries included) ended.
func (d *Dispatcher) Send(event string, data map[string]any) {
	if d == nil || d.reg == nil {
		return
	}
	targets, err := d.reg.Targets(event)
	if err != nil {
		slog.Warn("outgoing webhooks: cannot list the targets", "event", event, "err", err)
		return
	}
	for _, t := range targets {
		d.deliver(t, event, data)
	}
}

// Wait returns when the deliveries started by Emit ended.
func (d *Dispatcher) Wait() {
	if d != nil {
		d.wg.Wait()
	}
}

type envelope struct {
	Event      string         `json:"event"`
	DeliveryID string         `json:"deliveryId"`
	SentAt     string         `json:"sentAt"`
	Data       map[string]any `json:"data"`
}

func (d *Dispatcher) deliver(t Target, event string, data map[string]any) {
	if err := ValidateURL(t.URL, d.loopback); err != nil {
		d.reg.Result(t.ID, 0, err.Error())
		return
	}
	id := deliveryID()
	now := d.now()
	body, err := json.Marshal(envelope{Event: event, DeliveryID: id, SentAt: now.UTC().Format(time.RFC3339), Data: d.scrub(data)})
	if err != nil {
		d.reg.Result(t.ID, 0, "the payload cannot be encoded")
		return
	}
	ts := strconv.FormatInt(now.Unix(), 10)
	sig := Sign(t.Secret, ts, body)
	var status int
	var lastErr string
	for attempt := 0; attempt <= len(Backoff); attempt++ {
		if attempt > 0 {
			d.sleep(Backoff[attempt-1])
		}
		status, lastErr = d.post(t.URL, event, id, ts, sig, body)
		if lastErr == "" {
			d.reg.Result(t.ID, status, "")
			return
		}
		if !retryable(status) {
			break
		}
	}
	d.reg.Result(t.ID, status, lastErr)
}

// retryable: no answer (0), 429 or a server error.
func retryable(status int) bool {
	return status == 0 || status == http.StatusTooManyRequests || status >= 500
}

func (d *Dispatcher) post(target, event, id, ts, sig string, body []byte) (int, string) {
	req, err := http.NewRequest(http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, "the request cannot be built"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "auto-deploy-webhook/1")
	req.Header.Set("X-AutoDeploy-Event", event)
	req.Header.Set("X-AutoDeploy-Delivery", id)
	req.Header.Set("X-AutoDeploy-Timestamp", ts)
	req.Header.Set("X-AutoDeploy-Signature", sig)
	resp, err := d.client.Do(req)
	if err != nil {
		// the error text can carry the URL (and so a token in its query): name the kind only
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return 0, "no answer: timeout"
		}
		return 0, "no answer: the receiver could not be reached"
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, ""
	}
	return resp.StatusCode, fmt.Sprintf("the receiver answered %d", resp.StatusCode)
}

func deliveryID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// scrub returns a copy of data with every string redacted.
func (d *Dispatcher) scrub(data map[string]any) map[string]any {
	if data == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(data))
	for k, v := range data {
		out[k] = d.scrubValue(v)
	}
	return out
}

func (d *Dispatcher) scrubValue(v any) any {
	switch x := v.(type) {
	case string:
		return d.redact(x)
	case map[string]any:
		return d.scrub(x)
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = d.scrubValue(x[i])
		}
		return out
	case []string:
		out := make([]string, len(x))
		for i := range x {
			out[i] = d.redact(x[i])
		}
		return out
	default:
		return v
	}
}
