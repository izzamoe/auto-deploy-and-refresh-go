package store

import (
	"testing"
	"time"
)

// 003 H (FR-045, NFR-013): the release_cache table remembers which release files are kept on
// disk for each app. Least recently used first is the order eviction needs.

func newTestReleaseCacheStore(t *testing.T) (*ReleaseCacheStore, *time.Time) {
	t.Helper()
	s, err := NewReleaseCacheStore(newTestDB(t))
	if err != nil {
		t.Fatalf("NewReleaseCacheStore: %v", err)
	}
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	return s, &clock
}

func entry(app, tag, sha, path string, size int64) ReleaseCacheEntry {
	return ReleaseCacheEntry{AppID: app, Tag: tag, SHA256: sha, SizeBytes: size, Path: path}
}

func TestReleaseCacheStore_PutGetAndReplace(t *testing.T) {
	s, _ := newTestReleaseCacheStore(t)
	if got, err := s.Get("a", "v1"); err != nil || got != nil {
		t.Fatalf("absent entry = %+v, %v; want nil, nil", got, err)
	}
	if err := s.Put(entry("a", "v1", "aa", "/c/a/aa", 10)); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get("a", "v1")
	if err != nil || got == nil || got.SHA256 != "aa" || got.Path != "/c/a/aa" || got.SizeBytes != 10 {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	// The same tag again (a re-release) replaces the row; there is one row per app and tag.
	if err := s.Put(entry("a", "v1", "bb", "/c/a/bb", 20)); err != nil {
		t.Fatal(err)
	}
	list, _ := s.List("a")
	if len(list) != 1 || list[0].SHA256 != "bb" || list[0].SizeBytes != 20 {
		t.Fatalf("after replace: %+v", list)
	}
	if other, _ := s.List("b"); len(other) != 0 {
		t.Errorf("entries of another app: %+v", other)
	}
}

func TestReleaseCacheStore_ListIsLeastRecentlyUsedFirstAndTouchMovesToTheEnd(t *testing.T) {
	s, _ := newTestReleaseCacheStore(t)
	for _, tag := range []string{"v1", "v2", "v3"} {
		if err := s.Put(entry("a", tag, "sha-"+tag, "/c/a/"+tag, 1)); err != nil {
			t.Fatal(err)
		}
	}
	tags := func() []string {
		list, err := s.List("a")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range list {
			out = append(out, e.Tag)
		}
		return out
	}
	if got := tags(); len(got) != 3 || got[0] != "v1" || got[1] != "v2" || got[2] != "v3" {
		t.Fatalf("order = %v, want v1 v2 v3", got)
	}
	if err := s.Touch("a", "v1"); err != nil {
		t.Fatal(err)
	}
	if got := tags(); got[0] != "v2" || got[2] != "v1" {
		t.Errorf("order after touching v1 = %v, want v2 v3 v1", got)
	}
}

func TestReleaseCacheStore_DeleteBytesAndPathRefs(t *testing.T) {
	s, _ := newTestReleaseCacheStore(t)
	// Two tags with the same content share one file: bytes count it once.
	_ = s.Put(entry("a", "v1", "same", "/c/a/same", 100))
	_ = s.Put(entry("a", "v2", "same", "/c/a/same", 100))
	_ = s.Put(entry("a", "v3", "other", "/c/a/other", 50))
	_ = s.Put(entry("b", "v1", "bb", "/c/b/bb", 7))

	if n, err := s.Bytes("a"); err != nil || n != 150 {
		t.Errorf("Bytes(a) = %d, %v; want 150 (a shared file once)", n, err)
	}
	if n, _ := s.PathRefs("a", "/c/a/same"); n != 2 {
		t.Errorf("PathRefs = %d, want 2", n)
	}
	if err := s.Delete("a", "v1"); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.PathRefs("a", "/c/a/same"); n != 1 {
		t.Errorf("PathRefs after delete = %d, want 1", n)
	}
	if err := s.Delete("a", "no-such"); err != nil {
		t.Errorf("deleting an absent entry: %v", err)
	}
	if n, _ := s.Bytes("none"); n != 0 {
		t.Errorf("Bytes of an app without a cache = %d", n)
	}
	if err := s.DeleteApp("a"); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.List("a"); len(list) != 0 {
		t.Errorf("after DeleteApp: %+v", list)
	}
	if list, _ := s.List("b"); len(list) != 1 {
		t.Errorf("DeleteApp touched another app: %+v", list)
	}
}
