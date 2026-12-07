"use client";

import "@/i18n/id/account";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import type { FormEvent } from "react";
import { ConfirmDialog, confirmIntent } from "@/components/common/ConfirmDialog";
import { CopyableSnippet } from "@/components/common/CopyableSnippet";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Skeleton } from "@/components/ui/skeleton";
import { useI18n } from "@/i18n";
import { api, describeError } from "@/lib/api/client";
import type { Schemas } from "@/lib/api/client";
import { useTopic } from "@/lib/events/provider";
import { liveQueryOptions, queryKeys } from "@/lib/query";

type Token = Schemas["ApiToken"];
type Scope = Schemas["Scope"];
type CreateBody = Schemas["ApiTokenCreateRequest"];

/** The closed scope set (FR-002), in contract order. */
const SCOPES: readonly Scope[] = ["apps:read", "logs:read", "deploy", "config:write", "secrets:write", "dangerous", "audit:read"];
/** Scopes shown with a warning (FR-006). */
const RISKY: ReadonlySet<Scope> = new Set<Scope>(["secrets:write", "dangerous"]);
const DEFAULT_EXPIRY_DAYS = 30;

/**
 * API tokens (FR-014; 003 FR-006/FR-007). The full value (`adt_...`) exists only in this
 * component's state right after creating: it is shown once with a copy button and dropped when
 * dismissed (and the mutation result is reset), so the list - and the query cache - only ever
 * hold the prefix. Choosing scopes (opt-in section) creates a scoped token for some apps with an
 * expiry; without scopes the server still creates a full-access legacy token in this release
 * (LEGACY_TOKEN_CREATE), which the form warns about.
 */
export function TokensCard({ onMessage }: { onMessage: (kind: "success" | "error", text: string) => void }) {
  const i18n = useI18n();
  const { t, formatDateTime } = i18n;
  const client = useQueryClient();
  const [name, setName] = useState("");
  const [fresh, setFresh] = useState<{ name: string; token: string } | null>(null);
  const [revoking, setRevoking] = useState<Token | null>(null);
  const [limitOpen, setLimitOpen] = useState(false);
  const [scopes, setScopes] = useState<Scope[]>([]);
  const [allApps, setAllApps] = useState(true);
  const [appIds, setAppIds] = useState<string[]>([]);
  const [days, setDays] = useState(String(DEFAULT_EXPIRY_DAYS));

  // 002 T058: kept current by topic account (account.changed{tokens} from other sessions).
  const accountFresh = useTopic("account");
  const list = useQuery({ queryKey: queryKeys.tokens, queryFn: ({ signal }) => api.listTokens({ signal }), refetchOnWindowFocus: false, ...liveQueryOptions(accountFresh) });
  // The app list is needed only to restrict a token to some apps: loaded when the section opens.
  const apps = useQuery({ queryKey: queryKeys.apps, queryFn: ({ signal }) => api.listApps({ signal }), enabled: limitOpen, refetchOnWindowFocus: false });

  const create = useMutation({
    mutationFn: (body: CreateBody) => api.createToken(body),
    onSuccess: (res) => {
      setFresh({ name: res.name, token: res.token });
      setName("");
      setScopes([]);
      setAppIds([]);
      setAllApps(true);
      setDays(String(DEFAULT_EXPIRY_DAYS));
      onMessage("success", t("account.tokens.created"));
      void client.invalidateQueries({ queryKey: queryKeys.tokens });
    },
    onError: (err) => onMessage("error", describeError(err, i18n)),
  });
  const revoke = useMutation({
    mutationFn: (tok: Token) => api.revokeToken(tok.id),
    onSuccess: () => {
      setRevoking(null);
      onMessage("success", t("account.tokens.revokedDone"));
      void client.invalidateQueries({ queryKey: queryKeys.tokens });
    },
    onError: (err) => {
      setRevoking(null);
      onMessage("error", describeError(err, i18n));
    },
  });

  const scoped = scopes.length > 0;
  const daysNum = Number(days);
  const daysValid = Number.isInteger(daysNum) && daysNum >= 1 && daysNum <= 90;
  const appsValid = allApps || appIds.length > 0;
  const canSubmit = name.trim() !== "" && !create.isPending && (!scoped || (daysValid && appsValid));

  function submit(e: FormEvent) {
    e.preventDefault();
    const value = name.trim();
    if (!value || !canSubmit) return;
    // No scope chosen: the v1 body (a legacy token while the server allows it).
    create.mutate(scoped ? { name: value, scopes, appIds: allApps ? ["*"] : appIds, expiresInDays: daysNum } : { name: value });
  }
  function dismiss() {
    setFresh(null);
    create.reset(); // drop the full token from the mutation state as well
  }
  function toggle<T>(set: T[], v: T, on: boolean): T[] {
    return on ? (set.includes(v) ? set : [...set, v]) : set.filter((x) => x !== v);
  }

  const tokens = list.data?.tokens ?? [];
  const appList = apps.data?.apps ?? [];

  function access(tok: Token) {
    if (tok.kind !== "scoped") {
      return (
        <span data-testid={`token-access-${tok.id}`}>
          <span className="font-medium text-warning-soft-foreground">{t("account.tokens.access.legacy")}</span>
          {!tok.revokedAt && <span className="block text-xs text-muted-foreground">{t("account.tokens.access.replace")}</span>}
        </span>
      );
    }
    const ids = tok.appIds ?? [];
    const where = ids.includes("*") ? t("account.tokens.access.allApps") : t("account.tokens.access.apps", { count: String(ids.length) });
    const expired = tok.expiresAt ? new Date(tok.expiresAt).getTime() <= Date.now() : false;
    return (
      <span data-testid={`token-access-${tok.id}`}>
        <span className="font-mono text-xs">{(tok.scopes ?? []).join(", ")}</span>
        <span className="block text-xs text-muted-foreground">
          {where}
          {tok.expiresAt ? ` · ${expired ? t("account.tokens.expired") : t("account.tokens.expires", { time: formatDateTime(tok.expiresAt) })}` : ""}
        </span>
      </span>
    );
  }

  return (
    <section aria-labelledby="tok-title" className="space-y-4 rounded-card bg-card p-6 shadow-card" data-testid="tokens-card">
      <div>
        <h2 id="tok-title" className="text-lg font-semibold">
          {t("account.tokens.title")}
        </h2>
        <p className="text-sm text-muted-foreground">{t("account.tokens.body")}</p>
      </div>

      {fresh && (
        <div className="space-y-3 rounded-2xl bg-warning-soft p-4" data-testid="token-fresh">
          <p role="alert" className="text-sm text-warning-soft-foreground">
            {t("account.tokens.once")}
          </p>
          <CopyableSnippet label={`${t("account.tokens.value")} · ${fresh.name}`} code={fresh.token} testId="token-fresh-value" />
          <Button type="button" onClick={dismiss}>
            {t("account.tokens.dismiss")}
          </Button>
        </div>
      )}

      <form onSubmit={submit} className="space-y-3">
        <div className="flex flex-wrap items-end gap-3">
          <div className="grid min-w-48 flex-1 gap-1.5">
            <Label htmlFor="tok-name">{t("account.tokens.name")}</Label>
            <Input id="tok-name" autoComplete="off" maxLength={64} required value={name} onChange={(e) => setName(e.target.value)} />
          </div>
          <Button type="submit" disabled={!canSubmit}>
            {t("account.tokens.create")}
          </Button>
        </div>

        <details className="rounded-2xl border border-border p-3" data-testid="token-limit" open={limitOpen} onToggle={(e) => setLimitOpen(e.currentTarget.open)}>
          <summary className="cursor-pointer text-sm font-medium">{t("account.tokens.scopes.summary")}</summary>
          <div className="mt-3 space-y-4">
            <fieldset className="space-y-2">
              <legend className="text-sm font-medium">{t("account.tokens.scopes.legend")}</legend>
              {SCOPES.map((s) => {
                const id = `tok-scope-${s.replace(":", "-")}`;
                const checked = scopes.includes(s);
                return (
                  <div key={s} className="flex items-start gap-2">
                    <input id={id} type="checkbox" className="mt-1 size-4" checked={checked} aria-describedby={RISKY.has(s) ? `${id}-warn` : undefined} onChange={(e) => setScopes(toggle(scopes, s, e.target.checked))} />
                    <div>
                      <label htmlFor={id} className="text-sm">
                        {t(`account.tokens.scope.${s}`)}
                      </label>
                      {RISKY.has(s) && (
                        <p id={`${id}-warn`} className="text-xs text-warning-soft-foreground" data-testid={`${id}-warn`}>
                          {t("account.tokens.scopeWarn")}
                        </p>
                      )}
                    </div>
                  </div>
                );
              })}
            </fieldset>

            <fieldset className="space-y-2" disabled={!scoped}>
              <legend className="text-sm font-medium">{t("account.tokens.apps.legend")}</legend>
              <div className="flex flex-wrap gap-4 text-sm">
                <label className="flex items-center gap-2">
                  <input type="radio" name="tok-apps" className="size-4" checked={allApps} onChange={() => setAllApps(true)} />
                  {t("account.tokens.apps.all")}
                </label>
                <label className="flex items-center gap-2">
                  <input type="radio" name="tok-apps" className="size-4" checked={!allApps} onChange={() => setAllApps(false)} />
                  {t("account.tokens.apps.selected")}
                </label>
              </div>
              {!allApps &&
                (apps.isPending ? (
                  <p className="text-sm text-muted-foreground">{t("account.tokens.apps.loading")}</p>
                ) : appList.length === 0 ? (
                  <p className="text-sm text-muted-foreground">{t("account.tokens.apps.none")}</p>
                ) : (
                  <div className="grid gap-1">
                    {appList.map((a) => (
                      <label key={a.id} className="flex items-center gap-2 text-sm">
                        <input type="checkbox" className="size-4" checked={appIds.includes(a.id)} onChange={(e) => setAppIds(toggle(appIds, a.id, e.target.checked))} />
                        {a.name}
                      </label>
                    ))}
                  </div>
                ))}
              {scoped && !appsValid && (
                <p role="alert" className="text-sm text-destructive">
                  {t("account.tokens.appsRequired")}
                </p>
              )}
            </fieldset>

            <div className="grid max-w-48 gap-1.5">
              <Label htmlFor="tok-days">{t("account.tokens.expiry")}</Label>
              <Input id="tok-days" type="number" inputMode="numeric" min={1} max={90} disabled={!scoped} aria-invalid={scoped && !daysValid} value={days} onChange={(e) => setDays(e.target.value)} />
            </div>
          </div>
        </details>

        {!scoped && (
          <p className="text-sm text-muted-foreground" data-testid="token-legacy-warn">
            {t("account.tokens.legacyWarn")}
          </p>
        )}
      </form>

      {list.isPending ? (
        <Skeleton className="h-16" />
      ) : list.isError ? (
        <div role="alert" className="space-y-2 text-sm">
          <p>{t("account.tokens.loadError")}</p>
          <p className="text-muted-foreground">{describeError(list.error, i18n)}</p>
          <Button type="button" size="sm" onClick={() => void list.refetch()}>
            {t("common.retry")}
          </Button>
        </div>
      ) : tokens.length === 0 ? (
        <p className="text-sm text-muted-foreground" data-testid="tokens-empty">
          {t("account.tokens.empty")}
        </p>
      ) : (
        <div className="overflow-x-auto">
          <table className="w-full min-w-[40rem] border-collapse text-sm" data-testid="tokens-table">
            <caption className="sr-only">{t("account.tokens.list")}</caption>
            <thead>
              <tr className="text-left text-muted-foreground">
                {(["name", "prefix", "access", "created", "lastUsed", "status", "actions"] as const).map((c) => (
                  <th key={c} scope="col" className="px-3 py-2 font-medium">
                    {t(`account.tokens.col.${c}`)}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody>
              {tokens.map((tok) => (
                <tr key={tok.id} className="border-t border-border" data-testid={`token-${tok.id}`}>
                  <th scope="row" className="px-3 py-3 text-left font-medium">
                    {tok.name}
                  </th>
                  <td className="px-3 py-3 font-mono">{tok.prefix}…</td>
                  <td className="px-3 py-3">{access(tok)}</td>
                  <td className="whitespace-nowrap px-3 py-3">{formatDateTime(tok.createdAt)}</td>
                  <td className="whitespace-nowrap px-3 py-3">{tok.lastUsedAt ? formatDateTime(tok.lastUsedAt) : t("account.tokens.never")}</td>
                  <td className="px-3 py-3">{tok.revokedAt ? t("account.tokens.revokedAt", { time: formatDateTime(tok.revokedAt) }) : t("account.tokens.active")}</td>
                  <td className="px-3 py-3">
                    {!tok.revokedAt && (
                      <Button type="button" size="sm" variant="outline" aria-label={t("account.tokens.revokeFor", { name: tok.name })} {...confirmIntent} onClick={() => setRevoking(tok)}>
                        {t("account.tokens.revoke")}
                      </Button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      <ConfirmDialog
        open={revoking !== null}
        onOpenChange={(open) => {
          if (!open) setRevoking(null);
        }}
        title={t("account.tokens.revokeTitle", { name: revoking?.name ?? "" })}
        body={t("account.tokens.revokeBody")}
        confirmLabel={t("account.tokens.revokeConfirm")}
        busy={revoke.isPending}
        onConfirm={() => revoking && revoke.mutate(revoking)}
      />
    </section>
  );
}
