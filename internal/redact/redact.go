// Package redact removes secrets from text before it leaves the server (003 E: FR-016,
// FR-069, research R-E3): app logs, job logs, job error messages, Telegram messages, MCP/CLI
// output and audit parameters. It is best effort by design (an app can print a secret in a
// form nobody can predict); the primary defense stays the separate logs:read scope.
//
// Three passes, in order:
//  1. the values of the app's secret env vars (>= MinValueLen characters) become
//     [redacted:NAME], and so do their base64 and URL-encoded forms when the value has
//     >= MinEncodedLen characters;
//  2. well-known credential patterns (GitHub tokens, adt_ tokens, AWS access keys, JWTs,
//     Bearer values, URL user:password, Telegram bot tokens) become [redacted];
//  3. every systemd unit line `Environment=` loses its value up to the end of the line
//     (the research incident LV-23 was a redaction that stopped at the first quote).
package redact

import (
	"encoding/base64"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// Thresholds of pass 1: shorter values would hit ordinary words.
const (
	MinValueLen   = 6
	MinEncodedLen = 12
)

// Secret is one secret env var of an app.
type Secret struct {
	Name  string
	Value string
}

type needle struct {
	text   string
	marker string
}

// Redactor redacts one app's secrets plus the generic patterns. The zero value and New()
// redact the patterns and unit lines only. Safe for concurrent use (read-only after New).
type Redactor struct {
	needles []needle
}

// New builds a redactor for the given secret values.
func New(secrets ...Secret) *Redactor {
	r := &Redactor{}
	seen := map[string]bool{}
	add := func(text, marker string) {
		if text == "" || seen[text] {
			return
		}
		seen[text] = true
		r.needles = append(r.needles, needle{text: text, marker: marker})
	}
	for _, s := range secrets {
		if len(s.Value) < MinValueLen {
			continue
		}
		marker := "[redacted:" + s.Name + "]"
		add(s.Value, marker)
		if len(s.Value) >= MinEncodedLen {
			b := []byte(s.Value)
			add(base64.StdEncoding.EncodeToString(b), marker)
			add(base64.URLEncoding.EncodeToString(b), marker)
			add(base64.RawStdEncoding.EncodeToString(b), marker)
			add(base64.RawURLEncoding.EncodeToString(b), marker)
			add(url.QueryEscape(s.Value), marker)
			add(url.PathEscape(s.Value), marker)
		}
	}
	// Longest first: a value that contains another one is replaced whole.
	sort.SliceStable(r.needles, func(i, j int) bool { return len(r.needles[i].text) > len(r.needles[j].text) })
	return r
}

type pattern struct {
	re   *regexp.Regexp
	repl string
}

var patterns = []pattern{
	{regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`), "[redacted]"},
	{regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`), "[redacted]"},
	{regexp.MustCompile(`adt_[A-Za-z0-9_-]{20,}`), "[redacted]"},
	// GitLab (PR #4 provider): personal/project/group (glpat-), deploy (gldt-), OAuth app
	// (gloas-), CI job (glcbt-), trigger (glptt-), runner (glrt-), feed (glft-), incoming mail
	// (glimt-), agent (glagent-), service account (glsoat-) and feature-flag (glffct-) tokens,
	// and the value of the PRIVATE-TOKEN header the GitLab client sends.
	{regexp.MustCompile(`gl(?:pat|dt|oas|cbt|ptt|rt|ft|imt|agent|soat|ffct)-[A-Za-z0-9_-]{20,}`), "[redacted]"},
	{regexp.MustCompile(`(?i)(private-token["']?\s*[:=]\s*["']?)[^\s"'&]+`), "${1}[redacted]"},
	{regexp.MustCompile(`AKIA[0-9A-Z]{16}`), "[redacted]"},
	{regexp.MustCompile(`eyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}`), "[redacted]"},
	{regexp.MustCompile(`(?i)(bearer\s+)[^\s"']+`), "${1}[redacted]"},
	{regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@`), "${1}[redacted]@"},
	{regexp.MustCompile(`\b\d{6,}:[A-Za-z0-9_-]{30,}`), "[redacted]"},
}

// unitEnvLine is a systemd unit line that sets environment variables; group 1 keeps the
// key and its indentation, group 2 is everything after it up to the end of the line.
var unitEnvLine = regexp.MustCompile(`(?m)^([ \t]*Environment=)(.*)$`)

// varName reads the first NAME= of an Environment value (optionally quoted).
var varName = regexp.MustCompile(`^"?([A-Za-z_][A-Za-z0-9_]*)=`)

// Redact returns s with every secret value, pattern and unit environment value removed.
func (r *Redactor) Redact(s string) string {
	if s == "" {
		return s
	}
	if r != nil {
		for _, n := range r.needles {
			if strings.Contains(s, n.text) {
				s = strings.ReplaceAll(s, n.text, n.marker)
			}
		}
	}
	for _, p := range patterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	if strings.Contains(s, "Environment=") {
		s = unitEnvLine.ReplaceAllStringFunc(s, func(line string) string {
			m := unitEnvLine.FindStringSubmatch(line)
			if v := varName.FindStringSubmatch(m[2]); v != nil {
				return m[1] + v[1] + "=[redacted]"
			}
			return m[1] + "[redacted]"
		})
	}
	return s
}

// Text redacts the generic patterns and unit lines only (no app secret is known).
func Text(s string) string { return (*Redactor)(nil).Redact(s) }
