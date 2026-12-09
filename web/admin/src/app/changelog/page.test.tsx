// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Providers, installFetch } from "@/components/shell/testUtils";
import type { Handler } from "@/components/shell/testUtils";
import { resetAuthStateForTests } from "@/lib/api/client";
import ChangelogPage from "./page";

vi.mock("next/navigation", () => ({
  usePathname: () => "/changelog",
  useRouter: () => ({ push: vi.fn(), replace: vi.fn(), prefetch: vi.fn() }),
  useSearchParams: () => new URLSearchParams(""),
}));

// Addendum 003-C (T133, FR-C02, FR-C03, NFR-C02): the Change logs page.

const U = "/admin/api/v1";
const PAGE1 = {
  entries: [
    { version: "v1.19.0", date: null, current: false, sections: [{ type: "Added", items: ["Scoped tokens for agents."] }] },
    {
      version: "v1.18.0",
      date: "2026-11-27",
      current: true,
      sections: [
        { type: "Added", items: ["Realtime admin.", "Live logs."] },
        { type: "Security", items: ["Sockets close on revoke."] },
      ],
    },
  ],
  nextCursor: "2",
};
const PAGE2 = {
  entries: [{ version: "v1.17.0", date: "2026-11-25", current: false, sections: [{ type: "Fixed", items: ["A leak."] }] }],
  nextCursor: null,
};

function routes(extra: Record<string, Handler> = {}): Record<string, Handler> {
  return {
    [`GET ${U}/changelog`]: ({ url }) => {
      const q = new URL(url, "http://x").searchParams;
      return { status: 200, body: q.get("cursor") === "2" ? PAGE2 : PAGE1 };
    },
    ...extra,
  };
}

const mount = () =>
  render(
    <Providers>
      <ChangelogPage />
    </Providers>,
  );
const changelogUrls = (api: ReturnType<typeof installFetch>) => api.mock.mock.calls.map((c) => String(c[0])).filter((u) => u.startsWith(`${U}/changelog`));

beforeEach(() => {
  resetAuthStateForTests();
  window.localStorage.setItem("ad.locale", "id");
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("Change logs page (T133)", () => {
  it("renders one card per version, newest first, with its date, localized change types and items", async () => {
    installFetch(routes());
    mount();
    expect(await screen.findByRole("heading", { level: 1, name: "Change logs" })).toBeInTheDocument();
    const cards = await screen.findAllByTestId("changelog-entry");
    expect(cards.map((c) => c.getAttribute("data-version"))).toEqual(["v1.19.0", "v1.18.0"]);

    const unreleased = cards[0];
    expect(within(unreleased).getByRole("heading", { level: 2, name: "v1.19.0" })).toBeInTheDocument();
    expect(within(unreleased).getByText("Belum dirilis")).toBeInTheDocument();
    expect(within(unreleased).getByText("Scoped tokens for agents.")).toBeInTheDocument();

    const released = cards[1];
    expect(within(released).getByRole("heading", { level: 2, name: "v1.18.0" })).toBeInTheDocument();
    expect(released.querySelector("time")).toHaveAttribute("datetime", "2026-11-27");
    // The change types are a badge with text (icon + text, never colour alone).
    expect(within(released).getByText("Ditambahkan")).toBeInTheDocument();
    expect(within(released).getByText("Keamanan")).toBeInTheDocument();
    expect(within(released).getAllByRole("listitem").map((li) => li.textContent)).toEqual(["Realtime admin.", "Live logs.", "Sockets close on revoke."]);
  });

  it("marks only the installed version 'Terpasang'", async () => {
    installFetch(routes());
    mount();
    const cards = await screen.findAllByTestId("changelog-entry");
    expect(within(cards[1]).getByText("Terpasang")).toBeInTheDocument();
    expect(within(cards[0]).queryByText("Terpasang")).not.toBeInTheDocument();
    expect(screen.getAllByText("Terpasang")).toHaveLength(1);
  });

  it("loads incrementally: the server cursor feeds 'Muat lebih banyak', then the end is announced", async () => {
    const api = installFetch(routes());
    mount();
    await screen.findAllByTestId("changelog-entry");
    expect(changelogUrls(api)).toHaveLength(1);
    expect(screen.queryByText("v1.17.0")).not.toBeInTheDocument();

    fireEvent.click(screen.getByTestId("changelog-more"));
    expect(await screen.findByRole("heading", { level: 2, name: "v1.17.0" })).toBeInTheDocument();
    expect(changelogUrls(api).some((u) => u.includes("cursor=2"))).toBe(true);
    expect(screen.getAllByTestId("changelog-entry").map((c) => c.getAttribute("data-version"))).toEqual(["v1.19.0", "v1.18.0", "v1.17.0"]);
    await waitFor(() => expect(screen.queryByTestId("changelog-more")).not.toBeInTheDocument());
    expect(screen.getByText("Tidak ada rilis yang lebih lama.")).toBeInTheDocument();
  });

  it("renders every item as text: markup in an item never becomes an element (NFR-C02)", async () => {
    const hostile = '<img src=x onerror=alert(1)> and <script>alert(2)</script>';
    installFetch(
      routes({
        [`GET ${U}/changelog`]: () => ({
          status: 200,
          body: { entries: [{ version: "v1.0.0", date: "2026-01-02", current: false, sections: [{ type: "Added", items: [hostile] }] }], nextCursor: null },
        }),
      }),
    );
    mount();
    const card = await screen.findByTestId("changelog-entry");
    expect(within(card).getByRole("listitem")).toHaveTextContent(hostile);
    expect(card.querySelector("img, script, a")).toBeNull();
  });

  it("tells when the notes cannot be loaded and offers a retry", async () => {
    let calls = 0;
    installFetch(
      routes({
        [`GET ${U}/changelog`]: () => {
          calls += 1;
          return calls === 1 ? { status: 500, body: { status: "error", code: "internal", error: "boom", errors: [] } } : { status: 200, body: PAGE2 };
        },
      }),
    );
    mount();
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("Catatan rilis tidak dapat dimuat.");
    fireEvent.click(within(alert).getByRole("button", { name: "Coba lagi" }));
    expect(await screen.findByRole("heading", { level: 2, name: "v1.17.0" })).toBeInTheDocument();
  });

  it("shows an empty state when the file holds no release", async () => {
    installFetch(routes({ [`GET ${U}/changelog`]: () => ({ status: 200, body: { entries: [], nextCursor: null } }) }));
    mount();
    expect(await screen.findByTestId("changelog-empty")).toBeInTheDocument();
  });
});
