package ops

import (
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// Notifier sends a short text to the owner (telegram.Notifier has the same shape; ops does not
// import the telegram package).
type Notifier interface {
	Notify(text string)
}

// ProposalAnnouncer is told about every proposal that was created (003 FR-035).
type ProposalAnnouncer interface {
	ProposalCreated(baseURL string, v ProposalView)
}

// ProposalNotifier tells the owner on Telegram that an agent proposed something (FR-035). The
// message names the action, app, token, class and expiry and links to the Approvals page where
// the owner decides; it has no approve link or button of its own, and it leaves out the agent's
// reason (untrusted text from a model) and every secret value. The text goes through the
// redactor of the app before it is sent.
type ProposalNotifier struct {
	current func() Notifier
	redact  func(appID, text string) string
}

// NewProposalNotifier builds the notifier. current returns the notifier in use now (the
// Telegram manager is replaced when its configuration is saved); redact scrubs the text of an
// app (nil = no extra redaction; the Telegram manager still masks credential patterns).
func NewProposalNotifier(current func() Notifier, redact func(appID, text string) string) *ProposalNotifier {
	return &ProposalNotifier{current: current, redact: redact}
}

var _ ProposalAnnouncer = (*ProposalNotifier)(nil)

const (
	approvalsPath      = "/admin/approvals/"
	maxNotifySummary   = 160
	maxNotifyNameRunes = 60
)

// ProposalCreated sends the announcement. It never blocks and never fails the proposal.
func (n *ProposalNotifier) ProposalCreated(baseURL string, v ProposalView) {
	if n == nil || n.current == nil {
		return
	}
	notifier := n.current()
	if notifier == nil {
		return
	}
	text := proposalMessage(baseURL, v)
	if n.redact != nil {
		text = n.redact(v.AppID, text)
	}
	notifier.Notify(text)
}

func proposalMessage(baseURL string, v ProposalView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "🔔 Approval needed: agent %q proposed %s", oneLine(v.CreatedBy.TokenName, maxNotifyNameRunes), v.Action)
	if v.AppName != "" {
		fmt.Fprintf(&b, " on %s", oneLine(v.AppName, maxNotifyNameRunes))
	}
	fmt.Fprintf(&b, " (class %s", v.Class)
	if mins := int(v.ExpiresAt.Sub(v.CreatedAt) / time.Minute); mins > 0 {
		fmt.Fprintf(&b, ", expires in %d min", mins)
	}
	b.WriteString(").")
	if s := oneLine(v.Summary, maxNotifySummary); s != "" {
		fmt.Fprintf(&b, " %s.", strings.TrimRight(s, "."))
	}
	if v.Class == store.ProposalClassHighest {
		b.WriteString(" Approving needs your password.")
	}
	fmt.Fprintf(&b, " Review it here: %s", approvalsLink(baseURL, v.ID))
	return b.String()
}

// approvalsLink is the Approvals page of the proposal. Only an http(s) origin is used; any
// other value (or none) gives the path alone.
func approvalsLink(baseURL, id string) string {
	base := ""
	if u, err := url.Parse(strings.TrimRight(baseURL, "/")); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.Path == "" && u.User == nil {
		base = u.Scheme + "://" + u.Host
	}
	return base + approvalsPath + "?id=" + url.QueryEscape(id)
}

// oneLine collapses whitespace and control characters and cuts the text to max runes.
func oneLine(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > max {
		s = string([]rune(s)[:max]) + "…"
	}
	return s
}
