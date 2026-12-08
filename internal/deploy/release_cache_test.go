package deploy

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/store"
	_ "modernc.org/sqlite"
)

// 003 H (FR-045, NFR-013, LV-20, R-H1): the release cache keeps the validated binaries of the
// last N releases of each app on disk (not tmpfs), 0700/0600, least recently used out first,
// never the installed tag, and a full disk only skips the cache.

type cacheFixture struct {
	t         *testing.T
	root      string
	cache     *ReleaseCache
	store     *store.ReleaseCacheStore
	installed string
	clock     time.Time
}

func newCacheFixture(t *testing.T, perApp int) *cacheFixture {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	st, err := store.NewReleaseCacheStore(db)
	if err != nil {
		t.Fatal(err)
	}
	f := &cacheFixture{t: t, root: filepath.Join(t.TempDir(), "releases"), store: st}
	f.cache = NewReleaseCache(ReleaseCacheConfig{
		Dir: f.root, PerApp: perApp, Store: st,
		Installed: func(string) (string, error) { return f.installed, nil },
	})
	return f
}

// binary writes a file with the given content and returns its path and sha256.
func (f *cacheFixture) binary(content string) (string, string) {
	f.t.Helper()
	p := filepath.Join(f.t.TempDir(), "bin")
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		f.t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	return p, hex.EncodeToString(sum[:])
}

func (f *cacheFixture) add(app, tag, content string) string {
	f.t.Helper()
	p, sha := f.binary(content)
	if err := f.cache.Add(app, tag, p, sha); err != nil {
		f.t.Fatalf("Add(%s, %s): %v", app, tag, err)
	}
	return sha
}

func TestReleaseCache_AddStoresAVerifiedCopyWithPrivateModes(t *testing.T) {
	f := newCacheFixture(t, 3)
	sha := f.add("app1", "v1", "binary one")

	want := filepath.Join(f.root, "app1", sha)
	e, err := f.store.Get("app1", "v1")
	if err != nil || e == nil || e.Path != want || e.SHA256 != sha || e.SizeBytes != int64(len("binary one")) {
		t.Fatalf("row = %+v, %v; want path %s", e, err, want)
	}
	fi, err := os.Stat(want)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("file = %v, %v; want mode 0600", fi, err)
	}
	di, err := os.Stat(filepath.Join(f.root, "app1"))
	if err != nil || di.Mode().Perm() != 0o700 {
		t.Errorf("app dir = %v, %v; want mode 0700", di, err)
	}
	if n := f.cache.Bytes("app1"); n != int64(len("binary one")) {
		t.Errorf("Bytes = %d", n)
	}
}

func TestReleaseCache_RefusesBytesThatDoNotMatchTheRecordedDigest(t *testing.T) {
	f := newCacheFixture(t, 3)
	p, _ := f.binary("what is on disk")
	if err := f.cache.Add("app1", "v1", p, hex.EncodeToString(make([]byte, 32))); err == nil {
		t.Fatal("a file that does not hash to the recorded sha256 was cached")
	}
	if e, _ := f.store.Get("app1", "v1"); e != nil {
		t.Errorf("a row was written for it: %+v", e)
	}
	if ents, _ := os.ReadDir(filepath.Join(f.root, "app1")); len(ents) != 0 {
		t.Errorf("left files behind: %v", ents)
	}
}

func TestReleaseCache_EvictsLeastRecentlyUsedBeyondN(t *testing.T) {
	f := newCacheFixture(t, 2)
	sha1 := f.add("app1", "v1", "one")
	f.add("app1", "v2", "two")
	f.installed = "v2"
	f.add("app1", "v3", "three")

	if e, _ := f.store.Get("app1", "v1"); e != nil {
		t.Errorf("v1 is the least recently used and was kept: %+v", e)
	}
	if _, err := os.Stat(filepath.Join(f.root, "app1", sha1)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file of the evicted release is still there: %v", err)
	}
	list, _ := f.store.List("app1")
	if len(list) != 2 {
		t.Errorf("entries = %d, want 2", len(list))
	}
}

func TestReleaseCache_NeverEvictsTheInstalledTag(t *testing.T) {
	f := newCacheFixture(t, 2)
	f.add("app1", "v1", "one")
	f.add("app1", "v2", "two")
	f.installed = "v1" // the oldest entry is the one that runs now
	f.add("app1", "v3", "three")

	if e, _ := f.store.Get("app1", "v1"); e == nil {
		t.Error("the installed tag was evicted")
	}
	if e, _ := f.store.Get("app1", "v2"); e != nil {
		t.Error("v2 should have been evicted instead (the oldest that is not installed)")
	}
}

func TestReleaseCache_SameContentSharesOneFileUntilTheLastTagGoes(t *testing.T) {
	f := newCacheFixture(t, 2)
	sha := f.add("app1", "v1", "same bytes")
	f.add("app1", "v2", "same bytes")
	f.add("app1", "v3", "different")
	f.installed = "v3"
	// v1 is evicted but v2 still points at the file.
	if _, err := os.Stat(filepath.Join(f.root, "app1", sha)); err != nil {
		t.Fatalf("the shared file was removed while v2 still uses it: %v", err)
	}
	if n := f.cache.Bytes("app1"); n != int64(len("same bytes")+len("different")) {
		t.Errorf("Bytes = %d, want the shared file counted once", n)
	}
}

func TestReleaseCache_OpenVerifiesAndDropsACorruptedFile(t *testing.T) {
	f := newCacheFixture(t, 3)
	sha := f.add("app1", "v1", "good bytes")

	path, gotSHA, ok, err := f.cache.Open("app1", "v1")
	if err != nil || !ok || gotSHA != sha || path != filepath.Join(f.root, "app1", sha) {
		t.Fatalf("Open = %q %q %v %v", path, gotSHA, ok, err)
	}
	if _, _, ok, _ := f.cache.Open("app1", "never-cached"); ok {
		t.Error("Open of an uncached tag reported a hit")
	}

	if err := os.WriteFile(path, []byte("bit rot"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := f.cache.Open("app1", "v1"); ok || err != nil {
		t.Errorf("a corrupted file: ok=%v err=%v, want a miss", ok, err)
	}
	if e, _ := f.store.Get("app1", "v1"); e != nil {
		t.Errorf("the corrupted entry was kept: %+v", e)
	}
}

func TestReleaseCache_DiskFullSkipsTheCacheAndLeavesNothingBehind(t *testing.T) {
	f := newCacheFixture(t, 3)
	f.cache.copyFile = func(dst, src string) error {
		_ = os.WriteFile(dst, []byte("partial"), 0o600)
		return &os.PathError{Op: "write", Path: dst, Err: syscall.ENOSPC}
	}
	p, sha := f.binary("x")
	err := f.cache.Add("app1", "v1", p, sha)
	if err == nil || !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("Add on a full disk = %v, want the ENOSPC error for the caller to warn about", err)
	}
	if e, _ := f.store.Get("app1", "v1"); e != nil {
		t.Errorf("a row exists for a file that was not written: %+v", e)
	}
	if ents, _ := os.ReadDir(filepath.Join(f.root, "app1")); len(ents) != 0 {
		t.Errorf("partial file left: %v", ents)
	}
}

func TestReleaseCache_ZeroDisablesIt(t *testing.T) {
	f := newCacheFixture(t, 0)
	if f.cache.Enabled() {
		t.Error("Enabled with N=0")
	}
	p, sha := f.binary("x")
	if err := f.cache.Add("app1", "v1", p, sha); err != nil {
		t.Errorf("Add when disabled: %v, want a quiet no-op", err)
	}
	if _, err := os.Stat(f.root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a disabled cache created %s", f.root)
	}
	if _, _, ok, _ := f.cache.Open("app1", "v1"); ok {
		t.Error("a disabled cache reported a hit")
	}
}

func TestReleaseCache_RemoveDropsAnAppsFilesAndRows(t *testing.T) {
	f := newCacheFixture(t, 3)
	f.add("app1", "v1", "one")
	f.add("app2", "v1", "two")
	if err := f.cache.Remove("app1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "app1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("app1 dir still there: %v", err)
	}
	if e, _ := f.store.Get("app2", "v1"); e == nil {
		t.Error("Remove(app1) removed app2's entry")
	}
}
