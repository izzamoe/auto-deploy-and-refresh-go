package changelog

import (
	"errors"
	"strings"
	"testing"
)

// Addendum 003-C (T130, FR-C01, NFR-C02): docs/changelog.md is parsed by our own code, newest
// version first, and anything that could render as markup is refused.

const validFile = `# Changelog

Some words before the first release are ignored.

## v1.19.0 — TBD

### Added
- A new thing.

## v1.18.0 — 2026-11-27

### Added
- First item that
  continues on a second line.
- Second item with ` + "`Option<T>`" + ` in a code span.

### Fixed
- A bug.

## v1.17.0 — 2026-11-25

### Security
- Closed a hole.
`

func TestChangelog_ParsesAValidFile(t *testing.T) {
	got, err := Parse(validFile)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("entries = %d, want 3", len(got))
	}
	if got[0].Version != "v1.19.0" || got[0].Date != "" {
		t.Errorf("unreleased entry = %+v, want v1.19.0 with no date", got[0])
	}
	e := got[1]
	if e.Version != "v1.18.0" || e.Date != "2026-11-27" || len(e.Sections) != 2 {
		t.Fatalf("entry = %+v", e)
	}
	if e.Sections[0].Type != "Added" || len(e.Sections[0].Items) != 2 {
		t.Fatalf("section = %+v", e.Sections[0])
	}
	if e.Sections[0].Items[0] != "First item that continues on a second line." {
		t.Errorf("a continued item = %q", e.Sections[0].Items[0])
	}
	if !strings.Contains(e.Sections[0].Items[1], "`Option<T>`") {
		t.Errorf("a code span must survive: %q", e.Sections[0].Items[1])
	}
	if got[2].Sections[0].Type != "Security" {
		t.Errorf("section type = %q", got[2].Sections[0].Type)
	}
}

func TestChangelog_RefusesWhatIsNotAChangelog(t *testing.T) {
	entry := func(body string) string { return "## v1.0.0 — 2026-01-02\n\n" + body }
	cases := []struct {
		name, src string
	}{
		{"an entry without a section", "## v1.0.0 — 2026-01-02\n"},
		{"a section without an item", entry("### Added\n")},
		{"an item outside a section", entry("- orphan\n")},
		{"an unknown section type", entry("### Misc\n- x\n")},
		{"a date that is not a date", "## v1.0.0 — 2026-02-30\n\n### Added\n- x\n"},
		{"a date in another shape", "## v1.0.0 — 26-1-2\n\n### Added\n- x\n"},
		{"a heading without a date", "## v1.0.0\n\n### Added\n- x\n"},
		{"a version that is not semver", "## 1.0 — 2026-01-02\n\n### Added\n- x\n"},
		{"stray text in an entry", entry("### Added\n- x\nplain text line\n")},
		{"raw html in an item", entry("### Added\n- <b>bold</b>\n")},
		{"a script tag in an item", entry("### Added\n- hi <script>alert(1)</script>\n")},
		{"an image tag in an item", entry("### Added\n- <img src=x onerror=alert(1)>\n")},
		{"an html comment in an item", entry("### Added\n- <!-- hidden -->\n")},
		{"a closing tag in an item", entry("### Added\n- x </div>\n")},
		{"an ascending order", "## v1.0.0 — 2026-01-02\n\n### Added\n- x\n\n## v1.1.0 — 2026-02-02\n\n### Added\n- y\n"},
		{"a duplicate version", "## v1.1.0 — 2026-02-02\n\n### Added\n- y\n\n## v1.1.0 — 2026-01-02\n\n### Added\n- x\n"},
		{"an item that is far too long", entry("### Added\n- " + strings.Repeat("a", MaxItemBytes+1) + "\n")},
		{"a file that is far too big", "# Changelog\n" + strings.Repeat("filler line\n", MaxBytes/10)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.src)
			var pe *ParseError
			if !errors.As(err, &pe) {
				t.Fatalf("Parse err = %v, want a *ParseError", err)
			}
		})
	}
}

func TestChangelog_AcceptsMathAndPlainAngleBrackets(t *testing.T) {
	// "<" that cannot start a tag stays text (the page renders text only).
	src := "## v1.0.0 — 2026-01-02\n\n### Changed\n- a < b and 2 <= 3, then x -> y\n"
	if _, err := Parse(src); err != nil {
		t.Fatalf("Parse: %v", err)
	}
}

func TestChangelog_WindowsLineEndings(t *testing.T) {
	src := strings.ReplaceAll(validFile, "\n", "\r\n")
	got, err := Parse(src)
	if err != nil || len(got) != 3 {
		t.Fatalf("Parse CRLF = %d entries, %v", len(got), err)
	}
}

func TestChangelog_ErrorsNameTheLine(t *testing.T) {
	_, err := Parse("## v1.0.0 — 2026-01-02\n\n### Added\n- <b>x</b>\n")
	var pe *ParseError
	if !errors.As(err, &pe) || pe.Line != 4 {
		t.Fatalf("err = %v, want a ParseError at line 4", err)
	}
}

func TestChangelog_CurrentMatchesTheBuildStamp(t *testing.T) {
	entries, err := Parse(validFile)
	if err != nil {
		t.Fatal(err)
	}
	for stamp, want := range map[string]string{
		"v1.18.0":                  "v1.18.0",
		"v1.18.0-dirty":            "v1.18.0",
		"v1.18.0-5-g0123abc":       "v1.18.0", // five commits after the tag
		"v1.18.0-5-g0123abc-dirty": "v1.18.0",
		"v1.17.0":                  "v1.17.0",
		"dev":                      "",
		"":                         "",
		"v9.9.9":                   "",
		"0123abc":                  "", // git describe --always without a tag
	} {
		if got := CurrentVersion(stamp, entries); got != want {
			t.Errorf("CurrentVersion(%q) = %q, want %q", stamp, got, want)
		}
	}
}

func TestChangelog_EmbeddedFileParses(t *testing.T) {
	entries, err := Embedded()
	if err != nil {
		t.Fatalf("docs/changelog.md does not parse: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("docs/changelog.md has no entry")
	}
}
