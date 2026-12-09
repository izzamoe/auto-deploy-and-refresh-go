// Sections of the admin (sidebar, bottom bar and the "More" dialog share them).
import { ClipboardCheck, GitBranch, GitMerge, History, LayoutGrid, Rocket, ScrollText, Send, ShieldCheck, Tag, UserCog } from "lucide-react";
import type { LucideIcon } from "lucide-react";
import type { MessageKey } from "@/i18n";

export interface NavItem {
  href: string;
  label: MessageKey;
  icon: LucideIcon;
  /** True when `path` (no trailing slash, no basePath) belongs to this item. */
  match: (path: string) => boolean;
  /** Shown in the bottom bar below 768 px; the others move into the "More" dialog there. */
  primary?: boolean;
}

export const NAV_ITEMS: readonly NavItem[] = [
  { href: "/", label: "nav.dashboard", icon: LayoutGrid, match: (p) => p === "", primary: true },
  { href: "/apps/", label: "nav.apps", icon: Rocket, match: (p) => p.startsWith("/apps"), primary: true },
  { href: "/history/", label: "nav.history", icon: History, match: (p) => p.startsWith("/history"), primary: true },
  { href: "/settings/github/", label: "nav.github", icon: GitBranch, match: (p) => p.startsWith("/settings/github") },
  { href: "/settings/gitlab/", label: "nav.gitlab", icon: GitMerge, match: (p) => p.startsWith("/settings/gitlab") },
  { href: "/settings/telegram/", label: "nav.telegram", icon: Send, match: (p) => p.startsWith("/settings/telegram") },
  { href: "/logs/", label: "nav.logs", icon: ScrollText, match: (p) => p.startsWith("/logs"), primary: true },
  { href: "/account/", label: "nav.account", icon: UserCog, match: (p) => p.startsWith("/account") },
  // 003 T044 (FR-019): the persistent audit; appended so the other items keep their order.
  { href: "/audit/", label: "nav.audit", icon: ShieldCheck, match: (p) => p.startsWith("/audit") },
  // 003 T078 (FR-033): the owner decides on the proposals of agents here. No badge in the shared
  // layout (bundle budget); Telegram tells the owner when something is waiting.
  { href: "/approvals/", label: "nav.approvals", icon: ClipboardCheck, match: (p) => p.startsWith("/approvals") },
  // Addendum 003-C (FR-C03): the release notes of the running build; appended last.
  { href: "/changelog/", label: "nav.changelog", icon: Tag, match: (p) => p.startsWith("/changelog") },
];

/** A row of the "More" dialog. */
export const ROW =
  "inline-flex min-h-11 w-full items-center gap-3 rounded-full px-4 text-sm font-medium text-rail-foreground hover:bg-white/10 focus-visible:outline-rail-foreground disabled:opacity-50";
