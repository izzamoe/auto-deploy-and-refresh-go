// Package changelog parses docs/changelog.md, the release notes the admin's Change logs page
// shows (addendum 003-C, FR-C01). The file is embedded in the binary, so the page is exact for
// the running build, works offline and needs no token. The parser is strict on purpose: the
// page renders every item as text, and anything that could be read as markup is refused here,
// when the file is checked, instead of on the page (NFR-C02).
//
// File format:
//
//	# Changelog                       (anything before the first "## " is ignored)
//
//	## v1.19.0 — TBD                  (an unreleased version: no date)
//	## v1.18.0 — 2026-11-27           (newest first, strictly descending)
//
//	### Added                         (Added | Changed | Fixed | Security)
//	- One item, which may continue
//	  on indented lines.
package changelog

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/izzamoe/auto-deploy/docs"
)

// Limits of a changelog file.
const (
	MaxBytes     = 256 << 10 // the whole file
	MaxItemBytes = 2000      // one item, continuation lines joined
)

// SectionTypes are the allowed "### " headings, in the order the page shows them.
var SectionTypes = []string{"Added", "Changed", "Fixed", "Security"}

// Section is one "### Type" block of an entry.
type Section struct {
	Type  string
	Items []string
}

// Entry is one released (or unreleased) version. Date is "" for an unreleased version
// (written "TBD" in the file).
type Entry struct {
	Version  string
	Date     string
	Sections []Section
}

// ParseError names the line of the file that is wrong (0: the file as a whole).
type ParseError struct {
	Line int
	Msg  string
}

func (e *ParseError) Error() string {
	if e.Line == 0 {
		return "changelog: " + e.Msg
	}
	return "changelog: line " + strconv.Itoa(e.Line) + ": " + e.Msg
}

var (
	headingRE = regexp.MustCompile(`^## (v(\d+)\.(\d+)\.(\d+)) — (\d{4}-\d{2}-\d{2}|TBD)$`)
	// A "<" that can start a tag, a closing tag, a comment or a processing instruction.
	htmlRE     = regexp.MustCompile(`<[A-Za-z/!?]`)
	codeSpanRE = regexp.MustCompile("`[^`]*`")
	stampRE    = regexp.MustCompile(`^(v\d+\.\d+\.\d+)(-\d+-g[0-9a-f]+)?(-dirty)?$`)
)

func isSectionType(s string) bool {
	for _, t := range SectionTypes {
		if t == s {
			return true
		}
	}
	return false
}

type semver [3]int

func (a semver) less(b semver) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// Parse reads a changelog file. Every failure is a *ParseError.
func Parse(src string) ([]Entry, error) {
	if len(src) > MaxBytes {
		return nil, &ParseError{Msg: fmt.Sprintf("the file is %d bytes, at most %d", len(src), MaxBytes)}
	}
	src = strings.ReplaceAll(src, "\r\n", "\n")

	var (
		entries []Entry
		prev    semver
		seen    = map[string]bool{}
		sec     *Section
		lastIdx = -1 // index of the item a continuation line extends
	)
	fail := func(line int, format string, args ...any) ([]Entry, error) {
		return nil, &ParseError{Line: line, Msg: fmt.Sprintf(format, args...)}
	}
	closeSection := func(line int) error {
		if sec != nil && len(sec.Items) == 0 {
			return &ParseError{Line: line, Msg: "the " + sec.Type + " section has no item"}
		}
		return nil
	}
	closeEntry := func(line int) error {
		if err := closeSection(line); err != nil {
			return err
		}
		if n := len(entries); n > 0 && len(entries[n-1].Sections) == 0 {
			return &ParseError{Line: line, Msg: "the entry " + entries[n-1].Version + " has no section"}
		}
		return nil
	}
	checkItem := func(line int, text string) error {
		if len(text) > MaxItemBytes {
			return &ParseError{Line: line, Msg: fmt.Sprintf("an item is %d bytes, at most %d", len(text), MaxItemBytes)}
		}
		if htmlRE.MatchString(codeSpanRE.ReplaceAllString(text, "")) {
			return &ParseError{Line: line, Msg: "an item holds raw HTML; write it in a code span or in words"}
		}
		return nil
	}

	lines := strings.Split(src, "\n")
	for i, raw := range lines {
		n := i + 1
		line := strings.TrimRight(raw, " \t")
		switch {
		case strings.HasPrefix(line, "## "):
			if err := closeEntry(n); err != nil {
				return nil, err
			}
			m := headingRE.FindStringSubmatch(line)
			if m == nil {
				return fail(n, "a version heading is `## vX.Y.Z — YYYY-MM-DD` (or TBD)")
			}
			if m[5] != "TBD" {
				if _, err := time.Parse("2006-01-02", m[5]); err != nil {
					return fail(n, "%s is not a date", m[5])
				}
			}
			if seen[m[1]] {
				return fail(n, "the version %s appears twice", m[1])
			}
			seen[m[1]] = true
			var v semver
			for k := range v {
				v[k], _ = strconv.Atoi(m[2+k])
			}
			if len(entries) > 0 && !v.less(prev) {
				return fail(n, "versions must be newest first (%s comes after a version that is not newer)", m[1])
			}
			prev = v
			date := m[5]
			if date == "TBD" {
				date = ""
			}
			entries = append(entries, Entry{Version: m[1], Date: date})
			sec, lastIdx = nil, -1
		case len(entries) == 0:
			// Everything before the first version is a preamble.
		case strings.HasPrefix(line, "### "):
			if err := closeSection(n); err != nil {
				return nil, err
			}
			typ := strings.TrimSpace(strings.TrimPrefix(line, "### "))
			if !isSectionType(typ) {
				return fail(n, "the section type must be one of %s", strings.Join(SectionTypes, ", "))
			}
			e := &entries[len(entries)-1]
			e.Sections = append(e.Sections, Section{Type: typ})
			sec, lastIdx = &e.Sections[len(e.Sections)-1], -1
		case strings.HasPrefix(line, "- "):
			if sec == nil {
				return fail(n, "an item needs a ### section above it")
			}
			text := strings.TrimSpace(strings.TrimPrefix(line, "- "))
			if text == "" {
				return fail(n, "an empty item")
			}
			if err := checkItem(n, text); err != nil {
				return nil, err
			}
			sec.Items = append(sec.Items, text)
			lastIdx = len(sec.Items) - 1
		case line == "":
		case strings.HasPrefix(raw, "  ") && lastIdx >= 0:
			joined := sec.Items[lastIdx] + " " + strings.TrimSpace(line)
			if err := checkItem(n, joined); err != nil {
				return nil, err
			}
			sec.Items[lastIdx] = joined
		default:
			return fail(n, "unexpected text inside an entry; items start with `- `")
		}
		// sec points into entries; a later append may move it, so it is re-pointed above on
		// every new section and never kept across an entry change.
	}
	if err := closeEntry(len(lines)); err != nil {
		return nil, err
	}
	return entries, nil
}

// CurrentVersion returns the version of entries that the build stamp (the value of the
// llmstxt Version, `git describe --tags --always --dirty`) belongs to, or "": v1.18.0,
// v1.18.0-dirty and v1.18.0-5-g0123abc all belong to v1.18.0. A build with no tag
// ("dev", a bare commit) belongs to no entry.
func CurrentVersion(stamp string, entries []Entry) string {
	m := stampRE.FindStringSubmatch(stamp)
	if m == nil {
		return ""
	}
	for _, e := range entries {
		if e.Version == m[1] {
			return e.Version
		}
	}
	return ""
}

// Check is the release gate behind `make changelog-check` (FR-C04): a build stamped with a
// version (git describe: vX.Y.Z, vX.Y.Z-N-gHASH, with or without -dirty) needs an entry for
// vX.Y.Z, and an exact, clean tag needs a dated one (not TBD). A build with no tag in its
// stamp ("dev", a bare commit) is not checked.
func Check(entries []Entry, stamp string) error {
	m := stampRE.FindStringSubmatch(stamp)
	if m == nil {
		return nil
	}
	for _, e := range entries {
		if e.Version != m[1] {
			continue
		}
		if m[2] == "" && m[3] == "" && e.Date == "" {
			return fmt.Errorf("changelog: %s is a release tag but its entry is still TBD; give it the release date", e.Version)
		}
		return nil
	}
	return fmt.Errorf("changelog: no entry for %s in docs/changelog.md; add `## %s — YYYY-MM-DD` before the release", m[1], m[1])
}

var (
	embeddedOnce    sync.Once
	embeddedEntries []Entry
	embeddedErr     error
)

// Embedded parses the changelog embedded in the binary (once).
func Embedded() ([]Entry, error) {
	embeddedOnce.Do(func() { embeddedEntries, embeddedErr = Parse(docs.Changelog) })
	return embeddedEntries, embeddedErr
}
