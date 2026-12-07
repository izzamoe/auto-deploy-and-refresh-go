// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import AccountPage from "@/app/account/page";
import { SessionGate } from "@/components/shell/SessionGate";
import { Providers, SESSION, installFakeWebSocket, installFetch } from "@/components/shell/testUtils";
import type { Handler } from "@/components/shell/testUtils";
import { resetAuthStateForTests } from "@/lib/api/client";

vi.mock("next/navigation", () => ({
  usePathname: () => "/account",
  useRouter: () => ({ push: vi.fn(), replace: vi.fn(), prefetch: vi.fn() }),
  useSearchParams: () => new URLSearchParams(),
}));

// 003 T029 (FR-006, FR-007, NFR-015): scoped tokens in the account page.

const U = "/admin/api/v1";
const STATS = { generatedAt: "", range: "7d", tz: "UTC", apps: { total: 0, enabled: 0 }, deploys24h: { total: 0, succeeded: 0, failed: 0, canceled: 0 }, active: { running: 0, queued: 0 }, successRate: { succeeded: 0, total: 0, rate: null }, daily: [], rollbacks: { count: 0 }, recent: [] };
const FULL = "adt_" + "e".repeat(40);
const APPS = [
  { id: "app-a", name: "alpha" },
  { id: "app-b", name: "beta" },
];

let tokens: object[];
function routes(extra: Record<string, Handler> = {}): Record<string, Handler> {
  return {
    [`GET ${U}/session`]: () => ({ status: 200, body: SESSION }),
    [`GET ${U}/stats`]: () => ({ status: 200, body: STATS }),
    [`GET ${U}/tokens`]: () => ({ status: 200, body: { tokens } }),
    [`GET ${U}/apps`]: () => ({ status: 200, body: { apps: APPS } }),
    [`POST ${U}/tokens`]: () => ({ status: 201, body: { id: "t9", name: "agent", prefix: "adt_eeee", createdAt: "2026-12-07T00:00:00Z", token: FULL, kind: "scoped" } }),
    ...extra,
  };
}
function mount() {
  return render(
    <Providers>
      <SessionGate>
        <AccountPage />
      </SessionGate>
    </Providers>,
  );
}
const posted = (api: ReturnType<typeof installFetch>) => api.calls.filter((c) => c.method === "POST" && c.path === `${U}/tokens`).map((c) => c.body);

beforeEach(() => {
  resetAuthStateForTests();
  installFakeWebSocket();
  tokens = [
    { id: "t1", name: "old-ci", prefix: "adt_ab12", createdAt: "2026-11-01T00:00:00Z", lastUsedAt: null, kind: "legacy_full", scopes: [], appIds: ["*"], expiresAt: null },
    { id: "t2", name: "agent", prefix: "adt_cd34", createdAt: "2026-12-01T00:00:00Z", lastUsedAt: null, kind: "scoped", scopes: ["apps:read", "deploy"], appIds: ["app-a"], expiresAt: "2099-01-01T00:00:00Z" },
  ];
  window.localStorage.setItem("ad.locale", "id");
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("Scoped API tokens (T029)", () => {
  it("labels a legacy token as full access with a call to replace it, and shows the grant of a scoped one", async () => {
    installFetch(routes());
    mount();
    await screen.findByTestId("tokens-table");
    const legacy = screen.getByTestId("token-access-t1");
    expect(legacy).toHaveTextContent("Legacy (akses penuh)");
    expect(legacy).toHaveTextContent("Ganti dengan token ber-scope");
    const scoped = screen.getByTestId("token-access-t2");
    expect(scoped).toHaveTextContent("apps:read, deploy");
    expect(scoped).toHaveTextContent("1 app");
    expect(scoped).toHaveTextContent(/Kedaluwarsa /);
  });

  it("loads the apps only when the limit section is opened", async () => {
    const api = installFetch(routes());
    mount();
    await screen.findByTestId("tokens-table");
    expect(api.count("GET", `${U}/apps`)).toBe(0);
    const details = screen.getByTestId("token-limit") as HTMLDetailsElement;
    details.open = true;
    fireEvent(details, new Event("toggle"));
    await waitFor(() => expect(api.count("GET", `${U}/apps`)).toBe(1));
  });

  it("creates a scoped token for selected apps with an expiry", async () => {
    const api = installFetch(routes());
    mount();
    await screen.findByTestId("tokens-table");
    const details = screen.getByTestId("token-limit") as HTMLDetailsElement;
    details.open = true;
    fireEvent(details, new Event("toggle"));
    fireEvent.change(screen.getByLabelText("Nama token"), { target: { value: "agent" } });
    fireEvent.click(screen.getByLabelText(/^apps:read/));
    fireEvent.click(screen.getByLabelText(/^deploy/));
    fireEvent.click(screen.getByLabelText("App tertentu"));
    fireEvent.click(await screen.findByLabelText("beta"));
    fireEvent.change(screen.getByLabelText("Kedaluwarsa (hari, 1–90)"), { target: { value: "7" } });
    fireEvent.click(screen.getByRole("button", { name: "Buat token" }));
    await screen.findByTestId("token-fresh");
    expect(posted(api)).toEqual([{ name: "agent", scopes: ["apps:read", "deploy"], appIds: ["app-b"], expiresInDays: 7 }]);
  });

  it("warns on risky scopes and blocks a scoped token without apps or with a bad expiry", async () => {
    installFetch(routes());
    mount();
    await screen.findByTestId("tokens-table");
    const details = screen.getByTestId("token-limit") as HTMLDetailsElement;
    details.open = true;
    fireEvent(details, new Event("toggle"));
    fireEvent.change(screen.getByLabelText("Nama token"), { target: { value: "agent" } });
    const dangerous = screen.getByLabelText(/^dangerous/);
    fireEvent.click(dangerous);
    expect(dangerous).toHaveAttribute("aria-describedby", "tok-scope-dangerous-warn");
    expect(screen.getByTestId("tok-scope-dangerous-warn")).toHaveTextContent("Scope berisiko");
    fireEvent.click(screen.getByLabelText("App tertentu"));
    expect(screen.getByRole("alert")).toHaveTextContent("Pilih minimal satu app.");
    expect(screen.getByRole("button", { name: "Buat token" })).toBeDisabled();
    fireEvent.click(screen.getByLabelText("Semua app"));
    fireEvent.change(screen.getByLabelText("Kedaluwarsa (hari, 1–90)"), { target: { value: "91" } });
    expect(screen.getByRole("button", { name: "Buat token" })).toBeDisabled();
  });

  it("without scopes sends the v1 body and says the token gets full access", async () => {
    const api = installFetch(routes());
    mount();
    await screen.findByTestId("tokens-table");
    expect(screen.getByTestId("token-legacy-warn")).toHaveTextContent("akses penuh");
    fireEvent.change(screen.getByLabelText("Nama token"), { target: { value: "ci" } });
    fireEvent.click(screen.getByRole("button", { name: "Buat token" }));
    const fresh = await screen.findByTestId("token-fresh");
    expect(within(fresh).getByTestId("token-fresh-value")).toHaveTextContent(FULL);
    expect(posted(api)).toEqual([{ name: "ci" }]);
  });
});
