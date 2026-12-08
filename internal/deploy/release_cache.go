package deploy

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// ReleaseCache keeps the validated binaries of the last N releases of every app on disk (003 H,
// FR-045, NFR-013, LV-20, R-H1): <Dir>/<appId>/<sha256>, directories 0700, files 0600. A rollback
// installs from it when the sha256 still matches, so it works without GitHub. It is filled after a
// deploy succeeded; least recently used goes first and the installed tag is never evicted; a full
// disk only skips the cache (the caller warns, the deploy is unaffected).
type ReleaseCache struct {
	dir       string
	perApp    int
	store     *store.ReleaseCacheStore
	installed func(appID string) (string, error)
	// copyFile copies src to dst (a seam: tests make the disk "full").
	copyFile func(dst, src string) error
	mu       sync.Mutex // one change of the cache at a time
}

// ReleaseCacheConfig wires a ReleaseCache.
type ReleaseCacheConfig struct {
	// Dir is <dataDir>/releases; PerApp is N (RELEASE_CACHE_PER_APP), 0 = off.
	Dir    string
	PerApp int
	Store  *store.ReleaseCacheStore
	// Installed names the tag that runs now (never evicted); nil = none is protected.
	Installed func(appID string) (string, error)
}

// NewReleaseCache builds the cache.
func NewReleaseCache(cfg ReleaseCacheConfig) *ReleaseCache {
	return &ReleaseCache{dir: cfg.Dir, perApp: cfg.PerApp, store: cfg.Store, installed: cfg.Installed, copyFile: copyFileSync}
}

// Enabled reports whether the cache keeps anything.
func (c *ReleaseCache) Enabled() bool { return c != nil && c.perApp > 0 && c.store != nil }

// Add copies the binary at src (whose sha256 must be sha) into the cache as the release tag of
// the app. A file that does not hash to sha is refused: the cache holds verified bytes only. With
// the cache off, Add does nothing. On failure nothing partial remains.
func (c *ReleaseCache) Add(appID, tag, src, sha string) error {
	if !c.Enabled() {
		return nil
	}
	if !safeCacheName(appID) || !safeCacheName(sha) {
		return fmt.Errorf("release cache: unsafe app id or digest")
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	appDir := filepath.Join(c.dir, appID)
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		return fmt.Errorf("release cache: create %s: %w", appDir, err)
	}
	if err := os.Chmod(appDir, 0o700); err != nil {
		return fmt.Errorf("release cache: chmod %s: %w", appDir, err)
	}
	dst := filepath.Join(appDir, sha)
	tmp := dst + ".tmp"
	_ = os.Remove(tmp)
	if err := c.copyFile(tmp, src); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("release cache: copy: %w", err)
	}
	got, size, err := hashFile(tmp)
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("release cache: read copy: %w", err)
	}
	if got != strings.ToLower(sha) {
		_ = os.Remove(tmp)
		return fmt.Errorf("release cache: the file does not match its recorded sha256")
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("release cache: chmod: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("release cache: place file: %w", err)
	}
	old, _ := c.store.Get(appID, tag)
	if err := c.store.Put(store.ReleaseCacheEntry{AppID: appID, Tag: tag, SHA256: got, SizeBytes: size, Path: dst}); err != nil {
		return err
	}
	if old != nil && old.Path != dst {
		c.dropFileIfUnused(appID, old.Path)
	}
	c.evict(appID)
	return nil
}

// Open returns the cached file of (app, tag) after checking its sha256 against the recorded one.
// A missing, unreadable or corrupted file is a miss: the entry is dropped (so the next deploy
// refills it) and the caller downloads again.
func (c *ReleaseCache) Open(appID, tag string) (path, sha string, ok bool, err error) {
	if !c.Enabled() {
		return "", "", false, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, err := c.store.Get(appID, tag)
	if err != nil || e == nil {
		return "", "", false, err
	}
	got, _, herr := hashFile(e.Path)
	if herr != nil || got != strings.ToLower(e.SHA256) {
		slog.Warn("release cache: entry dropped, the file is missing or does not match its sha256", "app", appID, "tag", tag)
		_ = c.store.Delete(appID, tag)
		c.dropFileIfUnused(appID, e.Path)
		return "", "", false, nil
	}
	_ = c.store.Touch(appID, tag)
	return e.Path, e.SHA256, true, nil
}

// Bytes is the disk the cache of the app uses (NFR-013).
func (c *ReleaseCache) Bytes(appID string) int64 {
	if c == nil || c.store == nil {
		return 0
	}
	n, err := c.store.Bytes(appID)
	if err != nil {
		return 0
	}
	return n
}

// Remove drops the whole cache of the app (the app was deleted).
func (c *ReleaseCache) Remove(appID string) error {
	if c == nil || c.store == nil || !safeCacheName(appID) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.store.DeleteApp(appID); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(c.dir, appID))
}

// evict removes least recently used entries beyond N, never the installed tag.
func (c *ReleaseCache) evict(appID string) {
	list, err := c.store.List(appID)
	if err != nil || len(list) <= c.perApp {
		return
	}
	protected := ""
	if c.installed != nil {
		protected, _ = c.installed(appID)
	}
	for _, e := range list { // least recently used first
		if len(list) <= c.perApp {
			return
		}
		if e.Tag == protected {
			continue
		}
		if err := c.store.Delete(appID, e.Tag); err != nil {
			slog.Warn("release cache: evict failed", "app", appID, "tag", e.Tag, "err", err)
			return
		}
		c.dropFileIfUnused(appID, e.Path)
		list = removeTag(list, e.Tag)
	}
}

func removeTag(list []store.ReleaseCacheEntry, tag string) []store.ReleaseCacheEntry {
	out := list[:0:0]
	for _, e := range list {
		if e.Tag != tag {
			out = append(out, e)
		}
	}
	return out
}

// dropFileIfUnused deletes the file when no entry of the app points at it any more.
func (c *ReleaseCache) dropFileIfUnused(appID, path string) {
	if n, err := c.store.PathRefs(appID, path); err != nil || n > 0 {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("release cache: remove file failed", "app", appID, "err", err)
	}
}

// safeCacheName keeps a path element a plain name (app ids and digests become file names).
func safeCacheName(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\`+"\x00")
}

func hashFile(path string) (sum string, size int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err = io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

// copyFileSync copies src to dst (mode 0600) and syncs it, so a full disk shows up here.
func copyFileSync(dst, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
