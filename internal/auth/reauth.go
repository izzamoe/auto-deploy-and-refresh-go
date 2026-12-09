package auth

import (
	"errors"
	"time"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// Re-authentication: a signed-in session proves it still knows the password before a change
// that must not ride on a stolen cookie alone (changing the password or username, approving a
// highest-class proposal; 003 FR-033). Wrong attempts are counted per user in a sliding window
// shared by every caller of the same Reauth, so a stolen session cannot brute-force the
// password through any of those endpoints (Q-4).

// ReauthResult is the outcome of Check.
type ReauthResult int

const (
	// ReauthOK: the password is the signed-in user's.
	ReauthOK ReauthResult = iota
	// ReauthWrong: it is not (counted against the limit).
	ReauthWrong
	// ReauthBlocked: the user reached the limit; no password was checked.
	ReauthBlocked
)

// Reauth verifies the current password of a session principal.
type Reauth struct {
	users    *store.AdminUserStore
	failures *Window
}

// NewReauth allows max wrong passwords per span for each user. A nil clock means time.Now.
func NewReauth(users *store.AdminUserStore, max int, span time.Duration, now func() time.Time) *Reauth {
	return &Reauth{users: users, failures: NewWindow(max, span, now)}
}

// Check verifies password for the session principal p. retry is how long a blocked user must
// wait. err is set only when the user store failed (fail closed: the caller answers 500).
func (r *Reauth) Check(p Principal, password string) (user *store.AdminUser, res ReauthResult, retry time.Duration, err error) {
	if p.Kind != KindSession {
		return nil, ReauthWrong, 0, errors.New("reauth: not a session principal")
	}
	if blocked, wait := r.failures.Blocked(p.UserID); blocked {
		return nil, ReauthBlocked, wait, nil
	}
	user, ok, err := r.users.VerifyPassword(p.Username, password)
	if err != nil {
		return nil, ReauthWrong, 0, err
	}
	if !ok || user.ID != p.UserID {
		r.failures.Add(p.UserID)
		return nil, ReauthWrong, 0, nil
	}
	r.failures.Reset(p.UserID)
	return user, ReauthOK, 0, nil
}
