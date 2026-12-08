// 'changelog' messages (English). Loaded only when the English UI is needed: ../id/changelog.ts
// registers this module's loader (002 T072, FR-029). Same keys as the id namespace (typed).
import type { idChangelog } from "../id/changelog";

export const enChangelog: Record<keyof typeof idChangelog, string> = {
  "changelog.title": "Change logs",
  "changelog.subtitle": "The release history of auto-deploy, newest first. It is embedded in the binary that is running.",
  "changelog.installed": "Installed",
  "changelog.unreleased": "Unreleased",
  "changelog.type.Added": "Added",
  "changelog.type.Changed": "Changed",
  "changelog.type.Fixed": "Fixed",
  "changelog.type.Security": "Security",
  "changelog.loadMore": "Load more",
  "changelog.end": "No older releases.",
  "changelog.count": "{n} releases shown",
  "changelog.count.one": "{n} release shown",
  "changelog.loadError": "The release notes could not be loaded.",
  "changelog.empty.title": "No release notes yet",
  "changelog.empty.body": "The release notes file of this binary is empty.",
};
