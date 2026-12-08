// Package client is the HTTP client of `auto-deploy ctl` (003 N, FR-051): one place that sends the
// Bearer token (header only, never in a URL), decodes the error body of the API into one type,
// bounds what it reads, and waits for a job with the server's long poll.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// MaxResponseBytes bounds one response body. A log of 2 MiB fits; anything larger is not read to the end.
const MaxResponseBytes = 16 << 20

// maxPollSeconds is the longest single long poll asked of the server (it may answer earlier).
const maxPollSeconds = 60

// Obj is a decoded JSON object. Numbers keep their text (json.Number) so output is byte-stable.
type Obj = map[string]any

// Client talks to one auto-deploy server with one credential.
type Client struct {
	base  *url.URL
	token string
	http  *http.Client
}

// New checks the base URL (http or https, a host, no user info) and keeps the token for the
// Authorization header. It never puts the token anywhere else.
func New(baseURL, token string) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" || u.User != nil {
		return nil, errors.New("the server URL must look like http(s)://host[:port] without credentials")
	}
	u.RawQuery, u.Fragment = "", ""
	return &Client{base: u, token: token, http: &http.Client{Timeout: 150 * time.Second}}, nil
}

// SetHTTPClient replaces the transport (tests).
func (c *Client) SetHTTPClient(h *http.Client) { c.http = h }

// Response is a raw answer.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// TransportError is a failure before an answer arrived (refused, timed out, TLS).
type TransportError struct{ Err error }

func (e *TransportError) Error() string { return "cannot reach the server: " + scrub(e.Err) }
func (e *TransportError) Unwrap() error { return e.Err }

// UnexpectedResponseError is an answer that is not what the API returns (HTML from a proxy, a body over the cap).
type UnexpectedResponseError struct {
	Status int
	Reason string
}

func (e *UnexpectedResponseError) Error() string {
	return fmt.Sprintf("unexpected response from the server (HTTP %d): %s", e.Status, e.Reason)
}

// APIError is the error body of the API.
type APIError struct {
	Status      int
	Code        string
	Message     string
	Hint        string
	RequestID   string
	ActiveJobID string
	Retryable   bool
	RetryAfter  time.Duration
	ProposeWith json.RawMessage
	Raw         []byte // the body as received (a JSON object), for --json
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	if e.Code != "" {
		return fmt.Sprintf("%s (%s, HTTP %d)", StripControl(msg), e.Code, e.Status)
	}
	return fmt.Sprintf("%s (HTTP %d)", StripControl(msg), e.Status)
}

// scrub keeps the cause of a transport error without anything that could carry a credential.
func scrub(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return StripControl(err.Error())
}

// Do sends one request. A non-2xx answer is returned as a Response, not an error; an error means
// no usable answer (transport, or a body over MaxResponseBytes).
func (c *Client) Do(ctx context.Context, method, path string, query url.Values, body any, hdr map[string]string) (*Response, error) {
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + path
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "auto-deploy-ctl")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &TransportError{Err: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return nil, &TransportError{Err: err}
	}
	if len(data) > MaxResponseBytes {
		return nil, &UnexpectedResponseError{Status: resp.StatusCode, Reason: "the body is larger than the client reads"}
	}
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: data}, nil
}

// JSON sends a request and decodes an object. Non-2xx = *APIError; a body that is not a JSON
// object = *UnexpectedResponseError.
func (c *Client) JSON(ctx context.Context, method, path string, query url.Values, body any, hdr map[string]string) (Obj, *Response, error) {
	resp, err := c.Do(ctx, method, path, query, body, hdr)
	if err != nil {
		return nil, nil, err
	}
	if resp.Status < 200 || resp.Status > 299 {
		return nil, resp, decodeAPIError(resp)
	}
	obj, ok := decodeObject(resp.Body)
	if !ok {
		return nil, resp, &UnexpectedResponseError{Status: resp.Status, Reason: "the body is not a JSON object"}
	}
	return obj, resp, nil
}

func decodeObject(b []byte) (Obj, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var obj Obj
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

func decodeAPIError(resp *Response) *APIError {
	e := &APIError{Status: resp.Status}
	if s := resp.Header.Get("Retry-After"); s != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && n >= 0 && n <= 3600 {
			e.RetryAfter = time.Duration(n) * time.Second
		}
	}
	var body struct {
		Code        string          `json:"code"`
		Error       string          `json:"error"`
		Hint        string          `json:"hint"`
		RequestID   string          `json:"requestId"`
		ActiveJobID string          `json:"activeJobId"`
		Retryable   bool            `json:"retryable"`
		ProposeWith json.RawMessage `json:"proposeWith"`
	}
	if json.Unmarshal(resp.Body, &body) != nil {
		return e // not the API's error body (a proxy page): the status says what happened
	}
	e.Code, e.Message, e.Hint, e.RequestID, e.ActiveJobID, e.Retryable = body.Code, body.Error, body.Hint, body.RequestID, body.ActiveJobID, body.Retryable
	if len(body.ProposeWith) > 0 && string(body.ProposeWith) != "null" {
		e.ProposeWith = body.ProposeWith
	}
	e.Raw = resp.Body
	return e
}

// WaitJob long-polls waitPath until the job is terminal or timeout has passed. It returns the last
// status seen and whether the deadline came first. pause is the minimum gap between two polls.
func (c *Client) WaitJob(ctx context.Context, waitPath string, timeout, pause time.Duration) (Obj, bool, error) {
	deadline := time.Now().Add(timeout)
	var last Obj
	for {
		remaining := time.Until(deadline)
		secs := int((remaining + time.Second - 1) / time.Second)
		secs = max(1, min(secs, maxPollSeconds))
		job, _, err := c.JSON(ctx, "GET", waitPath, url.Values{"timeout": {strconv.Itoa(secs)}}, nil, nil)
		if err != nil {
			return last, false, err
		}
		last = job
		if t, _ := job["terminal"].(bool); t {
			return job, false, nil
		}
		if time.Until(deadline) <= 0 {
			return job, true, nil
		}
		select {
		case <-ctx.Done():
			return last, false, ctx.Err()
		case <-time.After(min(pause, max(time.Until(deadline), 0))):
		}
	}
}

// StripControl removes what a terminal would act on from text the server does not vouch for
// (a log line, an error message): C0 and C1 controls except newline and tab, DEL, bidi overrides.
// A carriage return becomes a newline so a line cannot be overwritten in place.
func StripControl(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r == '\r':
			b.WriteByte('\n')
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
			// dropped
		case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069, r == 0x200e, r == 0x200f:
			// bidi controls: dropped
		case unicode.Is(unicode.Cf, r) && r != 0x200d:
			// other format characters: dropped
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Exit codes of contracts/failure-codes.md §3.
const (
	ExitOK          = 0
	ExitUsage       = 1
	ExitAuth        = 2
	ExitForbidden   = 3
	ExitApproval    = 4
	ExitNotFound    = 5
	ExitConflict    = 6
	ExitRetry       = 7
	ExitTimeout     = 8
	ExitJobArtifact = 10
	ExitJobHealth   = 20
	ExitJobRestart  = 21
	ExitJobRollback = 30
	ExitJobCanceled = 40
	ExitInternal    = 50
)

// ExitForAPIError maps an API error to the exit code; the machine-readable code wins over the status.
func ExitForAPIError(e *APIError) int {
	switch e.Code {
	case "approval_required":
		return ExitApproval
	case "insufficient_scope", "forbidden", "reauth_required":
		return ExitForbidden
	case "token_expired", "unauthorized", "session_expired", "session_revoked":
		return ExitAuth
	case "not_found":
		return ExitNotFound
	case "rate_limited", "queue_full":
		return ExitRetry
	case "validation_failed", "invalid_tag", "invalid_json", "manifest_invalid", "secret_in_manifest", "rollback_target_invalid":
		return ExitUsage
	case "internal_error":
		return ExitInternal
	case "duplicate", "idempotency_conflict", "unit_unmanaged":
		return ExitConflict
	}
	if strings.HasPrefix(e.Code, "proposal_") {
		return ExitConflict
	}
	switch e.Status {
	case 400, 413, 415:
		return ExitUsage
	case 401:
		return ExitAuth
	case 403:
		return ExitForbidden
	case 404:
		return ExitNotFound
	case 409, 410, 422:
		return ExitConflict
	case 429, 503:
		return ExitRetry
	}
	return ExitInternal
}

// ExitForJob maps a terminal job to the exit code (0 for a success).
func ExitForJob(job Obj) int {
	status, _ := job["status"].(string)
	code, _ := job["failureCode"].(string)
	if status == "succeeded" {
		return ExitOK
	}
	if code == "" {
		if status == "canceled" {
			return ExitJobCanceled
		}
		return ExitInternal
	}
	switch {
	case strings.HasPrefix(code, "artifact_"), code == "app_invalid", code == "github_auth", code == "download_failed":
		return ExitJobArtifact
	case strings.HasPrefix(code, "health_"):
		return ExitJobHealth
	case code == "restart_failed", code == "unit_missing", code == "unit_write_failed", code == "install_failed":
		return ExitJobRestart
	case strings.HasPrefix(code, "rollback_"):
		return ExitJobRollback
	case code == "canceled", code == "interrupted", code == "process_crashed", code == "superseded", code == "app_disabled":
		return ExitJobCanceled
	}
	return ExitInternal
}
