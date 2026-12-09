package main

import (
	"context"
	"log/slog"

	"github.com/izzamoe/auto-deploy/internal/admin"
	"github.com/izzamoe/auto-deploy/internal/coordinator"
	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// gitHubTokenClient is the GitHub client the deploy runner uses; the stored token is
// applied to it with SetToken (*github.Client).
type gitHubTokenClient interface {
	SetToken(token string)
}

// deployWiring is the part of the start-up that decides which GitHub token the first
// deploys use: the coordinator start and the GitHub token stored in the database
// (003 NC-25). It is a function so a test can check the order.
type deployWiring struct {
	Apps    *store.AppStore
	Queue   *store.DeployQueue
	Tracker *progress.ProgressTracker
	// Runner runs one deploy with GitHub (the same client as GitHub).
	Runner coordinator.CoordinatorRunner
	// GitHub is the client of Runner; GitHubConfig holds the token saved in the admin UI,
	// EnvGitHubToken the GITHUB_TOKEN fallback.
	GitHub         gitHubTokenClient
	GitHubConfig   *store.GitHubConfigStore
	EnvGitHubToken string
	// Configure is called on the coordinator before it starts (log capturer, event sink).
	Configure func(*coordinator.Coordinator)
}

// startDeployPipeline builds and starts the coordinator and the GitHub settings handler.
func startDeployPipeline(ctx context.Context, w deployWiring) (*coordinator.Coordinator, *admin.GitHubConfigHandler) {
	// NC-25: the token saved in the admin UI is applied BEFORE the coordinator starts, so a
	// job left pending by the previous process is not deployed with the GITHUB_TOKEN fallback.
	githubConfigHandler := admin.NewGitHubConfigHandler(w.GitHubConfig, w.GitHub, w.EnvGitHubToken)
	if err := githubConfigHandler.Reload(); err != nil {
		slog.Warn("github config reload failed", "err", err)
	}
	coord := coordinator.NewCoordinator(w.Apps, w.Queue, w.Runner, w.Tracker)
	if w.Configure != nil {
		w.Configure(coord)
	}
	coord.Start(ctx)
	return coord, githubConfigHandler
}
