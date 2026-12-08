package ops

import (
	"fmt"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// ServiceActions are the systemctl actions an app's service accepts; they mirror
// deploy.ControlService.
var ServiceActions = map[string]bool{"start": true, "stop": true, "restart": true}

// Service previews and applies the generated systemd unit of an app and controls its service.
type Service struct {
	apps *store.AppStore
	env  *store.AppEnvStore
	args *store.AppArgsStore
}

// NewService builds the service operations. env and args may be nil (the unit is then
// rendered without them; production always passes both).
func NewService(apps *store.AppStore, env *store.AppEnvStore, args *store.AppArgsStore) *Service {
	return &Service{apps: apps, env: env, args: args}
}

func (s *Service) app(appID string) (*store.App, error) {
	a, err := s.apps.Get(appID)
	if err != nil || a == nil {
		return nil, ErrNotFound
	}
	return a, nil
}

// App returns the app, ErrNotFound when it does not exist.
func (s *Service) App(appID string) (*store.App, error) { return s.app(appID) }

// loadRuntime populates the env and arguments of the app so the rendered unit carries them.
// A load failure is an error (003 FR-064, NC-33): a unit rendered without them would start
// the app without its configuration, so preview and apply fail closed.
func (s *Service) loadRuntime(a *store.App) error {
	if s.env != nil {
		vars, err := s.env.Get(a.ID)
		if err != nil {
			return fmt.Errorf("%w: load env: %w", ErrRuntimeLoad, err)
		}
		a.EnvVars = vars
	}
	if s.args != nil {
		args, err := s.args.Get(a.ID)
		if err != nil {
			return fmt.Errorf("%w: load args: %w", ErrRuntimeLoad, err)
		}
		a.Args = args
	}
	return nil
}

// PreviewUnit renders the unit file WITHOUT writing anything to disk.
func (s *Service) PreviewUnit(appID string) (string, error) {
	a, err := s.app(appID)
	if err != nil {
		return "", err
	}
	if err := s.loadRuntime(a); err != nil {
		return "", err
	}
	unit, err := deploy.PreviewServiceUnit(*a)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrUnitRender, err)
	}
	return unit, nil
}

// ApplyUnit writes the unit, refusing to overwrite a file this tool did not generate
// (ErrUnitUnmanaged), then reloads systemd and enables it. beforeHost runs right before
// the host changes (FR-018: the adaptor writes its "attempted" audit row there); it is
// not called when the app is missing or its runtime cannot be loaded.
func (s *Service) ApplyUnit(appID string, beforeHost func()) (*store.App, error) {
	a, err := s.app(appID)
	if err != nil {
		return nil, err
	}
	if err := s.loadRuntime(a); err != nil {
		return nil, err
	}
	if beforeHost != nil {
		beforeHost()
	}
	if err := deploy.ApplyServiceUnit(*a); err != nil {
		if deploy.IsRefuseOverwriteError(err) {
			return a, fmt.Errorf("%w: %w", ErrUnitUnmanaged, err)
		}
		return a, err
	}
	return a, nil
}

// Status is the systemd active-state of the app's service.
func (s *Service) Status(appID string) (string, error) {
	a, err := s.app(appID)
	if err != nil {
		return "", err
	}
	return deploy.ServiceStatus(a.ServiceName), nil
}

// Logs captures the journal of the app's service, bounded by lines and bytes; the caller
// redacts the text.
func (s *Service) Logs(appID string, lines, maxBytes int) (string, bool, error) {
	a, err := s.app(appID)
	if err != nil {
		return "", false, err
	}
	text, truncated := deploy.CaptureServiceLogsBounded(a.ServiceName, lines, maxBytes)
	return text, truncated, nil
}

// ControlResult is the outcome of a service action.
type ControlResult struct {
	App    *store.App
	Status string
	Output string
}

// Control runs a whitelisted systemctl action. beforeHost runs right before the host is
// changed (not for a missing app or an unsupported action); afterHost runs after the action
// whatever its result (the watcher's cache follows what the host did). A failed action
// returns ErrServiceAction wrapping the cause.
func (s *Service) Control(appID, action string, beforeHost, afterHost func()) (*ControlResult, error) {
	a, err := s.app(appID)
	if err != nil {
		return nil, err
	}
	if !ServiceActions[action] {
		return nil, ErrUnsupportedAction
	}
	if beforeHost != nil {
		beforeHost()
	}
	out, err := deploy.ControlService(a.ServiceName, action)
	if afterHost != nil {
		afterHost()
	}
	if err != nil {
		return &ControlResult{App: a}, fmt.Errorf("%w: %w", ErrServiceAction, err)
	}
	return &ControlResult{App: a, Status: deploy.ServiceStatus(a.ServiceName), Output: out}, nil
}
