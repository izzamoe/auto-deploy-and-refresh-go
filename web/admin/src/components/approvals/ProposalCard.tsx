"use client";

// One proposal of an agent (003 F, FR-033, FR-035, NFR-015). What the owner decides on is what the
// SERVER rendered (summary + diff). The agent's own reason is shown apart, as plain text in a
// quote block labelled untrusted: it is never rendered as markup or a link. Status, risk class and
// secret fields are icon + text + colour, never colour alone.
import "@/i18n/id/approvals";
import { AlertTriangle, CheckCircle2, Clock, Hourglass, Lock, ShieldAlert, ThumbsUp, XCircle } from "lucide-react";
import type { ComponentType } from "react";
import { Button } from "@/components/ui/button";
import { confirmIntent } from "@/components/common/ConfirmDialog";
import { useI18n } from "@/i18n";
import type { MessageKey } from "@/i18n";
import type { Schemas } from "@/lib/api/client";
import { cn } from "@/lib/utils";

export type Proposal = Schemas["Proposal"];
type Tone = { cls: string; Icon: ComponentType<{ className?: string; "aria-hidden"?: boolean }> };

const STATUS: Record<Proposal["status"], Tone> = {
  pending: { cls: "bg-warning-soft text-warning-soft-foreground", Icon: Hourglass },
  approved: { cls: "bg-info-soft text-info-soft-foreground", Icon: ThumbsUp },
  executed: { cls: "bg-success-soft text-success-soft-foreground", Icon: CheckCircle2 },
  rejected: { cls: "bg-muted text-muted-foreground", Icon: XCircle },
  expired: { cls: "bg-muted text-muted-foreground", Icon: Clock },
  failed: { cls: "bg-danger-soft text-danger-soft-foreground", Icon: AlertTriangle },
};

interface Props {
  proposal: Proposal;
  highlighted?: boolean;
  onApprove: (p: Proposal) => void;
  onReject: (p: Proposal) => void;
}

export function DiffTable({ diff }: { diff: Proposal["diff"] }) {
  const { t } = useI18n();
  if (diff.length === 0) return <p className="text-sm text-muted-foreground">{t("approvals.diff.empty")}</p>;
  const show = (v: string | null | undefined) => (v === null || v === undefined || v === "" ? t("approvals.diff.blank") : v);
  return (
    <div className="overflow-x-auto">
      <table className="w-full min-w-[28rem] border-collapse text-sm" data-testid="proposal-diff">
        <caption className="sr-only">{t("approvals.diff.title")}</caption>
        <thead>
          <tr className="text-left text-muted-foreground">
            <th scope="col" className="px-2 py-1.5 font-medium">{t("approvals.diff.field")}</th>
            <th scope="col" className="px-2 py-1.5 font-medium">{t("approvals.diff.from")}</th>
            <th scope="col" className="px-2 py-1.5 font-medium">{t("approvals.diff.to")}</th>
          </tr>
        </thead>
        <tbody>
          {diff.map((d) => (
            <tr key={d.field} className="border-t border-border align-top">
              <th scope="row" className="px-2 py-1.5 text-left font-mono text-xs font-medium">
                <span className="break-all">{d.field}</span>
                {d.secret && (
                  <span className="ml-2 inline-flex items-center gap-1 rounded-pill bg-warning-soft px-2 py-0.5 font-sans text-xs text-warning-soft-foreground">
                    <Lock aria-hidden className="size-3" />
                    {t("approvals.diff.secret")}
                  </span>
                )}
              </th>
              <td className="break-all px-2 py-1.5 font-mono text-xs text-muted-foreground">{show(d.from)}</td>
              <td className="break-all px-2 py-1.5 font-mono text-xs">{show(d.to)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

export function ProposalCard({ proposal: p, highlighted, onApprove, onReject }: Props) {
  const { t, formatDateTime } = useI18n();
  const tone = STATUS[p.status] ?? STATUS.failed;
  const actionLabel = (`approvals.action.${p.action}` as MessageKey);
  const known = t(actionLabel) !== actionLabel;
  const highest = p.class === "highest";
  const pending = p.status === "pending";
  const headingId = `proposal-${p.proposalId}`;
  return (
    <article
      aria-labelledby={headingId}
      data-testid="proposal"
      data-proposal-id={p.proposalId}
      data-status={p.status}
      data-class={p.class}
      className={cn("space-y-4 rounded-card bg-card p-5 shadow-card", highlighted && "ring-2 ring-ring")}
    >
      <header className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0 space-y-1">
          <h2 id={headingId} className="text-lg font-semibold tracking-tight">
            {known ? t(actionLabel) : p.action}
          </h2>
          <p className="text-sm text-muted-foreground">
            <code className="font-mono text-xs">{p.action}</code>
            {p.appName && <> · {t("approvals.app", { name: p.appName })}</>}
          </p>
          <p className="break-all text-sm text-muted-foreground">
            {t("approvals.by", { name: p.createdBy.tokenName })}
            {p.createdBy.agentName && <> {t("approvals.byAgent", { agent: p.createdBy.agentName })}</>}
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <span className={cn("inline-flex items-center gap-1 rounded-pill px-2.5 py-0.5 text-xs font-medium", highest ? "bg-danger-soft text-danger-soft-foreground" : "bg-warning-soft text-warning-soft-foreground")} data-testid="proposal-class">
            <ShieldAlert aria-hidden className="size-3.5" />
            {t(highest ? "approvals.class.highest" : "approvals.class.high")}
          </span>
          <span className={cn("inline-flex items-center gap-1 rounded-pill px-2.5 py-0.5 text-xs font-medium", tone.cls)} data-testid="proposal-status">
            <tone.Icon aria-hidden className="size-3.5" />
            {t(`approvals.status.${p.status}` as MessageKey)}
          </span>
        </div>
      </header>

      <p className="text-sm">{p.summary}</p>

      <section aria-label={t("approvals.diff.title")} className="space-y-1">
        <h3 className="text-sm font-medium">{t("approvals.diff.title")}</h3>
        <DiffTable diff={p.diff} />
      </section>

      {p.untrustedReason && (
        <figure className="space-y-1 rounded-md border border-border bg-muted/40 p-3" data-testid="proposal-reason">
          <figcaption className="text-xs font-medium text-muted-foreground">{t("approvals.reason.label")}</figcaption>
          <blockquote className="whitespace-pre-wrap break-words text-sm">{p.untrustedReason}</blockquote>
          <p className="text-xs text-muted-foreground">{t("approvals.reason.hint")}</p>
        </figure>
      )}

      <ul className="flex flex-wrap gap-x-6 gap-y-1 text-xs text-muted-foreground">
        <li>{t("approvals.created", { time: formatDateTime(p.createdAt) })}</li>
        {pending && <li>{t("approvals.expires", { time: formatDateTime(p.expiresAt) })}</li>}
        {p.decidedAt && <li>{t("approvals.decided", { time: formatDateTime(p.decidedAt) })}</li>}
        {p.executedAt && <li>{t("approvals.executedAt", { time: formatDateTime(p.executedAt) })}</li>}
        {p.failureCode && <li>{t("approvals.failureCode", { code: p.failureCode })}</li>}
        {p.actionHash && (
          <li className="break-all">
            {t("approvals.hash")}: <code className="font-mono">{p.actionHash.slice(0, 12)}</code>
          </li>
        )}
      </ul>

      {pending && (
        <footer className="flex flex-wrap items-center gap-3">
          <Button type="button" onClick={() => onApprove(p)} {...confirmIntent} data-testid="proposal-approve">
            {t("approvals.approve")}
          </Button>
          <Button type="button" variant="outline" onClick={() => onReject(p)} {...confirmIntent} data-testid="proposal-reject">
            {t("approvals.reject")}
          </Button>
          {highest && <p className="text-xs text-muted-foreground">{t("approvals.class.highestHint")}</p>}
        </footer>
      )}
    </article>
  );
}
