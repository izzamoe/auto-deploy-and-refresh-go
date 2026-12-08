package ops

import "github.com/izzamoe/auto-deploy/internal/store"

// ErrStagingNotPassed is the refusal of a deploy of an app with requireStagingPass whose staging
// app has not run the tag to a successful end, soak included (003 O, FR-057, US15). The admin
// API answers 409 and MCP a tool error, both with the code staging_not_passed; /webhook answers
// 400 with the same code so that its status enum stays as it was.
var ErrStagingNotPassed = store.ErrStagingNotPassed

// StagingGate decides whether a deploy of tag may be queued for an app.
type StagingGate interface {
	StagingGate(app *store.App, tag string) error
}

// checkPromotion is nil unless the app requires the pass of its staging app for tag.
func checkPromotion(gate StagingGate, app *store.App, tag string) error {
	if gate == nil {
		return nil
	}
	return gate.StagingGate(app, tag)
}
