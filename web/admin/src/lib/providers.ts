// Release providers of an app (003): where its releases and assets are published. The JSON
// field `githubRepo` keeps its name but holds the provider's repo path.
import type { Schemas } from "@/lib/api/client";

export type Provider = NonNullable<Schemas["AppFields"]["provider"]>;

export const PROVIDERS: readonly Provider[] = ["github", "gitlab"];

/** Brand names: the same in every locale. */
export const PROVIDER_LABEL: Record<Provider, string> = { github: "GitHub", gitlab: "GitLab" };

/** An app saved before 003 (or a payload without the field) is a GitHub app. */
export function providerOf(app: { provider?: string } | null | undefined): Provider {
  return app?.provider === "gitlab" ? "gitlab" : "github";
}

const GITHUB_REPO_RE = /^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/;
// group/project or group/subgroup/.../project; no empty, "." or ".." segment.
const GITLAB_PATH_RE = /^[A-Za-z0-9_.-]+(?:\/[A-Za-z0-9_.-]+)+$/;

/** Client-side shape check of the repo path (the server validates again). */
export function isValidRepoPath(provider: Provider, value: string): boolean {
  if (provider === "github") return GITHUB_REPO_RE.test(value);
  return GITLAB_PATH_RE.test(value) && value.split("/").every((seg) => seg !== "." && seg !== "..");
}
