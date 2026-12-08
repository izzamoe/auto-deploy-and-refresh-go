"use client";

// 003 T078 (FR-033, FR-035, FR-036, NFR-015, Q23): the owner decides on the proposals of agents.
// The data is loaded when the page opens, when the tab becomes visible again and on the refresh
// button: no polling and no realtime topic (the WS v3 schema is closed). `?id=` brings one
// proposal to the top (the Telegram message links to it). Only a signed-in session can approve or
// reject; a proposal of the highest class asks for the password again.
import "@/i18n/id/approvals";
import "@/i18n/id/errors003"; // 003 error codes this page can show (SC-007d: not in core)
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { RefreshCw } from "lucide-react";
import { useSearchParams } from "next/navigation";
import { Suspense, useEffect, useMemo, useRef, useState } from "react";
import { ProposalCard } from "@/components/approvals/ProposalCard";
import type { Proposal } from "@/components/approvals/ProposalCard";
import { ConfirmDialog } from "@/components/common/ConfirmDialog";
import { Notice, useNotice } from "@/components/common/Notice";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useI18n } from "@/i18n";
import { api, describeError } from "@/lib/api/client";
import { cn } from "@/lib/utils";

const PROPOSALS_KEY = ["proposals"] as const;
type Decision = { kind: "approve" | "reject"; proposal: Proposal };

/** Pending first (the ones that wait for the owner), then the newest. */
export function sortProposals(list: readonly Proposal[], focusId: string | null): Proposal[] {
  const rank = (p: Proposal) => (p.proposalId === focusId ? 0 : p.status === "pending" ? 1 : 2);
  return [...list].sort((a, b) => rank(a) - rank(b) || Date.parse(b.createdAt) - Date.parse(a.createdAt));
}

function ApprovalsView() {
  const i18n = useI18n();
  const { t } = i18n;
  const focusId = useSearchParams().get("id");
  const qc = useQueryClient();
  const { notice, success, clear } = useNotice();
  const [decision, setDecision] = useState<Decision | null>(null);
  const [password, setPassword] = useState("");
  const [dialogError, setDialogError] = useState("");

  // Loaded on open, when the tab turns visible again (focus) and by the button: never polled.
  const list = useQuery({
    queryKey: PROPOSALS_KEY,
    queryFn: ({ signal }) => api.listProposals({}, { signal }),
    refetchOnWindowFocus: true,
    staleTime: 0,
  });
  const proposals = useMemo(() => sortProposals(list.data?.proposals ?? [], focusId), [list.data, focusId]);
  const focused = useRef<HTMLDivElement | null>(null);
  const found = focusId !== null && proposals.some((p) => p.proposalId === focusId);
  useEffect(() => {
    if (found) focused.current?.scrollIntoView?.({ block: "start" });
  }, [found]);

  const close = () => {
    setDecision(null);
    setPassword("");
    setDialogError("");
  };
  const decide = useMutation({
    mutationFn: ({ kind, proposal }: Decision) =>
      kind === "approve" ? api.approveProposal(proposal.proposalId, proposal.class === "highest" ? { password } : undefined) : api.rejectProposal(proposal.proposalId),
    onSuccess: (_data, { kind }) => {
      close();
      success(t(kind === "approve" ? "approvals.approve.done" : "approvals.reject.done"));
      void qc.invalidateQueries({ queryKey: PROPOSALS_KEY });
    },
    onError: (err) => {
      setDialogError(describeError(err, i18n));
      void qc.invalidateQueries({ queryKey: PROPOSALS_KEY }); // the state may have moved (expired, decided elsewhere)
    },
  });

  const needsPassword = decision?.kind === "approve" && decision.proposal.class === "highest";
  const confirm = () => {
    if (!decision) return;
    if (needsPassword && password === "") {
      setDialogError(t("approvals.password.required"));
      return;
    }
    setDialogError("");
    decide.mutate(decision);
  };

  return (
    <div className="space-y-4" data-testid="approvals-page">
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-card bg-card p-5 shadow-card">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">{t("approvals.title")}</h1>
          <p className="text-sm text-muted-foreground">{t("approvals.subtitle")}</p>
        </div>
        <Button type="button" variant="outline" onClick={() => void list.refetch()} disabled={list.isFetching}>
          <RefreshCw aria-hidden="true" className={cn(list.isFetching && "motion-safe:animate-spin")} />
          {t("common.refresh")}
        </Button>
      </div>

      <Notice notice={notice} onDismiss={clear} />

      {focusId && list.isSuccess && !found && (
        <p role="alert" className="rounded-card bg-card p-4 text-sm shadow-card" data-testid="approvals-not-found">
          {t("approvals.notFound")}
        </p>
      )}

      <section aria-label={t("approvals.list")} aria-busy={list.isFetching} className="space-y-4">
        {list.isPending ? (
          <div className="space-y-2">
            <Skeleton className="h-32" />
            <Skeleton className="h-32" />
          </div>
        ) : list.isError ? (
          <div role="alert" className="space-y-3 rounded-card bg-card p-5 shadow-card">
            <p>{t("approvals.loadError")}</p>
            <p className="text-sm text-muted-foreground">{describeError(list.error, i18n)}</p>
            <Button type="button" onClick={() => void list.refetch()}>
              {t("common.retry")}
            </Button>
          </div>
        ) : proposals.length === 0 ? (
          <div className="space-y-1 rounded-card bg-card p-5 shadow-card" data-testid="approvals-empty">
            <p className="font-medium">{t("approvals.empty.title")}</p>
            <p className="text-sm text-muted-foreground">{t("approvals.empty.body")}</p>
          </div>
        ) : (
          <>
            <p className="text-sm text-muted-foreground" aria-live="polite">
              {t("approvals.count", { n: proposals.length })}
            </p>
            {proposals.map((p) => (
              <div key={p.proposalId} ref={p.proposalId === focusId ? focused : undefined}>
                <ProposalCard
                  proposal={p}
                  highlighted={p.proposalId === focusId}
                  onApprove={(x) => setDecision({ kind: "approve", proposal: x })}
                  onReject={(x) => setDecision({ kind: "reject", proposal: x })}
                />
              </div>
            ))}
          </>
        )}
      </section>

      {decision && (
        <ConfirmDialog
          open
          onOpenChange={(open) => {
            if (!open) close();
          }}
          title={t(decision.kind === "approve" ? "approvals.approve.title" : "approvals.reject.title")}
          body={t(decision.kind === "approve" ? (needsPassword ? "approvals.approve.highest" : "approvals.approve.body") : "approvals.reject.body")}
          confirmLabel={t(decision.kind === "approve" ? "approvals.approve.confirm" : "approvals.reject.confirm")}
          confirmVariant={decision.kind === "approve" ? "default" : "destructive"}
          busy={decide.isPending}
          onConfirm={confirm}
        >
          {needsPassword && (
            <div className="space-y-1">
              <label htmlFor="approval-password" className="text-sm font-medium">
                {t("approvals.password")}
              </label>
              <input
                id="approval-password"
                type="password"
                autoComplete="current-password"
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    confirm();
                  }
                }}
                className="h-10 w-full rounded-md border border-input bg-background px-3 text-sm"
                data-testid="approval-password"
              />
            </div>
          )}
          {dialogError && (
            <p role="alert" className="text-sm text-danger-soft-foreground" data-testid="approval-error">
              {dialogError}
            </p>
          )}
        </ConfirmDialog>
      )}
    </div>
  );
}

export default function ApprovalsPage() {
  return (
    <Suspense fallback={null}>
      <ApprovalsView />
    </Suspense>
  );
}
