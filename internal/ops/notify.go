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

// CrashloopNotice is one crash-loop detection outside a deploy window (003 J, FR-054).
type CrashloopNotice struct {
	AppID    string
	AppName  string
	Service  string
	Restarts int // restarts since the last notice
	Total    int // NRestarts now
}

// CrashloopNotifier tells the owner that a service restarts itself in a loop. It only informs:
// the watcher that feeds it never rolls back, and the message says so.
type CrashloopNotifier struct {
	current func() Notifier
	redact  func(appID, text string) string
	emit    EventEmitter
}

// WithEvents also hands every notice to the outgoing webhooks as the event crashloop.detected.
func (n *CrashloopNotifier) WithEvents(emit EventEmitter) *CrashloopNotifier {
	n.emit = emit
	return n
}

// NewCrashloopNotifier builds the notifier. current returns the notifier in use now; redact
// scrubs the text of an app (nil = no extra redaction).
func NewCrashloopNotifier(current func() Notifier, redact func(appID, text string) string) *CrashloopNotifier {
	return &CrashloopNotifier{current: current, redact: redact}
}

// Crashloop sends the notice. It never blocks the watcher and never fails.
func (n *CrashloopNotifier) Crashloop(c CrashloopNotice) {
	if n == nil {
		return
	}
	if n.emit != nil { // the outgoing webhooks hear of it whether or not Telegram is set up
		n.emit("crashloop.detected", CrashloopEventData(c))
	}
	if n.current == nil {
		return
	}
	notifier := n.current()
	if notifier == nil {
		return
	}
	text := crashloopMessage(c)
	if n.redact != nil {
		text = n.redact(c.AppID, text)
	}
	notifier.Notify(text)
}

func crashloopMessage(c CrashloopNotice) string {
	name := oneLine(c.AppName, maxNotifyNameRunes)
	if name == "" {
		name = oneLine(c.AppID, maxNotifyNameRunes)
	}
	return fmt.Sprintf("🚨 %s (%s) looks like a crash loop: it restarted itself %d time(s) outside a deploy (counter now %d). No rollback was made; check the service log.",
		name, oneLine(c.Service, maxNotifyNameRunes), c.Restarts, c.Total)
}

// DeployNotice is the outcome of one deploy job (003 P, FR-058).
type DeployNotice struct {
	AppName     string
	Tag         string
	JobID       string
	Succeeded   bool
	FailureCode string // the stable code of a failed deploy ("" when none is known)
	RolledBack  bool
	Error       string // already redacted by the caller; it is cut here
}

const (
	historyPath       = "/admin/history/"
	maxNotifyError    = 300
	maxNotifyJobIDLen = 60
)

// DeployOutcomeMessage is the one-line text that tells the owner how a deploy ended: the app, the
// tag, the job id, the failure code and a link to the job in the dashboard. baseURL is optional;
// only a plain http(s) origin is used, anything else gives the path alone. The caller redacts the
// whole text (a secret in the error) before it is sent.
func DeployOutcomeMessage(baseURL string, n DeployNotice) string {
	name := oneLine(n.AppName, maxNotifyNameRunes)
	tag := oneLine(n.Tag, maxNotifyNameRunes)
	job := oneLine(n.JobID, maxNotifyJobIDLen)
	link := originOf(baseURL) + historyPath + "?job=" + url.QueryEscape(n.JobID)
	var b strings.Builder
	switch {
	case n.Succeeded:
		fmt.Fprintf(&b, "✅ %s: deploy of %s succeeded (job %s).", name, tag, job)
	case n.FailureCode == "rollback_unhealthy":
		// the previous binary is dead as well, so nothing is serving: say so first (FR-046)
		fmt.Fprintf(&b, "🚨 %s: deploy of %s failed and the rolled-back binary is also unhealthy (%s, job %s); the service needs your attention now", name, tag, n.FailureCode, job)
		if e := oneLine(n.Error, maxNotifyError); e != "" {
			fmt.Fprintf(&b, ": %s", e)
		}
	default:
		if n.FailureCode != "" {
			fmt.Fprintf(&b, "❌ %s: deploy of %s failed (%s, job %s)", name, tag, n.FailureCode, job)
		} else {
			fmt.Fprintf(&b, "❌ %s: deploy of %s failed (job %s)", name, tag, job)
		}
		if e := oneLine(n.Error, maxNotifyError); e != "" {
			fmt.Fprintf(&b, ": %s", e)
		}
	}
	fmt.Fprintf(&b, " Details: %s", link)
	return b.String()
}

// approvalsLink is the Approvals page of the proposal. Only an http(s) origin is used; any
// other value (or none) gives the path alone.
func approvalsLink(baseURL, id string) string {
	return originOf(baseURL) + approvalsPath + "?id=" + url.QueryEscape(id)
}

// originOf is scheme://host of a plain http(s) origin (no user info, path or query), else "".
func originOf(baseURL string) string {
	u, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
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
