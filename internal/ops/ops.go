// Package ops is the service layer of auto-deploy (003 R-ARCH1): the operations an admin
// handler, the CLI and the MCP server share. It knows no HTTP framework; it takes plain
// values and returns plain values or the typed errors below, and each adaptor maps them to
// its own wire format. Authentication, scope checks and audit rows stay with the adaptor
// that owns the request (auth.AuditRequest needs the request); what ops owns is the rule.
package ops

import (
	"errors"
	"fmt"
	"strings"
)

// Errors every operation can return. An adaptor maps them with errors.Is / errors.As.
var (
	// ErrNotFound: the app or job does not exist (or is hidden from the caller by the adaptor).
	ErrNotFound = errors.New("not found")
	// ErrAppDisabled: the app is disabled and the operation needs it enabled.
	ErrAppDisabled = errors.New("app is disabled")
	// ErrApprovalRequired: the change needs the owner's approval (a scoped token changing a secret).
	ErrApprovalRequired = errors.New("the change needs the owner's approval")
	// ErrUnsupportedAction: a service action outside start/stop/restart.
	ErrUnsupportedAction = errors.New("unsupported service action")
	// ErrUnitUnmanaged: a unit file not written by auto-deploy already exists.
	ErrUnitUnmanaged = errors.New("unit file is not managed by auto-deploy")
	// ErrRuntimeLoad: the env or arguments of the app could not be loaded (fail closed).
	ErrRuntimeLoad = errors.New("env or args could not be loaded")
	// ErrUnitRender: the unit cannot be generated for this app.
	ErrUnitRender = errors.New("the service unit cannot be generated")
	// ErrServiceAction: systemctl refused or failed the requested action.
	ErrServiceAction = errors.New("the service action failed")
)

// FieldError is one invalid field of a request.
type FieldError struct {
	Field   string
	Message string
}

// ValidationError lists the invalid fields of a request; an adaptor answers 400.
type ValidationError struct{ Fields []FieldError }

func (e *ValidationError) Error() string {
	parts := make([]string, 0, len(e.Fields))
	for _, f := range e.Fields {
		if f.Field != "" {
			parts = append(parts, f.Field+": "+f.Message)
		} else {
			parts = append(parts, f.Message)
		}
	}
	return fmt.Sprintf("validation failed: %s", strings.Join(parts, "; "))
}

// Caller says who asks. Operations differ only where a scoped API token is held to a
// narrower rule than a session or a legacy_full token (FR-011..FR-013, Q22).
type Caller struct {
	Scoped bool
	// BaseURL is the origin the caller reached the server on (scheme://host), used to build
	// the webhook URL when the server has no configured public URL. Empty = relative paths.
	BaseURL string
}
