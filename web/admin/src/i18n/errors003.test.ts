// 003 SC-007d (HANDOFF §6c.3): the error codes added by 003 are a separate namespace, so the
// shared core messages (loaded by every route, the dashboard included) do not grow. Before a page
// imports the namespace, such a code still reads as an honest generic message (the HTTP status),
// never the raw key and never the server's text. This file imports only the runtime (index.tsx),
// like the dashboard does.
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { DICTIONARIES, translateError } from "./index";

const SRC = resolve(__dirname, "..");

describe("errors003 namespace (SC-007d)", () => {
  it("core does not carry the 003 codes; a 003 code before the namespace is loaded reads as the HTTP status", async () => {
    expect("error.approval_required" in (DICTIONARIES.id ?? {})).toBe(false);
    expect(translateError("id", "approval_required", 403)).toBe("Server menjawab dengan kode 403.");
    expect(translateError("id", "approval_required", 403)).not.toContain("error.");
    expect(translateError("id", "approval_required")).toBe(DICTIONARIES.id?.["error.unknown"]);

    const { idErrors003 } = await import("./id/errors003");
    expect(translateError("id", "approval_required", 403)).toBe(idErrors003["error.approval_required"]);
    expect(Object.keys(idErrors003)).toHaveLength(16);
  });

  it("the dashboard route and the shell never import it; the pages that show these errors do", () => {
    const read = (p: string) => readFileSync(resolve(SRC, p), "utf8");
    const importsIt = /^\s*(import|export)\b[^\n]*["'][^"'\n]*errors003["']/m;
    for (const p of ["app/page.tsx", "app/layout.tsx", "components/shell/AppShell.tsx", "i18n/index.tsx"]) expect(read(p), p).not.toMatch(importsIt);
    for (const p of ["app/account/page.tsx", "app/apps/page.tsx", "app/apps/edit/page.tsx", "app/apps/new/page.tsx"]) expect(read(p), p).toContain('import "@/i18n/id/errors003"');
  });
});
