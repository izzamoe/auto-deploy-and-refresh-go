// 'audit' messages (English). Loaded only when the English UI is needed: ../id/audit.ts
// registers this module's loader (002 T072, FR-029). Same keys as the id namespace (typed).
import type { idAudit } from "../id/audit";

export const enAudit: Record<keyof typeof idAudit, string> = {
  "audit.title": "Audit",
  "audit.subtitle": "A permanent record of every change and refusal: who, when, from where, and the outcome.",
  "audit.filter.app": "App",
  "audit.filter.allApps": "All apps",
  "audit.table": "Audit records, newest first",
  "audit.col.at": "Time",
  "audit.col.actor": "Actor",
  "audit.col.event": "Event",
  "audit.col.target": "App / target",
  "audit.col.outcome": "Outcome",
  "audit.col.request": "Request ID",
  "audit.actor.session": "Admin session",
  "audit.actor.token": "API token",
  "audit.actor.deploy_token": "Deploy token",
  "audit.actor.system": "System",
  "audit.actor.anonymous": "Anonymous",
  "audit.actor.agent": "Agent: {name}",
  "audit.outcome.ok": "Succeeded",
  "audit.outcome.denied": "Denied",
  "audit.outcome.failed": "Failed",
  "audit.outcome.code": "Code: {code}",
  "audit.loadMore": "Load more",
  "audit.end": "No older records.",
  "audit.count": "{n} records shown",
  "audit.count.one": "{n} record shown",
  "audit.loadError": "The audit records could not be loaded.",
  "audit.empty.title": "No audit records yet",
  "audit.empty.body": "Configuration changes, deploys and refused access are recorded here.",
};
