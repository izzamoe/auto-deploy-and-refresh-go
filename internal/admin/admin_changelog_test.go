package admin

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/changelog"
)

// Addendum 003-C (T132, FR-C02): GET /admin/api/v1/changelog serves the embedded release notes,
// newest first, in cursor pages, and marks the version the running build belongs to.

func changelogEntries(n int) []changelog.Entry {
	out := make([]changelog.Entry, 0, n)
	for i := n; i >= 1; i-- {
		out = append(out, changelog.Entry{
			Version:  fmt.Sprintf("v1.%d.0", i),
			Date:     fmt.Sprintf("2026-01-%02d", i),
			Sections: []changelog.Section{{Type: "Added", Items: []string{fmt.Sprintf("item of %d", i)}}},
		})
	}
	return out
}

func newChangelogEnv(t *testing.T, entries []changelog.Entry, stamp string) *scopedEnv {
	t.Helper()
	e := newScopedEnv(t)
	RegisterChangelogRoutesHertz(e.h, NewChangelogHandler(entries, stamp), e.mw)
	return e
}

type changelogPage struct {
	Entries []struct {
		Version  string `json:"version"`
		Date     string `json:"date"`
		Current  bool   `json:"current"`
		Sections []struct {
			Type  string   `json:"type"`
			Items []string `json:"items"`
		} `json:"sections"`
	} `json:"entries"`
	NextCursor *string `json:"nextCursor"`
}

func (e *scopedEnv) changelogPage(t *testing.T, query, bearer string) (int, changelogPage) {
	t.Helper()
	st, _, raw := e.do(t, "GET", "/admin/api/v1/changelog"+query, bearer, "")
	var p changelogPage
	_ = json.Unmarshal([]byte(raw), &p)
	return st, p
}

func TestChangelogAPI_PagesNewestFirstAndMarksTheInstalledVersion(t *testing.T) {
	e := newChangelogEnv(t, changelogEntries(5), "v1.4.0-3-g0123abc-dirty")
	st, p1 := e.changelogPage(t, "?limit=2", "")
	if st != 200 || len(p1.Entries) != 2 || p1.NextCursor == nil {
		t.Fatalf("page 1: %d %+v", st, p1)
	}
	if p1.Entries[0].Version != "v1.5.0" || p1.Entries[1].Version != "v1.4.0" {
		t.Errorf("versions = %s, %s; want newest first", p1.Entries[0].Version, p1.Entries[1].Version)
	}
	if p1.Entries[0].Current || !p1.Entries[1].Current {
		t.Errorf("current = %v, %v; the build stamp v1.4.0-3-g... belongs to v1.4.0", p1.Entries[0].Current, p1.Entries[1].Current)
	}
	if got := p1.Entries[0].Sections[0]; got.Type != "Added" || len(got.Items) != 1 || got.Items[0] != "item of 5" {
		t.Errorf("section = %+v", got)
	}
	_, p2 := e.changelogPage(t, "?limit=2&cursor="+*p1.NextCursor, "")
	if len(p2.Entries) != 2 || p2.Entries[0].Version != "v1.3.0" || p2.NextCursor == nil {
		t.Fatalf("page 2: %+v", p2)
	}
	_, p3 := e.changelogPage(t, "?limit=2&cursor="+*p2.NextCursor, "")
	if len(p3.Entries) != 1 || p3.Entries[0].Version != "v1.1.0" || p3.NextCursor != nil {
		t.Fatalf("page 3: %+v", p3)
	}
}

func TestChangelogAPI_DefaultLimitIs20(t *testing.T) {
	e := newChangelogEnv(t, changelogEntries(25), "dev")
	_, p := e.changelogPage(t, "", "")
	if len(p.Entries) != 20 || p.NextCursor == nil {
		t.Fatalf("default page: %d entries, next=%v", len(p.Entries), p.NextCursor)
	}
	for _, en := range p.Entries {
		if en.Current {
			t.Errorf("a dev build belongs to no version, but %s is current", en.Version)
		}
	}
}

func TestChangelogAPI_RefusesBadParameters(t *testing.T) {
	e := newChangelogEnv(t, changelogEntries(3), "dev")
	for _, bad := range []string{"?limit=0", "?limit=101", "?limit=x", "?cursor=abc", "?cursor=-1", "?cursor=99"} {
		if st, _ := e.changelogPage(t, bad, ""); st != 400 {
			t.Errorf("GET /changelog%s: %d, want 400", bad, st)
		}
	}
}

func TestChangelogAPI_Access(t *testing.T) {
	e := newChangelogEnv(t, changelogEntries(2), "v1.2.0")
	if st, _ := e.changelogPage(t, "", ""); st != 200 {
		t.Errorf("session: %d, want 200", st)
	}
	if st, _ := e.changelogPage(t, "", e.token(t, []string{auth.ScopeAppsRead}, []string{"*"})); st != 200 {
		t.Errorf("token with apps:read: %d, want 200", st)
	}
	if st, _ := e.changelogPage(t, "", e.token(t, []string{auth.ScopeLogsRead}, []string{"*"})); st != 403 {
		t.Errorf("token without apps:read: %d, want 403", st)
	}
	if st, _, _ := e.do(t, "GET", "/admin/api/v1/changelog", "adt_not-a-token", ""); st != 401 {
		t.Errorf("bad token: %d, want 401", st)
	}
}
