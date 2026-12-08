package ops

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/store"
	_ "modernc.org/sqlite"
)

// 003 I (FR-047, FR-048, LV-06, LV-13, NC-29, R-I1): the preflight of a deploy answers whether a
// deploy of a tag would pass, without creating a job, downloading the file or changing anything.
// One release lookup serves the existence, asset, size and digest checks (NC-29); the ELF magic
// and architecture come from the first 64 bytes of the asset (R-I1).

const (
	digestOK  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	mib       = 1024 * 1024
	elfHeader = 64
)

// elfPrefix is the first 64 bytes of an ELF file: 64-bit little endian, of the given type and machine.
func elfPrefix(etype, machine uint16) []byte {
	b := make([]byte, elfHeader)
	copy(b, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	binary.LittleEndian.PutUint16(b[16:], etype)
	binary.LittleEndian.PutUint16(b[18:], machine)
	return b
}

func hostMachine() uint16 {
	switch runtime.GOARCH {
	case "arm64":
		return 183
	case "amd64":
		return 62
	}
	return 0
}

func otherMachine() uint16 {
	if runtime.GOARCH == "arm64" {
		return 62 // x86-64
	}
	return 183 // aarch64
}

type fakeAssets struct {
	calls int
	repo  string
	tag   string
	asset string
	info  *AssetInfo
	err   error
}

func (f *fakeAssets) AssetInfo(ctx context.Context, repo, tag, artifact string) (*AssetInfo, error) {
	f.calls++
	f.repo, f.tag, f.asset = repo, tag, artifact
	if f.err != nil {
		return nil, f.err
	}
	return f.info, nil
}

type fakePrefix struct {
	calls   int
	url     string
	headers map[string]string
	n       int
	res     *PrefixResult
	err     error
}

func (f *fakePrefix) read(ctx context.Context, url string, headers map[string]string, n int) (*PrefixResult, error) {
	f.calls++
	f.url, f.headers, f.n = url, headers, n
	if f.err != nil {
		return nil, f.err
	}
	return f.res, nil
}

type preflightFixture struct {
	t      *testing.T
	p      *Preflight
	apps   *store.AppStore
	queue  *store.DeployQueue
	app    *store.App
	assets *fakeAssets
	prefix *fakePrefix
	inspec deploy.UnitInspection
	users  map[string]bool
}

func newPreflightFixture(t *testing.T) *preflightFixture {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "preflight.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	queue, err := store.NewDeployQueue(db, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.Migrate(); err != nil {
		t.Fatal(err)
	}
	apps, err := store.NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	env, err := store.NewAppEnvStore(db)
	if err != nil {
		t.Fatal(err)
	}
	args, err := store.NewAppArgsStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	a, err := apps.Create("alpha", "synthetic-secret-aaaaaaaaaaaaaaaaaaaaaaaa", "/opt/alpha/alpha", "alpha.service", "owner/alpha", "alpha-linux")
	if err != nil {
		t.Fatal(err)
	}
	f := &preflightFixture{t: t, apps: apps, queue: queue, app: a,
		assets: &fakeAssets{info: &AssetInfo{Size: 5 * mib, Digest: digestOK, DownloadURL: "https://api.example.test/assets/1", Headers: map[string]string{"Authorization": "Bearer x", "Accept": "application/octet-stream"}}},
		prefix: &fakePrefix{res: &PrefixResult{Bytes: elfPrefix(2, hostMachine()), Size: 5 * mib}},
		inspec: deploy.UnitInspection{Present: true, Managed: true},
		users:  map[string]bool{"deploy": true, "root": true},
	}
	f.p = NewPreflight(PreflightConfig{
		Apps: apps, Queue: queue, Env: env, Args: args, Releases: f.assets, Prefix: f.prefix.read,
		Inspect: func(store.App) deploy.UnitInspection { return f.inspec },
		LookupUser: func(name string) (*user.User, error) {
			if f.users[name] {
				return &user.User{Username: name}, nil
			}
			return nil, user.UnknownUserError(name)
		},
	})
	return f
}

func (f *preflightFixture) run(tag string) *PreflightResult {
	f.t.Helper()
	res, err := f.p.Run(context.Background(), f.app.ID, tag)
	if err != nil {
		f.t.Fatalf("preflight: %v", err)
	}
	return res
}

func check(t *testing.T, res *PreflightResult, name string) *PreflightCheck {
	t.Helper()
	for i := range res.Checks {
		if res.Checks[i].Name == name {
			return &res.Checks[i]
		}
	}
	return nil
}

func names(res *PreflightResult) []string {
	var out []string
	for _, c := range res.Checks {
		out = append(out, c.Name)
	}
	return out
}

func wantFail(t *testing.T, res *PreflightResult, name, code string) {
	t.Helper()
	c := check(t, res, name)
	if c == nil {
		t.Fatalf("no %s check in %v", name, names(res))
	}
	if c.OK || c.Code != code || c.Hint == "" {
		t.Errorf("%s = %+v, want a failure with code %q and a hint", name, *c, code)
	}
	if res.OK {
		t.Errorf("a failed %s left the result ok", name)
	}
}

func TestPreflight_AllChecksPass(t *testing.T) {
	if hostMachine() == 0 {
		t.Skip("no ELF machine for this GOARCH")
	}
	f := newPreflightFixture(t)
	res := f.run("v1.2.3")
	want := []string{"app_enabled", "queue_capacity", "unit_present", "unit_managed", "run_as_user_exists", "release_exists", "artifact_present", "artifact_size", "digest_present", "elf_magic", "elf_arch", "env_drift"}
	if strings.Join(names(res), ",") != strings.Join(want, ",") {
		t.Fatalf("checks = %v, want %v", names(res), want)
	}
	for _, c := range res.Checks {
		if !c.OK || c.Code != "" {
			t.Errorf("%s = %+v, want ok", c.Name, c)
		}
	}
	if !res.OK {
		t.Error("result not ok although every check passed")
	}
	// NC-29: one lookup of the release; R-I1: one read of 64 bytes from the asset URL it named.
	if f.assets.calls != 1 || f.assets.repo != "owner/alpha" || f.assets.tag != "v1.2.3" || f.assets.asset != "alpha-linux" {
		t.Errorf("release lookups = %d (%s %s %s), want exactly one", f.assets.calls, f.assets.repo, f.assets.tag, f.assets.asset)
	}
	if f.prefix.calls != 1 || f.prefix.n != 64 || f.prefix.url != "https://api.example.test/assets/1" || f.prefix.headers["Authorization"] != "Bearer x" {
		t.Errorf("prefix reads = %d of %d bytes from %q with %v", f.prefix.calls, f.prefix.n, f.prefix.url, f.prefix.headers)
	}
}

func TestPreflight_CreatesNoJobAndChangesNothing(t *testing.T) {
	f := newPreflightFixture(t)
	f.run("v1.2.3")
	f.run("v1.2.3")
	if n, err := f.queue.PendingCount(f.app.ID); err != nil || n != 0 {
		t.Errorf("pending jobs after two preflights = %d, %v", n, err)
	}
	if h, err := f.queue.CountHistory(f.app.ID); err != nil || h != 0 {
		t.Errorf("history rows = %d, %v", h, err)
	}
}

func TestPreflight_DisabledAppAndFullQueue(t *testing.T) {
	f := newPreflightFixture(t)
	if err := f.apps.SetEnabled(f.app.ID, false); err != nil {
		t.Fatal(err)
	}
	wantFail(t, f.run("v1"), "app_enabled", "app_disabled")
	if err := f.apps.SetEnabled(f.app.ID, true); err != nil {
		t.Fatal(err)
	}

	for _, tag := range []string{"v1", "v2"} { // the queue of this fixture holds two pending jobs per app
		if err := f.queue.Enqueue(f.app.ID, tag); err != nil {
			t.Fatal(err)
		}
	}
	wantFail(t, f.run("v3"), "queue_capacity", "queue_full")
}

func TestPreflight_UnitChecks(t *testing.T) {
	f := newPreflightFixture(t)
	f.inspec = deploy.UnitInspection{}
	res := f.run("v1")
	wantFail(t, res, "unit_present", "unit_missing")
	if check(t, res, "unit_managed") != nil {
		t.Error("unit_managed was evaluated for a unit that does not exist")
	}

	// A hand-written unit and a drifted env file do not stop a deploy: ok, with a hint that says why it matters.
	f.inspec = deploy.UnitInspection{Present: true, Managed: false}
	res = f.run("v1")
	if c := check(t, res, "unit_managed"); c == nil || !c.OK || c.Hint == "" {
		t.Errorf("unit_managed for an unmanaged unit = %+v, want ok with a hint", c)
	}
	f.inspec = deploy.UnitInspection{Present: true, Managed: true, EnvFileDrift: true}
	res = f.run("v1")
	if c := check(t, res, "env_drift"); c == nil || !c.OK || c.Hint == "" {
		t.Errorf("env_drift = %+v, want ok with a hint to apply the unit", c)
	}
}

func TestPreflight_RunAsUser(t *testing.T) {
	f := newPreflightFixture(t)
	set := func(runAs, binary string) {
		t.Helper()
		a, err := f.apps.Get(f.app.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.apps.Update(a.ID, a.Name, binary, a.ServiceName, a.GithubRepo, a.ArtifactName, a.Enabled); err != nil {
			t.Fatal(err)
		}
		if err := f.apps.UpdateSettings(a.ID, store.AppSettings{RunAsUser: runAs, Hardening: a.Hardening, HealthURL: a.HealthURL, RequireDigest: a.RequireDigest}); err != nil {
			t.Fatal(err)
		}
	}
	set("", "/opt/alpha/alpha")
	if c := check(t, f.run("v1"), "run_as_user_exists"); c == nil || !c.OK {
		t.Errorf("empty runAsUser (root) = %+v, want ok", c)
	}
	set("deploy", "/opt/alpha/alpha")
	if c := check(t, f.run("v1"), "run_as_user_exists"); c == nil || !c.OK {
		t.Errorf("existing user = %+v, want ok", c)
	}
	set("ghost", "/opt/alpha/alpha")
	wantFail(t, f.run("v1"), "run_as_user_exists", "app_invalid")
	// LV-06: a non-root user cannot reach a binary under /root (mode 0700).
	set("deploy", "/root/app/alpha")
	res := f.run("v1")
	wantFail(t, res, "run_as_user_exists", "app_invalid")
	if c := check(t, res, "run_as_user_exists"); !strings.Contains(c.Hint, "/root") {
		t.Errorf("hint = %q, want it to name /root", c.Hint)
	}
	set("root", "/root/app/alpha")
	if c := check(t, f.run("v1"), "run_as_user_exists"); c == nil || !c.OK {
		t.Errorf("root under /root = %+v, want ok", c)
	}
}

func TestPreflight_ReleaseLookupFailures(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		failed    string
		code      string
		notReadAs []string
	}{
		{"release missing", ErrReleaseNotFound, "release_exists", "artifact_not_found", []string{"artifact_present", "artifact_size", "digest_present", "elf_magic", "elf_arch"}},
		{"asset missing", ErrAssetNotFound, "artifact_present", "artifact_not_found", []string{"artifact_size", "digest_present", "elf_magic", "elf_arch"}},
		{"auth", ErrGitHubAuth, "release_exists", "github_auth", []string{"artifact_present", "elf_magic"}},
		{"network", errors.New("dial tcp: i/o timeout"), "release_exists", "download_failed", []string{"artifact_present", "elf_magic"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPreflightFixture(t)
			f.assets.err, f.assets.info = tc.err, nil
			res := f.run("v9")
			wantFail(t, res, tc.failed, tc.code)
			if tc.failed == "artifact_present" {
				if c := check(t, res, "release_exists"); c == nil || !c.OK {
					t.Errorf("release_exists = %+v, want ok when only the asset is missing", c)
				}
			}
			for _, n := range tc.notReadAs {
				if check(t, res, n) != nil {
					t.Errorf("%s was evaluated although the release lookup failed", n)
				}
			}
			if f.prefix.calls != 0 {
				t.Errorf("the asset was read %d times without a release", f.prefix.calls)
			}
			if strings.Contains(check(t, res, tc.failed).Hint, "dial tcp") {
				t.Errorf("the hint carries the raw transport error: %q", check(t, res, tc.failed).Hint)
			}
		})
	}
}

func TestPreflight_ArtifactSize(t *testing.T) {
	f := newPreflightFixture(t)
	for _, tc := range []struct {
		size int64
		ok   bool
		code string
	}{
		{100 * mib, true, ""},
		{101 * mib, false, "artifact_too_large"},
		{0, false, "artifact_empty"},
	} {
		f.assets.info.Size = tc.size
		res := f.run("v1")
		c := check(t, res, "artifact_size")
		if c == nil || c.OK != tc.ok || c.Code != tc.code {
			t.Errorf("size %d: %+v, want ok=%v code=%q", tc.size, c, tc.ok, tc.code)
		}
	}
}

func TestPreflight_Digest(t *testing.T) {
	f := newPreflightFixture(t)
	f.assets.info.Digest = ""
	// Not required: the deploy goes on with a warning, so the check passes and says so (Q-14).
	if c := check(t, f.run("v1"), "digest_present"); c == nil || !c.OK || c.Hint == "" {
		t.Errorf("no digest, not required = %+v, want ok with a hint", c)
	}
	if err := f.apps.UpdateSettings(f.app.ID, store.AppSettings{RequireDigest: true}); err != nil {
		t.Fatal(err)
	}
	wantFail(t, f.run("v1"), "digest_present", "artifact_digest_missing")
	f.assets.info.Digest = "md5:abc" // not a sha256 digest: unusable
	wantFail(t, f.run("v1"), "digest_present", "artifact_digest_missing")
	f.assets.info.Digest = digestOK
	if c := check(t, f.run("v1"), "digest_present"); c == nil || !c.OK {
		t.Errorf("digest present = %+v", c)
	}
}

func TestPreflight_ELF(t *testing.T) {
	if hostMachine() == 0 {
		t.Skip("no ELF machine for this GOARCH")
	}
	f := newPreflightFixture(t)
	for _, tc := range []struct {
		name    string
		prefix  []byte
		failed  string
		code    string
		hasArch bool
	}{
		{"zip", append([]byte("PK\x03\x04"), make([]byte, 60)...), "elf_magic", "artifact_invalid_elf", false},
		{"script", append([]byte("#!/bin/sh\n"), make([]byte, 54)...), "elf_magic", "artifact_invalid_elf", false},
		{"too short", []byte{0x7f, 'E', 'L', 'F'}, "elf_magic", "artifact_invalid_elf", false},
		{"relocatable", elfPrefix(1, hostMachine()), "elf_magic", "artifact_invalid_elf", false},
		{"other architecture", elfPrefix(2, otherMachine()), "elf_arch", "artifact_arch_mismatch", true},
		{"shared object (PIE)", elfPrefix(3, hostMachine()), "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.prefix.res = &PrefixResult{Bytes: tc.prefix, Size: 5 * mib}
			res := f.run("v1")
			if tc.failed == "" {
				if !res.OK {
					t.Errorf("a PIE binary for this host failed: %+v", res.Checks)
				}
				return
			}
			wantFail(t, res, tc.failed, tc.code)
			if tc.failed == "elf_arch" {
				if c := check(t, res, "elf_magic"); c == nil || !c.OK {
					t.Errorf("elf_magic = %+v, want ok for a valid header of another machine", c)
				}
				if c := check(t, res, "elf_arch"); !strings.Contains(c.Hint, "get_context") {
					t.Errorf("hint = %q, want it to point at get_context", c.Hint)
				}
			} else if check(t, res, "elf_arch") != nil {
				t.Error("elf_arch was evaluated for a file that is not an ELF")
			}
		})
	}
}

func TestPreflight_PrefixReadFailure(t *testing.T) {
	f := newPreflightFixture(t)
	f.prefix.err = errors.New("read tcp: connection reset by peer")
	res := f.run("v1")
	wantFail(t, res, "elf_magic", "download_failed")
	if check(t, res, "elf_arch") != nil {
		t.Error("elf_arch evaluated without a prefix")
	}
	if strings.Contains(check(t, res, "elf_magic").Hint, "reset by peer") {
		t.Errorf("the hint carries the raw transport error")
	}
}

func TestPreflight_Validation(t *testing.T) {
	f := newPreflightFixture(t)
	var ve *ValidationError
	for _, tag := range []string{"", "bad/../tag"} {
		if _, err := f.p.Run(context.Background(), f.app.ID, tag); !errors.As(err, &ve) {
			t.Errorf("tag %q: %v, want a validation error", tag, err)
		}
	}
	if _, err := f.p.Run(context.Background(), "no-such-app", "v1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown app: %v, want ErrNotFound", err)
	}
	if f.assets.calls != 0 {
		t.Errorf("the release was looked up %d times for refused requests", f.assets.calls)
	}
}

func TestPreflight_JSONShape(t *testing.T) {
	f := newPreflightFixture(t)
	raw, err := json.Marshal(f.run("v1"))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if _, ok := out["ok"].(bool); !ok {
		t.Fatalf("ok missing in %s", raw)
	}
	checks, _ := out["checks"].([]any)
	if len(checks) == 0 {
		t.Fatalf("no checks in %s", raw)
	}
	for _, c := range checks {
		for k := range c.(map[string]any) {
			if k != "name" && k != "ok" && k != "code" && k != "hint" {
				t.Errorf("unexpected field %q in a check", k)
			}
		}
	}
}
