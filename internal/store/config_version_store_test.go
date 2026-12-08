package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
)

// 003 K (FR-049, FR-050, data-model 1.7): the config versions of an app, newest 20 kept.

func newConfigVersionStore(t *testing.T) *ConfigVersionStore {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "cv.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	s, err := NewConfigVersionStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConfigVersion_AddGetRoundTrip(t *testing.T) {
	s := newConfigVersionStore(t)
	in := ConfigVersion{
		AppID:  "app1",
		Env:    []EnvVar{{Name: "PORT", Value: "8080"}, {Name: "API_KEY", Value: "synthetic-secret-1"}},
		Flags:  map[string]bool{"PORT": false, "API_KEY": true},
		Args:   []string{"--serve", "--port=8080"},
		Source: "apply_config",
		JobID:  "job-1",
	}
	id, err := s.Add(in)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Get("app1", id)
	if err != nil || got == nil {
		t.Fatalf("Get = %v, %v", got, err)
	}
	if got.ID != id || got.AppID != "app1" || got.Source != "apply_config" || got.JobID != "job-1" || got.CreatedAt == "" {
		t.Errorf("metadata = %+v", got)
	}
	if !reflect.DeepEqual(got.Env, in.Env) || !reflect.DeepEqual(got.Flags, in.Flags) || !reflect.DeepEqual(got.Args, in.Args) {
		t.Errorf("snapshot = %+v, want %+v", got, in)
	}
	if other, _ := s.Get("app2", id); other != nil {
		t.Errorf("a version of app1 was readable as app2: %+v", other)
	}
	if missing, err := s.Get("app1", id+99); err != nil || missing != nil {
		t.Errorf("Get(missing) = %v, %v, want nil, nil", missing, err)
	}
}

func TestConfigVersion_EmptySnapshotKeepsTypes(t *testing.T) {
	s := newConfigVersionStore(t)
	id, err := s.Add(ConfigVersion{AppID: "app1", Source: "apply_config"})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get("app1", id)
	if len(got.Env) != 0 || len(got.Flags) != 0 || len(got.Args) != 0 {
		t.Errorf("an empty snapshot must stay empty: %+v", got)
	}
}

func TestConfigVersion_ListNewestFirstAndRetention(t *testing.T) {
	s := newConfigVersionStore(t)
	var last int64
	for i := 0; i < ConfigVersionRetention+5; i++ {
		id, err := s.Add(ConfigVersion{AppID: "app1", Source: "apply_config", Args: []string{string(rune('a' + i%26))}})
		if err != nil {
			t.Fatal(err)
		}
		last = id
	}
	// Another app is not touched by app1's retention.
	if _, err := s.Add(ConfigVersion{AppID: "app2", Source: "unit_apply"}); err != nil {
		t.Fatal(err)
	}
	list, err := s.List("app1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != ConfigVersionRetention {
		t.Fatalf("kept %d versions, want %d", len(list), ConfigVersionRetention)
	}
	if list[0].ID != last {
		t.Errorf("newest first: got id %d first, want %d", list[0].ID, last)
	}
	for i := 1; i < len(list); i++ {
		if list[i].ID >= list[i-1].ID {
			t.Fatalf("not newest first at %d: %d then %d", i, list[i-1].ID, list[i].ID)
		}
	}
	if other, _ := s.List("app2", 0); len(other) != 1 {
		t.Errorf("app2 has %d versions, want 1", len(other))
	}
	if short, _ := s.List("app1", 3); len(short) != 3 {
		t.Errorf("List(limit 3) returned %d", len(short))
	}
}

func TestConfigVersion_SetJobAndUnitSHA(t *testing.T) {
	s := newConfigVersionStore(t)
	id, _ := s.Add(ConfigVersion{AppID: "app1", Source: "apply_config"})
	if err := s.SetJob("app1", id, "job-9"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetUnitSHA256("app1", id, "abc123"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get("app1", id)
	if got.JobID != "job-9" || got.UnitSHA256 != "abc123" {
		t.Errorf("version = %+v", got)
	}
	if err := s.SetJob("app1", id+5, "x"); !errors.Is(err, ErrConfigVersionNotFound) {
		t.Errorf("SetJob(missing) = %v, want ErrConfigVersionNotFound", err)
	}
}

func TestConfigVersion_Delete(t *testing.T) {
	s := newConfigVersionStore(t)
	id, _ := s.Add(ConfigVersion{AppID: "app1", Source: "apply_config"})
	if err := s.Delete("app1", id); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get("app1", id); got != nil {
		t.Errorf("version still there after Delete: %+v", got)
	}
}

func TestQueue_EnqueueConfigIsATriggerConfigJob(t *testing.T) {
	q := queueForRollback(t)
	id, err := q.EnqueueConfig("app1", "config-1")
	if err != nil {
		t.Fatal(err)
	}
	job, err := q.GetJob(id)
	if err != nil || job == nil {
		t.Fatalf("GetJob = %v, %v", job, err)
	}
	if job.Trigger != "config" || job.Tag != "config-1" || job.Status != "pending" {
		t.Errorf("job = %+v, want a pending trigger=config job tagged config-1", job)
	}
	// The same tag twice is a duplicate, like any job.
	if _, err := q.EnqueueConfig("app1", "config-1"); !errors.Is(err, ErrDuplicate) {
		t.Errorf("second enqueue = %v, want ErrDuplicate", err)
	}
	// A config job never counts as the installed release.
	if tag, err := q.InstalledTag("app1"); err != nil || tag != "" {
		t.Errorf("InstalledTag = %q, %v, want none", tag, err)
	}
}
