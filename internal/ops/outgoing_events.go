package ops

// The events the outgoing webhooks carry (003 P, FR-058). ops builds the small data maps; the
// dispatcher in internal/notify signs and sends them. Nothing here holds a secret value or the
// untrusted reason text of an agent.

// EventEmitter hands an event and its data to the outgoing webhooks.
type EventEmitter func(event string, data map[string]any)

type proposalEventAnnouncer struct{ emit EventEmitter }

// NewProposalEventAnnouncer announces every created proposal as the event proposal.created.
func NewProposalEventAnnouncer(emit EventEmitter) ProposalAnnouncer {
	return &proposalEventAnnouncer{emit: emit}
}

func (a *proposalEventAnnouncer) ProposalCreated(baseURL string, v ProposalView) {
	if a == nil || a.emit == nil {
		return
	}
	a.emit("proposal.created", map[string]any{
		"proposalId": v.ID, "action": v.Action, "appId": v.AppID, "app": oneLine(v.AppName, maxNotifyNameRunes),
		"class": v.Class, "summary": oneLine(v.Summary, maxNotifySummary), "tokenName": oneLine(v.CreatedBy.TokenName, maxNotifyNameRunes),
		"expiresAt": v.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z"), "link": approvalsLink(baseURL, v.ID),
	})
}

type multiAnnouncer []ProposalAnnouncer

// MultiAnnouncer tells every announcer (a nil one is skipped).
func MultiAnnouncer(list ...ProposalAnnouncer) ProposalAnnouncer {
	out := make(multiAnnouncer, 0, len(list))
	for _, a := range list {
		if a != nil {
			out = append(out, a)
		}
	}
	return out
}

func (m multiAnnouncer) ProposalCreated(baseURL string, v ProposalView) {
	for _, a := range m {
		a.ProposalCreated(baseURL, v)
	}
}

// CrashloopEventData is the data of the event crashloop.detected.
func CrashloopEventData(c CrashloopNotice) map[string]any {
	name := oneLine(c.AppName, maxNotifyNameRunes)
	if name == "" {
		name = oneLine(c.AppID, maxNotifyNameRunes)
	}
	return map[string]any{"appId": c.AppID, "app": name, "service": oneLine(c.Service, maxNotifyNameRunes), "restarts": c.Restarts, "total": c.Total}
}
