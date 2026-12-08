package store

import (
	"errors"
	"testing"
)

// 003 O (data-model §1.10): the staging app is another app that exists and has no staging app
// of its own; an app that is somebody's staging app has none either (no chain, no loop).

func TestPromote_StagingPairRules(t *testing.T) {
	s := newTestAppStore(t)
	prod, _ := s.Create("prod", "secret-1", "/opt/prod/prod", "prod.service", "o/prod", "prod")
	stg, _ := s.Create("stg", "secret-2", "/opt/stg/stg", "stg.service", "o/stg", "stg")
	other, _ := s.Create("other", "secret-3", "/opt/other/other", "other.service", "o/other", "other")
	pol := func(staging string, require bool) AppPolicy {
		return AppPolicy{StartupTimeoutSec: 30, StagingAppID: staging, RequireStagingPass: require}
	}

	for _, tc := range []struct {
		name    string
		app     string
		staging string
	}{
		{"an app that does not exist", prod.ID, "no-such-app"},
		{"the app itself", prod.ID, prod.ID},
	} {
		if err := s.UpdatePolicy(tc.app, pol(tc.staging, true)); !errors.Is(err, ErrInvalidAppPolicy) {
			t.Errorf("%s: err = %v, want ErrInvalidAppPolicy", tc.name, err)
		}
	}

	if err := s.UpdatePolicy(prod.ID, pol(stg.ID, true)); err != nil {
		t.Fatalf("a valid pair: %v", err)
	}
	// stg is the staging app of prod: it cannot have a staging app of its own,
	if err := s.UpdatePolicy(stg.ID, pol(other.ID, false)); !errors.Is(err, ErrInvalidAppPolicy) {
		t.Errorf("a staging app with a staging app: err = %v, want ErrInvalidAppPolicy", err)
	}
	// and an app cannot use a staging app that has one itself (a chain),
	if err := s.UpdatePolicy(other.ID, pol(prod.ID, false)); !errors.Is(err, ErrInvalidAppPolicy) {
		t.Errorf("a staging app that has a staging app: err = %v, want ErrInvalidAppPolicy", err)
	}
	// but two apps may share one staging app, and the pair can be cleared.
	if err := s.UpdatePolicy(other.ID, pol(stg.ID, true)); err != nil {
		t.Errorf("two apps sharing one staging app: %v", err)
	}
	if err := s.UpdatePolicy(prod.ID, pol("", false)); err != nil {
		t.Errorf("clearing the pair: %v", err)
	}
}

func TestPromote_CreateWithAStagingAppChecksThePair(t *testing.T) {
	s := newTestAppStore(t)
	stg, _ := s.Create("stg", "secret-2", "/opt/stg/stg", "stg.service", "o/stg", "stg")
	in := func(staging string) CreateAppInput {
		return CreateAppInput{
			Name: "prod", Secret: "secret-1", BinaryPath: "/opt/prod/prod", ServiceName: "prod.service", GithubRepo: "o/prod", ArtifactName: "prod",
			Policy: &AppPolicy{StartupTimeoutSec: 30, StagingAppID: staging, RequireStagingPass: true},
		}
	}
	if _, err := s.CreateWithConfig(in("no-such-app")); !errors.Is(err, ErrInvalidAppPolicy) {
		t.Fatalf("unknown staging app: err = %v, want ErrInvalidAppPolicy", err)
	}
	app, err := s.CreateWithConfig(in(stg.ID))
	if err != nil || app.StagingAppID != stg.ID || !app.RequireStagingPass {
		t.Fatalf("valid staging app: %+v, %v", app, err)
	}
}
