"use client";

import "@/i18n/id/settings";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import type { FormEvent } from "react";
import { ConfirmDialog, confirmIntent } from "@/components/common/ConfirmDialog";
import { Notice, useNotice } from "@/components/common/Notice";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Skeleton } from "@/components/ui/skeleton";
import { useI18n } from "@/i18n";
import type { MessageKey } from "@/i18n";
import { api, describeError } from "@/lib/api/client";
import type { Body, Schemas } from "@/lib/api/client";
import { useTopic } from "@/lib/events/provider";
import { liveQueryOptions, queryKeys } from "@/lib/query";
import { SettingsConflict } from "./GitHubSettings";

type Config = Schemas["GitLabConfig"];
type Update = Body<"saveGitLabConfig">;

/** Empty (= keep the current URL) or an absolute http(s) URL. The server validates again. */
export function isValidBaseUrl(raw: string): boolean {
  const v = raw.trim();
  if (v === "") return true;
  try {
    const u = new URL(v);
    return (u.protocol === "http:" || u.protocol === "https:") && u.host !== "";
  } catch {
    return false;
  }
}

/**
 * GitLab instance URL + token (003). The server never returns the token, only whether one is
 * set and where it comes from. An empty token input keeps the stored token; "remove" is an
 * explicit, confirmed `clearToken: true`.
 */
function GitLabForm({ cfg }: { cfg: Config }) {
  const i18n = useI18n();
  const { t } = i18n;
  const client = useQueryClient();
  const { notice, success, error, clear } = useNotice();
  const [baseUrl, setBaseUrl] = useState(cfg.baseUrl);
  const [token, setToken] = useState("");
  const [urlError, setUrlError] = useState("");
  const [confirmOpen, setConfirmOpen] = useState(false);

  // 002 T058 (like Telegram): an untouched form follows a change saved elsewhere; a form with
  // unsaved input keeps it and says so.
  const base = useRef(cfg);
  const [conflict, setConflict] = useState(false);
  useEffect(() => {
    const b = base.current;
    if (cfg === b) return;
    if (baseUrl !== b.baseUrl || token !== "") {
      setConflict(true);
      return;
    }
    base.current = cfg;
    setBaseUrl(cfg.baseUrl);
  }, [cfg]); // eslint-disable-line react-hooks/exhaustive-deps
  const reload = () => {
    base.current = cfg;
    setBaseUrl(cfg.baseUrl);
    setToken("");
    setUrlError("");
    setConflict(false);
  };

  const save = useMutation({
    mutationFn: (body: Update) => api.saveGitLab(body),
    onSuccess: (res, body) => {
      const next: Config = { baseUrl: res.baseUrl, tokenSet: res.tokenSet, tokenSource: res.tokenSource };
      base.current = next; // our own save is not a conflict
      setConflict(false);
      client.setQueryData(queryKeys.gitlab, next);
      setBaseUrl(next.baseUrl);
      setToken("");
      setConfirmOpen(false);
      success(t(body.clearToken ? "gitlab.cleared" : "gitlab.saved"));
    },
    onError: (err) => {
      setConfirmOpen(false);
      error(describeError(err, i18n));
    },
  });

  function submit(e: FormEvent) {
    e.preventDefault();
    clear();
    if (!isValidBaseUrl(baseUrl)) {
      setUrlError(t("gitlab.baseUrl.invalid"));
      return;
    }
    setUrlError("");
    // Blank base URL / token = keep (omitted). The token is sent only when one was typed.
    save.mutate({
      ...(baseUrl.trim() ? { baseUrl: baseUrl.trim() } : {}),
      ...(token.trim() ? { token: token.trim() } : {}),
    });
  }

  return (
    <div className="space-y-4" data-testid="gitlab-settings">
      <div className="rounded-card bg-card p-5 shadow-card">
        <h1 className="text-2xl font-semibold tracking-tight">{t("gitlab.title")}</h1>
        <p className="max-w-prose text-sm text-muted-foreground">{t("gitlab.subtitle")}</p>
      </div>

      <Notice notice={notice} onDismiss={clear} />
      {conflict && <SettingsConflict onReload={reload} />}

      <form onSubmit={submit} noValidate className="space-y-5 rounded-card bg-card p-6 shadow-card">
        <div className="rounded-2xl bg-secondary p-4 text-sm" data-testid="gitlab-status">
          <p className="font-medium">{cfg.tokenSet ? t("gitlab.status.set") : t("gitlab.status.none")}</p>
          {cfg.tokenSet && <p className="text-muted-foreground">{t("gitlab.source", { source: t(`gitlab.source.${cfg.tokenSource}` as MessageKey) })}</p>}
        </div>

        <div className="grid gap-1.5">
          <Label htmlFor="gl-base-url">{t("gitlab.baseUrl")}</Label>
          <Input
            id="gl-base-url"
            name="baseUrl"
            type="url"
            inputMode="url"
            autoComplete="off"
            spellCheck={false}
            placeholder="https://gitlab.com"
            value={baseUrl}
            onChange={(e) => setBaseUrl(e.target.value)}
            aria-invalid={urlError ? true : undefined}
            aria-describedby={urlError ? "gl-base-url-error gl-base-url-hint" : "gl-base-url-hint"}
          />
          {urlError && (
            <p id="gl-base-url-error" role="alert" className="text-sm text-danger-soft-foreground">
              {urlError}
            </p>
          )}
          <p id="gl-base-url-hint" className="text-sm text-muted-foreground">
            {t("gitlab.baseUrl.hint")}
          </p>
        </div>

        <div className="grid gap-1.5">
          <Label htmlFor="gl-token">{t("gitlab.token")}</Label>
          <Input
            id="gl-token"
            name="token"
            type="password"
            autoComplete="off"
            spellCheck={false}
            value={token}
            onChange={(e) => setToken(e.target.value)}
            aria-describedby="gl-token-hint"
          />
          <p id="gl-token-hint" className="text-sm text-muted-foreground">
            {t("gitlab.token.hint")}
          </p>
        </div>

        <div className="flex flex-col-reverse gap-3 sm:flex-row sm:justify-between">
          <Button type="button" variant="destructive" disabled={!cfg.tokenSet || save.isPending} {...confirmIntent} onClick={() => setConfirmOpen(true)}>
            {t("gitlab.clear")}
          </Button>
          <Button type="submit" disabled={save.isPending}>
            {t("gitlab.save")}
          </Button>
        </div>
      </form>

      <ConfirmDialog
        open={confirmOpen}
        onOpenChange={setConfirmOpen}
        title={t("gitlab.clear.title")}
        body={t("gitlab.clear.body")}
        confirmLabel={t("gitlab.clear.confirm")}
        busy={save.isPending}
        onConfirm={() => save.mutate({ clearToken: true })}
      />
    </div>
  );
}

export function GitLabSettings() {
  const i18n = useI18n();
  const { t } = i18n;
  const fresh = useTopic("settings");
  const config = useQuery({ queryKey: queryKeys.gitlab, queryFn: ({ signal }) => api.getGitLab({ signal }), refetchOnWindowFocus: false, ...liveQueryOptions(fresh) });

  if (config.isPending) return <Skeleton className="h-64 rounded-card" />;
  if (config.isError) {
    return (
      <div role="alert" className="space-y-3 rounded-card bg-card p-6 shadow-card">
        <p>{t("gitlab.loadError")}</p>
        <p className="text-sm text-muted-foreground">{describeError(config.error, i18n)}</p>
        <Button type="button" onClick={() => void config.refetch()}>
          {t("common.retry")}
        </Button>
      </div>
    );
  }
  return <GitLabForm cfg={config.data} />;
}
