// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Providers, errorBody, installFetch } from "@/components/shell/testUtils";
import type { Handler } from "@/components/shell/testUtils";
import { resetAuthStateForTests } from "@/lib/api/client";
import AuditPage from "./page";

vi.mock("next/navigation", () => ({
  usePathname: () => "/audit",
  useRouter: () => ({ push: vi.fn(), replace: vi.fn(), prefetch: vi.fn() }),
  useSearchParams: () => new URLSearchParams(""),
}));

const U = "/admin/api/v1";
const entry = (id: number, over: Record<string, unknown> = {}) => ({
  id, at: "2026-12-07T10:00:00Z", actorKind: "session", userId: "u1", event: "app.updated", appId: "a1", outcome: "ok", requestId: `req-${id}`, params: {}, ...over,
});
const APPS = { apps: [{ id: "a1", name: "web-api" }, { id: "a2", name: "worker" }] };

function routes(extra: Record<string, Handler> = {}): Record<string, Handler> {
  return {
    [`GET ${U}/apps`]: () => ({ status: 200, body: APPS }),
    [`GET ${U}/audit`]: ({ url }) => {
      const q = new URL(url, "http://x").searchParams;
      if (q.get("cursor") === "c1") return { status: 200, body: { entries: [entry(1, { event: "deploy.manual" })], nextCursor: null } };
      return {
        status: 200,
        body: {
          entries: [
            entry(3, { actorKind: "token", tokenName: "ci-bot", agentName: "claude", event: "env.patch", outcome: "denied", failureCode: "insufficient_scope" }),
            entry(2, { actorKind: "deploy_token", appId: "a2", event: "deploy.webhook", outcome: "failed" }),
          ],
          nextCursor: "c1",
        },
      };
    },
    ...extra,
  };
}

const mount = () =>
  render(
    <Providers>
      <AuditPage />
    </Providers>,
  );
const auditUrls = (api: ReturnType<typeof installFetch>) => api.mock.mock.calls.map((c) => String(c[0])).filter((u) => u.startsWith(`${U}/audit`));

beforeEach(() => {
  resetAuthStateForTests();
  window.localStorage.setItem("ad.locale", "id");
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("Audit page (T044, FR-019, NFR-015)", () => {
  it("renders a semantic table with localized actor and outcome (icon + text), app names and request ids", async () => {
    installFetch(routes());
    mount();
    const table = await screen.findByTestId("audit-table");
    expect(screen.getByRole("heading", { level: 1, name: "Audit" })).toBeInTheDocument();
    for (const h of ["Waktu", "Pelaku", "Peristiwa", "Aplikasi / sasaran", "Hasil", "ID permintaan"]) expect(within(table).getByRole("columnheader", { name: h })).toBeInTheDocument();
    const rows = within(table).getAllByTestId("audit-row");
    expect(rows).toHaveLength(2);
    expect(within(rows[0]).getByText("Token API")).toBeInTheDocument();
    expect(within(rows[0]).getByText("ci-bot")).toBeInTheDocument();
    expect(within(rows[0]).getByText("Agen: claude")).toBeInTheDocument();
    expect(within(rows[0]).getByText("Ditolak")).toBeInTheDocument();
    expect(within(rows[0]).getByText("Kode: insufficient_scope")).toBeInTheDocument();
    expect(within(rows[0]).getByText("env.patch")).toBeInTheDocument();
    expect(within(rows[0]).getByText("req-3")).toBeInTheDocument();
    await waitFor(() => expect(within(rows[0]).getByText("web-api")).toBeInTheDocument());
    expect(within(rows[1]).getByText("Token deploy")).toBeInTheDocument();
    expect(within(rows[1]).getByText("Gagal")).toBeInTheDocument();
    expect(within(rows[1]).getByText("worker")).toBeInTheDocument();
    expect(within(table).getByText("Catatan audit, terbaru lebih dulu")).toHaveClass("sr-only");
  });

  it("loads older records with the server cursor and says when there are none left", async () => {
    const api = installFetch(routes());
    mount();
    await screen.findByTestId("audit-table");
    fireEvent.click(screen.getByTestId("audit-more"));
    await waitFor(() => expect(screen.getAllByTestId("audit-row")).toHaveLength(3));
    expect(auditUrls(api).some((u) => /[?&]cursor=c1(&|$)/.test(u))).toBe(true);
    expect(screen.queryByTestId("audit-more")).toBeNull();
    expect(screen.getByText("Tidak ada catatan lebih lama.")).toBeInTheDocument();
    expect(screen.getByText("3 catatan ditampilkan")).toBeInTheDocument();
  });

  it("filters by app through the labelled select (appId query)", async () => {
    const api = installFetch(routes());
    mount();
    await screen.findByTestId("audit-table");
    const select = screen.getByLabelText("Aplikasi");
    await waitFor(() => expect(within(select).getByRole("option", { name: "worker" })).toBeInTheDocument());
    fireEvent.change(select, { target: { value: "a2" } });
    await waitFor(() => expect(auditUrls(api).some((u) => /[?&]appId=a2(&|$)/.test(u))).toBe(true));
    expect(auditUrls(api)[0]).not.toMatch(/appId=/);
  });

  it("shows the empty state", async () => {
    installFetch(routes({ [`GET ${U}/audit`]: () => ({ status: 200, body: { entries: [], nextCursor: null } }) }));
    mount();
    expect(await screen.findByTestId("audit-empty")).toHaveTextContent("Belum ada catatan audit");
  });

  it("an error is an alert with the localized message and a retry, never the server text", async () => {
    installFetch(routes({ [`GET ${U}/audit`]: () => ({ status: 403, body: errorBody("insufficient_scope") }) }));
    mount();
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("Catatan audit tidak dapat dimuat.");
    expect(alert).not.toHaveTextContent("english server text");
    expect(within(alert).getByRole("button", { name: "Coba lagi" })).toBeInTheDocument();
  });
});
