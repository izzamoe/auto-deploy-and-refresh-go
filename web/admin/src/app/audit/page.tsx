"use client";

// 003 T044 (FR-019, NFR-015): the persistent audit, newest first, filtered by app, paged by the
// server cursor ("load more"). Loaded when the page opens and on the refresh button; no
// realtime topic (the WS v3 schema is closed). Outcome = icon + text + colour, never colour alone.
import "@/i18n/id/audit";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { CheckCircle2, ChevronDown, RefreshCw, ShieldAlert, XCircle } from "lucide-react";
import type { ComponentType } from "react";
import { useState } from "react";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useI18n } from "@/i18n";
import type { MessageKey } from "@/i18n";
import { apiFetch, api, describeError } from "@/lib/api/client";
import type { Ok, Schemas } from "@/lib/api/client";
import { queryKeys } from "@/lib/query";
import { cn } from "@/lib/utils";

export const AUDIT_PAGE_SIZE = 50;

type Entry = Schemas["AuditEntry"];
type Tone = { cls: string; Icon: ComponentType<{ className?: string; "aria-hidden"?: boolean }> };

const OUTCOMES: Record<Entry["outcome"], Tone> = {
  ok: { cls: "bg-success-soft text-success-soft-foreground", Icon: CheckCircle2 },
  denied: { cls: "bg-warning-soft text-warning-soft-foreground", Icon: ShieldAlert },
  failed: { cls: "bg-danger-soft text-danger-soft-foreground", Icon: XCircle },
};
const ACTORS = new Set(["session", "token", "deploy_token", "system", "anonymous"]);

function listAudit(appId: string, cursor: string | undefined, signal: AbortSignal) {
  return apiFetch<Ok<"listAudit">>("/audit", { query: { appId: appId || undefined, limit: AUDIT_PAGE_SIZE, cursor }, signal });
}

function AuditRow({ entry, appName }: { entry: Entry; appName: (id: string) => string }) {
  const { t, formatDateTime } = useI18n();
  const tone = OUTCOMES[entry.outcome] ?? OUTCOMES.failed;
  const actor = ACTORS.has(entry.actorKind) ? t(`audit.actor.${entry.actorKind}` as MessageKey) : entry.actorKind;
  const who = entry.tokenName || entry.tokenId || entry.userId;
  return (
    <tr className="border-t border-border align-top" data-testid="audit-row">
      <td className="whitespace-nowrap px-3 py-3">
        <time dateTime={entry.at}>{formatDateTime(entry.at)}</time>
      </td>
      <td className="px-3 py-3">
        <div className="font-medium">{actor}</div>
        {who && <div className="break-all text-muted-foreground">{who}</div>}
        {entry.agentName && <div className="break-all text-muted-foreground">{t("audit.actor.agent", { name: entry.agentName })}</div>}
      </td>
      <td className="px-3 py-3">
        <code className="break-all font-mono text-xs">{entry.event}</code>
      </td>
      <td className="px-3 py-3">
        {entry.appId && <div>{appName(entry.appId)}</div>}
        {entry.target && entry.target !== entry.appId && <div className="break-all text-muted-foreground">{entry.target}</div>}
      </td>
      <td className="px-3 py-3">
        <span className={cn("inline-flex items-center gap-1 rounded-pill px-2.5 py-0.5 text-xs font-medium", tone.cls)} data-outcome={entry.outcome}>
          <tone.Icon aria-hidden className="size-3.5" />
          {t(`audit.outcome.${entry.outcome}` as MessageKey)}
        </span>
        {entry.failureCode && <div className="mt-1 text-xs text-muted-foreground">{t("audit.outcome.code", { code: entry.failureCode })}</div>}
      </td>
      <td className="px-3 py-3">
        {entry.requestId && <code className="break-all font-mono text-xs text-muted-foreground">{entry.requestId}</code>}
      </td>
    </tr>
  );
}

export default function AuditPage() {
  const i18n = useI18n();
  const { t } = i18n;
  const [appId, setAppId] = useState("");

  const apps = useQuery({ queryKey: queryKeys.apps, queryFn: ({ signal }) => api.listApps({ signal }), refetchOnWindowFocus: false });
  const names = new Map((apps.data?.apps ?? []).map((a) => [a.id, a.name] as const));
  const appName = (id: string) => names.get(id) ?? id;

  const audit = useInfiniteQuery({
    queryKey: ["audit", { appId }] as const,
    queryFn: ({ pageParam, signal }) => listAudit(appId, pageParam, signal),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextCursor ?? undefined,
    refetchOnWindowFocus: false,
  });

  const entries = audit.data?.pages.flatMap((p) => p.entries) ?? [];
  const heads: MessageKey[] = ["audit.col.at", "audit.col.actor", "audit.col.event", "audit.col.target", "audit.col.outcome", "audit.col.request"];

  return (
    <div className="space-y-4" data-testid="audit-page">
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-card bg-card p-5 shadow-card">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">{t("audit.title")}</h1>
          <p className="text-sm text-muted-foreground">{t("audit.subtitle")}</p>
        </div>
        <div className="flex flex-wrap items-center gap-3">
          <label htmlFor="audit-app" className="text-sm text-muted-foreground">
            {t("audit.filter.app")}
          </label>
          <select id="audit-app" value={appId} onChange={(e) => setAppId(e.target.value)} className="h-9 rounded-md border border-input bg-background px-2 text-sm" data-testid="audit-app-filter">
            <option value="">{t("audit.filter.allApps")}</option>
            {(apps.data?.apps ?? []).map((a) => (
              <option key={a.id} value={a.id}>
                {a.name}
              </option>
            ))}
          </select>
          <Button type="button" variant="outline" onClick={() => void audit.refetch()} disabled={audit.isFetching}>
            <RefreshCw aria-hidden="true" className={cn(audit.isFetching && "motion-safe:animate-spin")} />
            {t("common.refresh")}
          </Button>
        </div>
      </div>

      <section className="rounded-card bg-card p-4 shadow-card" aria-busy={audit.isFetching}>
        {audit.isPending ? (
          <div className="space-y-2">
            <Skeleton className="h-10" />
            <Skeleton className="h-10" />
            <Skeleton className="h-10" />
          </div>
        ) : audit.isError && entries.length === 0 ? (
          <div role="alert" className="space-y-3 p-2">
            <p>{t("audit.loadError")}</p>
            <p className="text-sm text-muted-foreground">{describeError(audit.error, i18n)}</p>
            <Button type="button" onClick={() => void audit.refetch()}>
              {t("common.retry")}
            </Button>
          </div>
        ) : entries.length === 0 ? (
          <div className="space-y-1 p-2" data-testid="audit-empty">
            <p className="font-medium">{t("audit.empty.title")}</p>
            <p className="text-sm text-muted-foreground">{t("audit.empty.body")}</p>
          </div>
        ) : (
          <>
            <div className="overflow-x-auto">
              <table className="w-full min-w-[56rem] border-collapse text-sm" data-testid="audit-table">
                <caption className="sr-only">{t("audit.table")}</caption>
                <thead>
                  <tr className="text-left text-muted-foreground">
                    {heads.map((h) => (
                      <th key={h} scope="col" className="px-3 py-2 font-medium">
                        {t(h)}
                      </th>
                    ))}
                  </tr>
                </thead>
                <tbody>
                  {entries.map((e) => (
                    <AuditRow key={e.id} entry={e} appName={appName} />
                  ))}
                </tbody>
              </table>
            </div>
            <div className="flex flex-col items-center justify-between gap-3 pt-4 sm:flex-row">
              <p className="text-sm text-muted-foreground" aria-live="polite">
                {t("audit.count", { n: entries.length })}
              </p>
              {audit.hasNextPage ? (
                <Button type="button" variant="outline" size="sm" onClick={() => void audit.fetchNextPage()} disabled={audit.isFetchingNextPage} data-testid="audit-more">
                  <ChevronDown aria-hidden="true" />
                  {t("audit.loadMore")}
                </Button>
              ) : (
                <p className="text-sm text-muted-foreground">
                  {t("audit.end")}
                </p>
              )}
            </div>
            {audit.isError && <p role="alert" className="pt-2 text-sm">{describeError(audit.error, i18n)}</p>}
          </>
        )}
      </section>
    </div>
  );
}
