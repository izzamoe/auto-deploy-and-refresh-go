// @vitest-environment jsdom
import { useQuery } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { api, resetAuthStateForTests } from "@/lib/api/client";
import { useTopic } from "@/lib/events/provider";
import { AppShell } from "./AppShell";
import { SessionGate } from "./SessionGate";
import { FakeWebSocket, Providers, SESSION, STATS, ackSubs, errorBody, goLive, installFakeWebSocket, installFetch } from "./testUtils";

const ackSubsAll = (ws: FakeWebSocket) => ackSubs(ws, { summary: { appsTotal: 1, appsEnabled: 1, running: 0, queued: 0 } });

const nav = vi.hoisted(() => ({ pathname: "/", push: vi.fn() }));
vi.mock("next/navigation", () => ({
  usePathname: () => nav.pathname,
  useRouter: () => ({ push: nav.push, replace: vi.fn(), prefetch: vi.fn() }),
}));

function mountShell(pathname = "/") {
  nav.pathname = pathname;
  const view = render(
    <Providers>
      <SessionGate>
        <AppShell>
          <p data-testid="page">halaman</p>
        </AppShell>
      </SessionGate>
    </Providers>,
  );
  return view;
}

const okRoutes = () => ({
  "GET /admin/api/v1/session": () => ({ status: 200, body: SESSION }),
  "GET /admin/api/v1/stats": () => ({ status: 200, body: STATS }),
});

const sendEvent = (frame: object) => act(() => FakeWebSocket.instances[0].emit(frame));

beforeEach(() => {
  resetAuthStateForTests();
  installFakeWebSocket();
  nav.push.mockClear();
  window.localStorage.setItem("ad.locale", "id"); // jsdom reports en-US; the tests read Indonesian
  document.documentElement.className = "";
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("AppShell structure", () => {
  it("renders landmarks, the skip link and the page content only after the session is known", async () => {
    installFetch(okRoutes());
    mountShell();
    expect(screen.queryByTestId("admin-shell")).toBeNull();
    expect(await screen.findByTestId("admin-shell")).toBeInTheDocument();
    expect(screen.getByRole("navigation", { name: "Navigasi utama" })).toBeInTheDocument();
    expect(screen.getByRole("banner")).toBeInTheDocument();
    const main = screen.getByRole("main");
    expect(main).toHaveAttribute("id", "main-content");
    expect(within(main).getByTestId("page")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Lewati ke konten utama" })).toHaveAttribute("href", "#main-content");
  });

  it("the sidebar links every section and marks the current one", async () => {
    installFetch(okRoutes());
    mountShell("/apps/edit/");
    await screen.findByTestId("admin-shell");
    const nav_ = screen.getByRole("navigation", { name: "Navigasi utama" });
    // next/link applies `trailingSlash` from the build config; outside a Next build the slash is
    // dropped, so compare without it (the built HTML is checked for the slash separately).
    const norm = (h: string | null) => (h ?? "").replace(/(.)\/$/, "$1");
    const hrefs = within(nav_).getAllByRole("link").map((a) => [a.getAttribute("aria-label"), norm(a.getAttribute("href"))]);
    expect(hrefs).toEqual([
      ["Dasbor", "/"],
      ["Aplikasi", "/apps"],
      ["Riwayat", "/history"],
      ["GitHub", "/settings/github"],
      ["GitLab", "/settings/gitlab"],
      ["Telegram", "/settings/telegram"],
      ["Log sistem", "/logs"],
      ["Akun", "/account"],
      ["Audit", "/audit"], // 003 T044 (HANDOFF §6c.2): appended, the others keep their order
      ["Persetujuan", "/approvals"], // 003 T078 (FR-033): appended the same way
      ["Change logs", "/changelog"], // addendum 003-C T133 (FR-C03): appended the same way
    ]);
    const current = within(nav_).getAllByRole("link").filter((a) => a.getAttribute("aria-current") === "page");
    expect(current.map((a) => a.getAttribute("aria-label"))).toEqual(["Aplikasi"]);
  });

  it("marks the dashboard only on the root path", async () => {
    installFetch(okRoutes());
    mountShell("/");
    await screen.findByTestId("admin-shell");
    expect(screen.getByRole("link", { name: "Dasbor" })).toHaveAttribute("aria-current", "page");
    expect(screen.getByRole("link", { name: "Aplikasi" })).not.toHaveAttribute("aria-current");
  });
});

describe("Header", () => {
  it("greets the user and shows the live counts from topic summary, then pushed updates, without ever requesting /stats (002 T053)", async () => {
    const api = installFetch(okRoutes());
    mountShell();
    expect(await screen.findByTestId("greeting")).toHaveTextContent("Halo, budi");
    const ws = FakeWebSocket.instances[0];
    await act(async () => goLive(ws, { summary: { appsTotal: 5, appsEnabled: 3, running: 2, queued: 1 } }));
    expect(ws.subscribedTopics()).toContain("summary");
    expect(screen.getByTestId("subtitle")).toHaveTextContent("3 aplikasi aktif · 2 berjalan");
    await sendEvent({ protocol: "3", id: "evt-9", seq: 9, topic: "summary", type: "summary", ts: "2026-11-25T01:00:00Z", payload: { appsTotal: 5, appsEnabled: 4, running: 0, queued: 0 } });
    expect(screen.getByTestId("subtitle")).toHaveTextContent("4 aplikasi aktif · 0 berjalan");
    await act(async () => { await new Promise((r) => setTimeout(r, 50)); });
    expect(api.count("GET", "/admin/api/v1/stats")).toBe(0);
  });

  it("before any summary state the header shows a neutral placeholder; the shell still renders and /stats is never requested", async () => {
    const api = installFetch({ ...okRoutes(), "GET /admin/api/v1/stats": () => ({ status: 500, body: errorBody("internal_error") }) });
    mountShell();
    await waitFor(() => expect(screen.getByTestId("subtitle")).toHaveTextContent("Menunggu data langsung…"));
    expect(screen.getByTestId("page")).toBeInTheDocument();
    expect(api.count("GET", "/admin/api/v1/stats")).toBe(0);
  });

  it("searching goes to the apps page with the term; an empty search goes to the plain list", async () => {
    installFetch(okRoutes());
    mountShell();
    const input = await screen.findByRole("searchbox", { name: "Cari aplikasi" });
    fireEvent.change(input, { target: { value: "  demo app " } });
    fireEvent.submit(input.closest("form") as HTMLFormElement);
    expect(nav.push).toHaveBeenLastCalledWith("/apps/?q=demo%20app");
    fireEvent.change(input, { target: { value: "" } });
    fireEvent.submit(input.closest("form") as HTMLFormElement);
    expect(nav.push).toHaveBeenLastCalledWith("/apps/");
  });

  it("shows the socket state to assistive technology: four states as text and data-connection (002 T059, FR-024)", async () => {
    let online = true;
    vi.stubGlobal("navigator", { ...navigator, get onLine() { return online; } });
    installFetch(okRoutes());
    mountShell();
    await screen.findByTestId("admin-shell");
    const status = screen.getByTestId("connection-status");
    expect(status).toHaveAttribute("data-connection", "reconnecting");
    expect(status).toHaveTextContent("Menyambungkan…");
    const ws = FakeWebSocket.instances[0];
    await act(async () => goLive(ws));
    expect(status).toHaveAttribute("data-connection", "live");
    expect(screen.getByText("Terhubung")).toBeInTheDocument();
    // an overflow resync of summary: re-subscribed (state in the ack), live again once confirmed
    await sendEvent({ protocol: "3", id: "evt-r", type: "resync", ts: "2026-11-25T01:00:00Z", payload: { topics: ["summary"], reason: "overflow" } });
    await act(async () => { await Promise.resolve(); ackSubsAll(ws); });
    expect(status).toHaveAttribute("data-connection", "live");
    online = false;
    await act(async () => { window.dispatchEvent(new Event("offline")); });
    expect(status).toHaveAttribute("data-connection", "offline");
    expect(status).toHaveTextContent("Terputus");
    expect(status).toHaveAttribute("title", "Terputus");
    online = true;
    await act(async () => { window.dispatchEvent(new Event("online")); });
    expect(status).toHaveAttribute("data-connection", "live"); // the socket survived the blip
    await act(async () => ws.onclose?.({ code: 1006 }));
    expect(status).toHaveAttribute("data-connection", "reconnecting");
    expect(status).toHaveTextContent("Menyambungkan…");
  });
});

describe("icon-only controls (visual review item 8)", () => {
  it("show their text label as a tooltip on hover and on keyboard focus, and Escape closes it", async () => {
    installFetch(okRoutes());
    mountShell();
    await screen.findByTestId("admin-shell");
    expect(screen.queryByTestId("rail-tip")).toBeNull();

    const link = screen.getByRole("link", { name: "Riwayat" });
    expect(link).not.toHaveAttribute("title"); // no second, native tooltip
    fireEvent.mouseEnter(link.parentElement as HTMLElement);
    expect(screen.getByTestId("rail-tip")).toHaveTextContent("Riwayat");
    expect(screen.getByTestId("rail-tip")).toHaveAttribute("aria-hidden", "true"); // the control's own name is announced
    fireEvent.mouseLeave(link.parentElement as HTMLElement);
    expect(screen.queryByTestId("rail-tip")).toBeNull();

    fireEvent.focus(link);
    expect(screen.getByTestId("rail-tip")).toHaveTextContent("Riwayat");
    fireEvent.keyDown(link, { key: "Escape" });
    expect(screen.queryByTestId("rail-tip")).toBeNull();

    fireEvent.focus(screen.getByRole("button", { name: "Keluar" }));
    expect(screen.getByTestId("rail-tip")).toHaveTextContent("Keluar");
    fireEvent.blur(screen.getByRole("button", { name: "Keluar" }));
    expect(screen.queryByTestId("rail-tip")).toBeNull();
  });

  it("the language buttons' accessible names START with their visible text (WCAG 2.5.3 label in name)", async () => {
    installFetch(okRoutes());
    mountShell();
    await screen.findByTestId("admin-shell");
    expect(screen.getByRole("button", { name: "ID Bahasa Indonesia" })).toHaveTextContent(/^ID/);
    expect(screen.getByRole("button", { name: "EN English" })).toHaveTextContent(/^EN/);
  });

  it("the theme toggle names the theme it switches to in its tooltip", async () => {
    installFetch(okRoutes());
    mountShell();
    const toggle = await screen.findByRole("button", { name: "Ganti tema" });
    fireEvent.focus(toggle);
    expect(screen.getByTestId("rail-tip")).toHaveTextContent("Gelap");
  });

  it("\"resyncing\" is shown while a resync refetch of the open page runs, then \"live\" (002 T059)", async () => {
    let release: () => void = () => {};
    installFetch({ ...okRoutes(), "GET /admin/api/v1/apps": () => new Promise((r) => { release = () => r({ status: 200, body: { apps: [] } }); }) });
    function AppsProbe() {
      useTopic("apps");
      useQuery({ queryKey: ["apps"], queryFn: () => api.listApps(), staleTime: Infinity });
      return null;
    }
    nav.pathname = "/apps/";
    render(<Providers><SessionGate><AppShell><AppsProbe /></AppShell></SessionGate></Providers>);
    await screen.findByTestId("admin-shell");
    const ws = FakeWebSocket.instances[0];
    await act(async () => goLive(ws));
    await act(async () => { release(); await new Promise((r) => setTimeout(r, 10)); });
    const status = screen.getByTestId("connection-status");
    expect(status).toHaveAttribute("data-connection", "live");
    await sendEvent({ protocol: "3", id: "evt-r", type: "resync", ts: "2026-11-25T01:00:00Z", payload: { topics: ["apps"], reason: "overflow" } });
    expect(status).toHaveAttribute("data-connection", "resyncing");
    expect(status).toHaveTextContent("Menyelaraskan data…");
    await act(async () => { release(); await new Promise((r) => setTimeout(r, 10)); });
    expect(status).toHaveAttribute("data-connection", "live");
  });

  it("the connection dot has a text label (visible on wide screens, always readable by assistive technology)", async () => {
    installFetch(okRoutes());
    mountShell();
    await screen.findByTestId("admin-shell");
    const status = screen.getByRole("status");
    expect(status).toHaveTextContent("Menyambungkan…");
    expect(status).toHaveAttribute("title", "Menyambungkan…");
    await act(async () => goLive(FakeWebSocket.instances[0]));
    expect(status).toHaveTextContent("Terhubung");
    expect(status).toHaveAttribute("title", "Terhubung");
  });
});

describe("theme and language", () => {
  it("the theme toggle switches the dark class on <html>", async () => {
    installFetch(okRoutes());
    mountShell();
    const toggle = await screen.findByRole("button", { name: "Ganti tema" });
    fireEvent.click(toggle);
    await waitFor(() => expect(document.documentElement.classList.contains("dark")).toBe(true));
    fireEvent.click(screen.getByRole("button", { name: "Ganti tema" }));
    await waitFor(() => expect(document.documentElement.classList.contains("dark")).toBe(false));
  });

  it("the language toggle re-renders every string, stores the choice and sets <html lang>", async () => {
    installFetch(okRoutes());
    mountShell();
    await screen.findByTestId("admin-shell");
    expect(screen.getByRole("link", { name: "Riwayat" })).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: /English/ }));
    expect(screen.getByRole("link", { name: "History" })).toBeInTheDocument();
    expect(screen.getByRole("navigation", { name: "Main navigation" })).toBeInTheDocument();
    expect(await screen.findByText("Hello, budi")).toBeInTheDocument();
    expect(window.localStorage.getItem("ad.locale")).toBe("en");
    expect(document.documentElement.lang).toBe("en");
    expect(screen.getByRole("button", { name: /English/ })).toHaveAttribute("aria-pressed", "true");

    fireEvent.click(screen.getByRole("button", { name: /Bahasa Indonesia/ }));
    expect(screen.getByRole("link", { name: "Riwayat" })).toBeInTheDocument();
    expect(document.documentElement.lang).toBe("id");
  });
});

describe("notifications", () => {
  it("collects job results of this session, lists them localized, dismisses and clears", async () => {
    installFetch(okRoutes());
    mountShell();
    await screen.findByTestId("admin-shell");
    const bell = () => screen.getByRole("button", { name: /^Notifikasi/ });
    expect(bell()).toHaveAccessibleName("Notifikasi");

    await sendEvent({ protocol: "3", id: "evt-1", seq: 1, topic: "jobs", type: "job_status", ts: "2026-11-25T01:00:00Z", appId: "a1", jobId: "j1", payload: { status: "failed", tag: "v1.2.3" } });
    await sendEvent({ protocol: "3", id: "evt-2", seq: 2, topic: "jobs", type: "job_status", ts: "2026-11-25T01:01:00Z", appId: "a1", jobId: "j2", payload: { status: "succeeded", tag: "v1.2.4" } });
    expect(bell()).toHaveAccessibleName("Notifikasi: 2 notifikasi belum dibaca");

    fireEvent.click(bell());
    const list = await screen.findByTestId("notification-list");
    const items = within(list).getAllByRole("listitem");
    expect(items).toHaveLength(2);
    expect(items[0]).toHaveTextContent("Deploy v1.2.4 berhasil"); // newest first
    expect(items[1]).toHaveTextContent("Deploy v1.2.3 gagal");

    fireEvent.click(within(items[0]).getByRole("button", { name: "Hapus notifikasi" }));
    expect(within(screen.getByTestId("notification-list")).getAllByRole("listitem")).toHaveLength(1);

    fireEvent.click(screen.getByRole("button", { name: "Hapus semua" }));
    expect(await screen.findByText("Belum ada notifikasi pada sesi ini.")).toBeInTheDocument();
  });

  it("a server notice without text falls back to a localized label", async () => {
    installFetch(okRoutes());
    mountShell();
    await screen.findByTestId("admin-shell");
    await sendEvent({ protocol: "3", id: "evt-3", seq: 3, topic: "summary", type: "notice", ts: "2026-11-25T01:00:00Z", payload: { level: "warning", code: "x" } });
    fireEvent.click(screen.getByRole("button", { name: /^Notifikasi/ }));
    expect(await screen.findByText("Pemberitahuan sistem")).toBeInTheDocument();
  });

  it("another protocol version raises a reload banner and a notification", async () => {
    installFetch(okRoutes());
    mountShell();
    await screen.findByTestId("admin-shell");
    await sendEvent({ protocol: "v1", type: "hello" });
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("Halaman admin ini versi lama. Muat ulang halaman.");
    expect(within(alert).getByRole("button", { name: "Muat ulang halaman" })).toBeInTheDocument();
  });
});

describe("logout", () => {
  it("revokes the session on the server (CSRF header), clears the cache and goes to the login page", async () => {
    const assign = vi.fn();
    vi.stubGlobal("location", { ...window.location, pathname: "/admin/", search: "", hash: "", assign, replace: vi.fn() });
    const api = installFetch({ ...okRoutes(), "DELETE /admin/api/v1/session": () => ({ status: 204 }) });
    mountShell();
    await screen.findByTestId("admin-shell");
    fireEvent.click(screen.getByRole("button", { name: "Keluar" }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/admin/login/"));
    expect(api.count("DELETE", "/admin/api/v1/session")).toBe(1);
    expect(assign).toHaveBeenCalledTimes(1);
  });

  it("a failed logout stays on the page and says so", async () => {
    const assign = vi.fn();
    vi.stubGlobal("location", { ...window.location, pathname: "/admin/", search: "", hash: "", assign, replace: vi.fn() });
    installFetch({ ...okRoutes(), "DELETE /admin/api/v1/session": () => ({ status: 500, body: errorBody("internal_error") }) });
    mountShell();
    await screen.findByTestId("admin-shell");
    fireEvent.click(screen.getByRole("button", { name: "Keluar" }));
    expect(await screen.findByText("Gagal keluar. Coba lagi.")).toBeInTheDocument();
    expect(assign).not.toHaveBeenCalled();
  });
});

describe("mobile navigation (below 768 px): the \"More\" menu", () => {
  it("keeps four sections in the bottom bar; the other three plus theme, language and sign out sit behind a visible \"Lainnya\" button", async () => {
    installFetch(okRoutes());
    mountShell();
    await screen.findByTestId("admin-shell");
    // CSS is not applied in jsdom: assert the classes that hide the rail-only controls below md.
    for (const name of ["GitHub", "Telegram", "Akun"]) {
      expect(screen.getByRole("link", { name }).parentElement).toHaveClass("hidden", "md:inline-flex");
    }
    for (const name of ["Dasbor", "Aplikasi", "Riwayat", "Log sistem"]) {
      expect(screen.getByRole("link", { name }).parentElement).not.toHaveClass("hidden");
    }
    expect(screen.getByRole("button", { name: "Ganti tema" }).closest("div.hidden")).not.toBeNull();
    expect(screen.getByRole("button", { name: "Lainnya" })).toHaveClass("md:hidden");
  });

  it("opens a dialog with labelled links, the theme switch, the language toggle and sign out", async () => {
    const assign = vi.fn();
    vi.stubGlobal("location", { ...window.location, pathname: "/admin/", search: "", hash: "", assign, replace: vi.fn() });
    const api = installFetch({ ...okRoutes(), "DELETE /admin/api/v1/session": () => ({ status: 204 }) });
    mountShell();
    await screen.findByTestId("admin-shell");
    fireEvent.click(screen.getByRole("button", { name: "Lainnya" }));
    const dialog = await screen.findByRole("dialog", { name: "Opsi lainnya" });
    for (const [name, href] of [["GitHub", /^\/settings\/github\/?$/], ["Telegram", /^\/settings\/telegram\/?$/], ["Akun", /^\/account\/?$/]] as const) {
      expect(within(dialog).getByRole("link", { name }).getAttribute("href")).toMatch(href);
    }

    fireEvent.click(within(dialog).getByRole("button", { name: "Ganti tema" }));
    await waitFor(() => expect(document.documentElement.classList.contains("dark")).toBe(true));

    fireEvent.click(within(dialog).getByRole("button", { name: /English/ }));
    expect(await screen.findByRole("dialog", { name: "More options" })).toBeInTheDocument();
    expect(window.localStorage.getItem("ad.locale")).toBe("en");

    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Sign out" }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/admin/login/"));
    expect(api.count("DELETE", "/admin/api/v1/session")).toBe(1);
  });

  it("a failed sign out from the menu says so inside the dialog", async () => {
    vi.stubGlobal("location", { ...window.location, pathname: "/admin/", search: "", hash: "", assign: vi.fn(), replace: vi.fn() });
    installFetch({ ...okRoutes(), "DELETE /admin/api/v1/session": () => ({ status: 500, body: errorBody("internal_error") }) });
    mountShell();
    await screen.findByTestId("admin-shell");
    fireEvent.click(screen.getByRole("button", { name: "Lainnya" }));
    const dialog = await screen.findByRole("dialog", { name: "Opsi lainnya" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Keluar" }));
    expect(await within(dialog).findByText("Gagal keluar. Coba lagi.")).toBeInTheDocument();
  });

  it("T101-pre: the \"Lainnya\" button is active (aria-expanded + active style) while the dialog is open", async () => {
    installFetch(okRoutes());
    mountShell();
    await screen.findByTestId("admin-shell");
    const more = screen.getByRole("button", { name: "Lainnya" });
    expect(more).toHaveAttribute("aria-expanded", "false");
    expect(more).not.toHaveClass("bg-rail-active");
    fireEvent.click(more);
    await screen.findByRole("dialog", { name: "Opsi lainnya" });
    expect(more).toHaveAttribute("aria-expanded", "true");
    expect(more).toHaveClass("bg-rail-active");
  });

  it("T101-pre: touch targets in the dialog are >= 44 px (close button, language buttons) and it keeps a side margin and the card radius", async () => {
    installFetch(okRoutes());
    mountShell();
    await screen.findByTestId("admin-shell");
    fireEvent.click(screen.getByRole("button", { name: "Lainnya" }));
    const dialog = await screen.findByRole("dialog", { name: "Opsi lainnya" });
    expect(within(dialog).getByTestId("dialog-close")).toHaveClass("size-11");
    for (const b of within(dialog).getAllByRole("button", { name: /Bahasa Indonesia|English/ })) {
      expect(b).toHaveClass("min-h-11", "min-w-11");
    }
    // jsdom has no layout: assert the classes that give the 12 px side margin and the card radius.
    expect(dialog.className).toContain("w-[calc(100%-1.5rem)]");
    expect(dialog.className).toContain("rounded-card");
  });

  it("the \"Lainnya\" button is marked current when a hidden section is open", async () => {
    installFetch(okRoutes());
    mountShell("/account/");
    await screen.findByTestId("admin-shell");
    expect(screen.getByRole("button", { name: "Lainnya" })).toHaveClass("bg-rail-active");
  });
});
