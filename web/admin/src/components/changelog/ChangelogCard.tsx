"use client";

// Addendum 003-C (FR-C02, NFR-C02): one card per version. Every item is rendered as a React
// text node, never as HTML, so a changelog line cannot become markup. The change type is a
// badge with an icon and text, never colour alone.
import "@/i18n/id/changelog";
import { Bug, CheckCircle2, Plus, RefreshCw, ShieldCheck } from "lucide-react";
import type { ComponentType } from "react";
import { useI18n } from "@/i18n";
import type { MessageKey } from "@/i18n";
import type { Schemas } from "@/lib/api/client";
import { cn } from "@/lib/utils";

export type ChangelogEntry = Schemas["ChangelogEntry"];
type SectionType = Schemas["ChangelogSection"]["type"];
type Tone = { cls: string; Icon: ComponentType<{ className?: string; "aria-hidden"?: boolean }> };

const TYPES: Record<SectionType, Tone> = {
  Added: { cls: "bg-success-soft text-success-soft-foreground", Icon: Plus },
  Changed: { cls: "bg-info-soft text-info-soft-foreground", Icon: RefreshCw },
  Fixed: { cls: "bg-warning-soft text-warning-soft-foreground", Icon: Bug },
  Security: { cls: "bg-danger-soft text-danger-soft-foreground", Icon: ShieldCheck },
};

export function ChangelogCard({ entry }: { entry: ChangelogEntry }) {
  const { t } = useI18n();
  return (
    <article className="space-y-4 rounded-card bg-card p-5 shadow-card" data-testid="changelog-entry" data-version={entry.version} data-current={entry.current ? "true" : undefined}>
      <header className="flex flex-wrap items-center gap-x-3 gap-y-1">
        <h2 className="font-mono text-xl font-semibold tracking-tight">{entry.version}</h2>
        {entry.date ? (
          <time dateTime={entry.date} className="text-sm text-muted-foreground">
            {entry.date}
          </time>
        ) : (
          <span className="text-sm text-muted-foreground">{t("changelog.unreleased")}</span>
        )}
        {entry.current && (
          <span className="inline-flex items-center gap-1 rounded-pill bg-success-soft px-2.5 py-0.5 text-xs font-medium text-success-soft-foreground" data-testid="changelog-installed">
            <CheckCircle2 aria-hidden className="size-3.5" />
            {t("changelog.installed")}
          </span>
        )}
      </header>
      {entry.sections.map((s) => {
        const tone = TYPES[s.type] ?? TYPES.Changed;
        return (
          <section key={s.type} className="space-y-2" data-section={s.type}>
            <span className={cn("inline-flex items-center gap-1 rounded-pill px-2.5 py-0.5 text-xs font-medium", tone.cls)}>
              <tone.Icon aria-hidden className="size-3.5" />
              {t(`changelog.type.${s.type}` as MessageKey)}
            </span>
            <ul className="list-disc space-y-1 pl-5 text-sm">
              {s.items.map((item, i) => (
                <li key={i} className="break-words">
                  {item}
                </li>
              ))}
            </ul>
          </section>
        );
      })}
    </article>
  );
}
