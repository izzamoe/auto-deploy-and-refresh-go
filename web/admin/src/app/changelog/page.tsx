"use client";

// Addendum 003-C (FR-C02, FR-C03, NFR-C02): the release notes of the running build, newest
// first, a card per version, the installed one marked, loaded in pages ("load more").
import "@/i18n/id/changelog";
import { ChevronDown } from "lucide-react";
import { ChangelogCard } from "@/components/changelog/ChangelogCard";
import { useChangelog } from "@/components/changelog/useChangelog";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useI18n } from "@/i18n";
import { describeError } from "@/lib/api/client";

export default function ChangelogPage() {
  const i18n = useI18n();
  const { t } = i18n;
  const log = useChangelog();
  const entries = log.data?.pages.flatMap((p) => p.entries) ?? [];

  return (
    <div className="space-y-4" data-testid="changelog-page">
      <div className="rounded-card bg-card p-5 shadow-card">
        <h1 className="text-2xl font-semibold tracking-tight">{t("changelog.title")}</h1>
        <p className="text-sm text-muted-foreground">{t("changelog.subtitle")}</p>
      </div>

      {log.isPending ? (
        <div className="space-y-3" aria-busy="true">
          <Skeleton className="h-32" />
          <Skeleton className="h-32" />
        </div>
      ) : log.isError && entries.length === 0 ? (
        <div role="alert" className="space-y-3 rounded-card bg-card p-5 shadow-card">
          <p>{t("changelog.loadError")}</p>
          <p className="text-sm text-muted-foreground">{describeError(log.error, i18n)}</p>
          <Button type="button" onClick={() => void log.refetch()}>
            {t("common.retry")}
          </Button>
        </div>
      ) : entries.length === 0 ? (
        <div className="space-y-1 rounded-card bg-card p-5 shadow-card" data-testid="changelog-empty">
          <p className="font-medium">{t("changelog.empty.title")}</p>
          <p className="text-sm text-muted-foreground">{t("changelog.empty.body")}</p>
        </div>
      ) : (
        <>
          {entries.map((e) => (
            <ChangelogCard key={e.version} entry={e} />
          ))}
          <div className="flex flex-col items-center justify-between gap-3 rounded-card bg-card p-4 shadow-card sm:flex-row">
            <p className="text-sm text-muted-foreground" aria-live="polite">
              {t("changelog.count", { n: entries.length })}
            </p>
            {log.hasNextPage ? (
              <Button type="button" variant="outline" size="sm" onClick={() => void log.fetchNextPage()} disabled={log.isFetchingNextPage} data-testid="changelog-more">
                <ChevronDown aria-hidden="true" />
                {t("changelog.loadMore")}
              </Button>
            ) : (
              <p className="text-sm text-muted-foreground">{t("changelog.end")}</p>
            )}
          </div>
          {log.isError && (
            <p role="alert" className="text-sm">
              {describeError(log.error, i18n)}
            </p>
          )}
        </>
      )}
    </div>
  );
}
