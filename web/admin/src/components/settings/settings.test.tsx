// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { SystemLogsView } from "@/components/logs/SystemLogsView";
import { SessionGate } from "@/components/shell/SessionGate";
import { FakeWebSocket, Providers, SESSION, ackSubs, errorBody, goLive, installFakeWebSocket, installFetch } from "@/components/shell/testUtils";
import type { Handler } from "@/components/shell/testUtils";
import { resetAuthStateForTests } from "@/lib/api/client";
import { GitHubSettings } from "./GitHubSettings";
import { GitLabSettings } from "./GitLabSettings";
import { TelegramSettings } from "./TelegramSettings";

vi.mock("next/navigation", () => ({
  usePathname: () => "/settings",
  useRouter: () => ({ push: vi.fn(), replace: vi.fn(), prefetch: vi.fn() }),
  useSearchParams: () => new URLSearchParams(),
}));

const U = "/admin/api/v1";
const STATS = { generatedAt: "", range: "7d", tz: "UTC", apps: { total: 0, enabled: 0 }, deploys24h: { total: 0, succeeded: 0, failed: 0, canceled: 0 }, active: { running: 0, queued: 0 }, successRate: { succeeded: 0, total: 0, rate: null }, daily: [], rollbacks: { count: 0 }, recent: [] };

function base(extra: Record<string, Handler> = {}): Record<string, Handler> {
  return { [`GET ${U}/session`]: () => ({ status: 200, body: SESSION }), [`GET ${U}/stats`]: () => ({ status: 200, body: STATS }), ...extra };
}
function mount(ui: React.ReactNode) {
  return render(
    <Providers>
      <SessionGate>{ui}</SessionGate>
    </Providers>,
  );
}
const bodies = (api: ReturnType<typeof installFetch>, method: string, path: string) => api.calls.filter((c) => c.method === method && c.path === path).map((c) => c.body as Record<string, unknown>);

beforeEach(() => {
  resetAuthStateForTests();
  installFakeWebSocket();
  window.localStorage.setItem("ad.locale", "id");
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("System logs (FR-029, FR-058)", () => {
  it("shows the newest line first, the service name and the truncated notice; the selector refetches", async () => {
    const api = installFetch(base({ [`GET ${U}/system/logs`]: () => ({ status: 200, body: { log: "old\nnew\n", truncated: true, service: "auto-deploy.service" } }) }));
    mount(<SystemLogsView />);
    const pre = await screen.findByTestId("system-logs-text");
    await waitFor(() => expect(pre.textContent).toBe("new\nold"));
    expect(screen.getByText("Service: auto-deploy.service")).toBeInTheDocument();
    expect(await screen.findByTestId("logs-truncated")).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText("Tampilkan"), { target: { value: "500" } });
    await waitFor(() => expect(api.mock.mock.calls.some((c) => String(c[0]).includes("/system/logs?lines=500"))).toBe(true));
    fireEvent.click(screen.getByRole("button", { name: "Muat ulang" }));
  });

  const LOGS = { log: "old\nnew\n", truncated: false, service: "auto-deploy.service", cursor: "s=1;i=9" };
  const lines = (...messages: string[]) => ({ protocol: "3", id: "evt-l", topic: "logs:system", type: "logs.lines", ts: new Date().toISOString(), payload: { lines: messages.map((message) => ({ ts: "2026-11-25T10:00:00Z", priority: 6, message })), cursor: "s=2" } });
  const logsSubs = () => FakeWebSocket.instances[0].ops().filter((o) => o.op === "sub" && o.topics.some((t) => typeof t !== "string" && t.name === "logs:system"));

  it("live mode is ON when the page opens (Q-5=A): logs:system after the snapshot cursor, streamed lines on top, no polling (002 T056)", async () => {
    const api = installFetch(base({ [`GET ${U}/system/logs`]: () => ({ status: 200, body: LOGS }) }));
    mount(<SystemLogsView />);
    const pre = await screen.findByTestId("system-logs-text");
    await waitFor(() => expect(pre.textContent).toBe("new\nold"));
    await act(async () => goLive(FakeWebSocket.instances[0]));
    expect(logsSubs().map((o) => o.topics)).toEqual([[{ name: "logs:system", after: "s=1;i=9" }]]);
    expect(screen.getByTestId("logs-live-status")).toHaveTextContent("Langsung");
    await act(async () => FakeWebSocket.instances[0].emit(lines("line A", "line B")));
    expect(pre.textContent).toBe("2026-11-25T10:00:00Z line B\n2026-11-25T10:00:00Z line A\nnew\nold");
    await act(async () => { await new Promise((r) => setTimeout(r, 300)); });
    expect(api.count("GET", `${U}/system/logs`)).toBe(1); // no polling (the old view refetched every 10 s)
    expect(screen.queryByLabelText(/Muat ulang otomatis/)).toBeNull();
  });

  it("Pause holds new lines and says how many arrived; Resume shows them; the log region is not a live region", async () => {
    installFetch(base({ [`GET ${U}/system/logs`]: () => ({ status: 200, body: LOGS }) }));
    mount(<SystemLogsView />);
    const pre = await screen.findByTestId("system-logs-text");
    await waitFor(() => expect(pre.textContent).toBe("new\nold"));
    await act(async () => goLive(FakeWebSocket.instances[0]));
    expect(pre).not.toHaveAttribute("aria-live");
    expect(screen.getByTestId("logs-live-status")).toHaveAttribute("aria-live", "polite");
    fireEvent.click(screen.getByRole("button", { name: "Jeda" }));
    expect(screen.getByRole("button", { name: "Lanjutkan" })).toHaveAttribute("aria-pressed", "true");
    await act(async () => FakeWebSocket.instances[0].emit(lines("x", "y", "z")));
    expect(pre.textContent).toBe("new\nold");
    expect(screen.getByTestId("logs-live-status")).toHaveTextContent("3 baris baru");
    fireEvent.click(screen.getByRole("button", { name: "Lanjutkan" }));
    expect(pre.textContent).toBe("2026-11-25T10:00:00Z z\n2026-11-25T10:00:00Z y\n2026-11-25T10:00:00Z x\nnew\nold");
  });

  it("a rate gap is shown; cursor_behind reloads the snapshot ONCE and continues after its new cursor", async () => {
    let n = 0;
    const api = installFetch(base({ [`GET ${U}/system/logs`]: () => ({ status: 200, body: { ...LOGS, cursor: `s=${++n}` } }) }));
    mount(<SystemLogsView />);
    const pre = await screen.findByTestId("system-logs-text");
    await waitFor(() => expect(pre.textContent).toBe("new\nold"));
    await act(async () => goLive(FakeWebSocket.instances[0]));
    await act(async () => FakeWebSocket.instances[0].emit({ protocol: "3", id: "g", topic: "logs:system", type: "logs.gap", ts: new Date().toISOString(), payload: { dropped: 42, reason: "rate" } }));
    expect(screen.getByTestId("logs-gap")).toHaveTextContent("42 baris terlewati");
    await act(async () => FakeWebSocket.instances[0].emit({ protocol: "3", id: "h", topic: "logs:system", type: "logs.gap", ts: new Date().toISOString(), payload: { dropped: 0, reason: "cursor_behind" } }));
    await waitFor(() => expect(api.count("GET", `${U}/system/logs`)).toBe(2));
    await act(async () => { await new Promise((r) => setTimeout(r, 50)); ackSubs(FakeWebSocket.instances[0]); });
    await waitFor(() => expect(logsSubs().map((o) => o.topics[0])).toEqual([{ name: "logs:system", after: "s=1" }, { name: "logs:system", after: "s=2" }]));
  });

  it("the journal being unavailable on the server is said once on the page", async () => {
    installFetch(base({ [`GET ${U}/system/logs`]: () => ({ status: 200, body: LOGS }) }));
    mount(<SystemLogsView />);
    await screen.findByTestId("system-logs-text");
    await act(async () => goLive(FakeWebSocket.instances[0]));
    await act(async () => FakeWebSocket.instances[0].emit({ protocol: "3", id: "n", seq: 3, topic: "summary", type: "notice", ts: new Date().toISOString(), payload: { level: "warning", code: "logs_unavailable", message: "x" } }));
    expect(screen.getByTestId("logs-unavailable")).toHaveTextContent("Log langsung tidak tersedia di server ini.");
  });

  it("a failed load shows a localized error, never the raw server text", async () => {
    installFetch(base({ [`GET ${U}/system/logs`]: () => ({ status: 500, body: errorBody("internal_error") }) }));
    mount(<SystemLogsView />);
    expect(await screen.findByText("Log sistem tidak dapat dimuat.")).toBeInTheDocument();
    expect(screen.getByText("Terjadi kesalahan di server.")).toBeInTheDocument();
    expect(screen.queryByText("english server text")).toBeNull();
  });
});

describe("GitHub settings (B27, FR-029)", () => {
  const cfg = (over: object = {}) => ({ config: { token: "****wxyz", hasToken: true, source: "database", ...over } });

  it("shows the masked token as status only and never puts it into the input", async () => {
    installFetch(base({ [`GET ${U}/github`]: () => ({ status: 200, body: cfg() }) }));
    mount(<GitHubSettings />);
    expect(await screen.findByText("Token tersimpan: ****wxyz")).toBeInTheDocument();
    expect(screen.getByLabelText("Token baru")).toHaveValue("");
  });

  it("saving without typing a token sends nothing (masked value is never sent back)", async () => {
    const api = installFetch(base({ [`GET ${U}/github`]: () => ({ status: 200, body: cfg() }) }));
    mount(<GitHubSettings />);
    await screen.findByText("Token tersimpan: ****wxyz");
    fireEvent.click(screen.getByRole("button", { name: "Simpan token" }));
    expect(await screen.findByText("Isi token baru terlebih dahulu.")).toBeInTheDocument();
    expect(api.calls.some((c) => c.method === "POST")).toBe(false);
  });

  it("a typed token is sent once and the input is cleared; the status follows the response", async () => {
    let stored = cfg();
    const api = installFetch(base({ [`GET ${U}/github`]: () => ({ status: 200, body: stored }), [`POST ${U}/github`]: () => { stored = cfg({ token: "****1234" }); return { status: 200, body: { status: "updated", ...stored } }; } }));
    mount(<GitHubSettings />);
    await screen.findByText("Token tersimpan: ****wxyz");
    fireEvent.change(screen.getByLabelText("Token baru"), { target: { value: "ghp_new1234" } });
    fireEvent.click(screen.getByRole("button", { name: "Simpan token" }));
    expect(await screen.findByText("Token GitHub disimpan.")).toBeInTheDocument();
    expect(bodies(api, "POST", `${U}/github`)).toEqual([{ token: "ghp_new1234" }]);
    expect(screen.getByLabelText("Token baru")).toHaveValue("");
    expect(await screen.findByText("Token tersimpan: ****1234")).toBeInTheDocument();
  });

  it("remove token asks first, then sends clear:true (and no token)", async () => {
    const api = installFetch(base({ [`GET ${U}/github`]: () => ({ status: 200, body: cfg() }), [`POST ${U}/github`]: () => ({ status: 200, body: { status: "updated", ...cfg({ token: "", hasToken: false }) } }) }));
    mount(<GitHubSettings />);
    await screen.findByText("Token tersimpan: ****wxyz");
    fireEvent.click(screen.getByRole("button", { name: "Hapus token" }));
    expect(await screen.findByText("Hapus token GitHub?")).toBeInTheDocument();
    expect(api.calls.some((c) => c.method === "POST")).toBe(false); // nothing before confirming
    fireEvent.click(screen.getByRole("button", { name: "Ya, hapus token" }));
    expect(await screen.findByText("Token GitHub dihapus.")).toBeInTheDocument();
    expect(bodies(api, "POST", `${U}/github`)).toEqual([{ clear: true }]);
    expect(await screen.findByText("Belum ada token tersimpan.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Hapus token" })).toBeDisabled();
  });
});

describe("GitLab settings (003)", () => {
  const gl = (over: object = {}) => ({ baseUrl: "https://gitlab.com", tokenSet: true, tokenSource: "database", ...over });
  const G = `${U}/settings/gitlab`;

  it("shows the base URL in its input, whether a token is set and its source; the token input starts empty", async () => {
    installFetch(base({ [`GET ${G}`]: () => ({ status: 200, body: gl({ tokenSource: "environment" }) }) }));
    mount(<GitLabSettings />);
    expect(await screen.findByText("Token tersimpan.")).toBeInTheDocument();
    expect(screen.getByTestId("gitlab-status")).toHaveTextContent("Sumber: variabel lingkungan");
    expect(screen.getByLabelText("URL GitLab")).toHaveValue("https://gitlab.com");
    const token = screen.getByLabelText("Token baru");
    expect(token).toHaveValue("");
    expect(token).toHaveAttribute("type", "password");
  });

  it("no token: says so, no source line, remove is disabled", async () => {
    installFetch(base({ [`GET ${G}`]: () => ({ status: 200, body: gl({ tokenSet: false, tokenSource: "none" }) }) }));
    mount(<GitLabSettings />);
    expect(await screen.findByText("Belum ada token tersimpan.")).toBeInTheDocument();
    expect(screen.getByTestId("gitlab-status")).not.toHaveTextContent("Sumber");
    expect(screen.getByRole("button", { name: "Hapus token" })).toBeDisabled();
  });

  it("saving with an empty token sends only the base URL (PUT, CSRF headers); a typed token is sent once and cleared", async () => {
    let stored = gl({ tokenSet: false, tokenSource: "none" });
    const headers: Record<string, string>[] = [];
    const api = installFetch(
      base({
        [`GET ${G}`]: () => ({ status: 200, body: stored }),
        [`PUT ${G}`]: (req) => {
          headers.push(req.headers as Record<string, string>);
          const b = JSON.parse(String(req.body)) as { baseUrl?: string; token?: string };
          stored = gl({ baseUrl: b.baseUrl ?? stored.baseUrl, tokenSet: stored.tokenSet || !!b.token, tokenSource: stored.tokenSet || b.token ? "database" : "none" });
          return { status: 200, body: { status: "updated", ...stored } };
        },
      }),
    );
    mount(<GitLabSettings />);
    await screen.findByText("Belum ada token tersimpan.");
    fireEvent.change(screen.getByLabelText("URL GitLab"), { target: { value: "https://gitlab.example.com" } });
    fireEvent.click(screen.getByRole("button", { name: "Simpan pengaturan" }));
    expect(await screen.findByText("Pengaturan GitLab disimpan.")).toBeInTheDocument();
    expect(bodies(api, "PUT", G)).toEqual([{ baseUrl: "https://gitlab.example.com" }]);
    expect(headers[0]).toMatchObject({ "X-Admin-Request": "true", "Content-Type": "application/json" });
    expect(headers[0]["X-Admin-Client"]).toBeTruthy();
    fireEvent.change(screen.getByLabelText("Token baru"), { target: { value: "glpat-secret" } });
    fireEvent.click(screen.getByRole("button", { name: "Simpan pengaturan" }));
    await waitFor(() => expect(bodies(api, "PUT", G)).toHaveLength(2));
    expect(bodies(api, "PUT", G)[1]).toEqual({ baseUrl: "https://gitlab.example.com", token: "glpat-secret" });
    expect(await screen.findByText("Token tersimpan.")).toBeInTheDocument();
    expect(screen.getByLabelText("Token baru")).toHaveValue("");
    expect(screen.getByLabelText("URL GitLab")).toHaveValue("https://gitlab.example.com");
  });

  it("a base URL that is not http(s) is rejected client-side and nothing is sent", async () => {
    const api = installFetch(base({ [`GET ${G}`]: () => ({ status: 200, body: gl() }) }));
    mount(<GitLabSettings />);
    await screen.findByText("Token tersimpan.");
    fireEvent.change(screen.getByLabelText("URL GitLab"), { target: { value: "ftp://gitlab.example.com" } });
    fireEvent.click(screen.getByRole("button", { name: "Simpan pengaturan" }));
    expect(await screen.findByText("Isi URL yang diawali http:// atau https://.")).toBeInTheDocument();
    expect(screen.getByLabelText("URL GitLab")).toHaveAttribute("aria-invalid", "true");
    expect(api.calls.some((c) => c.method === "PUT")).toBe(false);
  });

  it("a server 400 is shown localized and the typed values stay", async () => {
    installFetch(base({ [`GET ${G}`]: () => ({ status: 200, body: gl() }), [`PUT ${G}`]: () => ({ status: 400, body: errorBody("validation_failed") }) }));
    mount(<GitLabSettings />);
    await screen.findByText("Token tersimpan.");
    fireEvent.change(screen.getByLabelText("URL GitLab"), { target: { value: "https://bad.example" } });
    fireEvent.click(screen.getByRole("button", { name: "Simpan pengaturan" }));
    expect(await screen.findByText("Data tidak valid. Periksa kolom yang ditandai.")).toBeInTheDocument();
    expect(screen.getByLabelText("URL GitLab")).toHaveValue("https://bad.example");
  });

  it("remove token asks first, then sends clearToken:true only", async () => {
    const api = installFetch(base({ [`GET ${G}`]: () => ({ status: 200, body: gl() }), [`PUT ${G}`]: () => ({ status: 200, body: { status: "updated", ...gl({ tokenSet: false, tokenSource: "none" }) } }) }));
    mount(<GitLabSettings />);
    await screen.findByText("Token tersimpan.");
    fireEvent.click(screen.getByRole("button", { name: "Hapus token" }));
    expect(await screen.findByText("Hapus token GitLab?")).toBeInTheDocument();
    expect(api.calls.some((c) => c.method === "PUT")).toBe(false);
    fireEvent.click(screen.getByRole("button", { name: "Ya, hapus token" }));
    expect(await screen.findByText("Token GitLab dihapus.")).toBeInTheDocument();
    expect(bodies(api, "PUT", G)).toEqual([{ clearToken: true }]);
    expect(await screen.findByText("Belum ada token tersimpan.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Hapus token" })).toBeDisabled();
  });

  it("a failed load shows a localized error with retry", async () => {
    installFetch(base({ [`GET ${G}`]: () => ({ status: 500, body: errorBody("internal_error") }) }));
    mount(<GitLabSettings />);
    expect(await screen.findByText("Pengaturan GitLab tidak dapat dimuat.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Coba lagi" })).toBeInTheDocument();
  });
});

describe("Telegram settings (B27, FR-029)", () => {
  const tg = (over: object = {}) => ({ config: { appId: 12345, appHash: "************abcd", botToken: "*****wxyz", chatUsername: "@ops", enabled: true, ...over } });
  const routes = (config = tg(), extra: Record<string, Handler> = {}) => base({ [`GET ${U}/telegram`]: () => ({ status: 200, body: config }), ...extra });

  it("masked secrets are status text only; the inputs start empty", async () => {
    installFetch(routes());
    mount(<TelegramSettings />);
    expect(await screen.findByTestId("tg-app-hash-status")).toHaveTextContent("Tersimpan: ************abcd");
    expect(screen.getByTestId("tg-bot-token-status")).toHaveTextContent("Tersimpan: *****wxyz");
    expect(screen.getByLabelText("App Hash")).toHaveValue("");
    expect(screen.getByLabelText("Bot token")).toHaveValue("");
    expect(screen.getByLabelText("App ID")).toHaveValue(12345);
    expect(screen.getByLabelText("Username chat")).toHaveValue("@ops");
  });

  it("saving with untouched secrets sends no appHash/botToken and no clear flag", async () => {
    const api = installFetch(routes(tg(), { [`POST ${U}/telegram`]: () => ({ status: 200, body: { status: "updated", ...tg() } }) }));
    mount(<TelegramSettings />);
    await screen.findByTestId("tg-app-hash-status");
    fireEvent.change(screen.getByLabelText("Username chat"), { target: { value: "@new_chat" } });
    fireEvent.click(screen.getByRole("button", { name: "Simpan pengaturan" }));
    expect(await screen.findByText("Pengaturan Telegram disimpan.")).toBeInTheDocument();
    const [body] = bodies(api, "POST", `${U}/telegram`);
    expect(body).toEqual({ appId: 12345, chatUsername: "@new_chat", enabled: true, clearAppHash: false, clearBotToken: false });
    expect(JSON.stringify(body)).not.toContain("****");
  });

  it("a typed secret is sent; others are kept", async () => {
    const api = installFetch(routes(tg(), { [`POST ${U}/telegram`]: () => ({ status: 200, body: { status: "updated", ...tg({ botToken: "*****9999" }) } }) }));
    mount(<TelegramSettings />);
    await screen.findByTestId("tg-app-hash-status");
    fireEvent.change(screen.getByLabelText("Bot token"), { target: { value: "123:newtoken9999" } });
    fireEvent.click(screen.getByRole("button", { name: "Simpan pengaturan" }));
    await screen.findByText("Pengaturan Telegram disimpan.");
    const [body] = bodies(api, "POST", `${U}/telegram`);
    expect(body).toMatchObject({ botToken: "123:newtoken9999", clearBotToken: false });
    expect(body).not.toHaveProperty("appHash");
  });

  it("clear buttons send clearAppHash / clearBotToken (not a generic clear) after a confirmation", async () => {
    const api = installFetch(routes(tg(), { [`POST ${U}/telegram`]: () => ({ status: 200, body: { status: "updated", ...tg({ botToken: "", enabled: false }) } }) }));
    mount(<TelegramSettings />);
    await screen.findByTestId("tg-bot-token-status");
    fireEvent.click(screen.getByRole("button", { name: "Hapus bot token" }));
    expect(await screen.findByText("Hapus bot token?")).toBeInTheDocument();
    expect(api.calls.some((c) => c.method === "POST")).toBe(false);
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Ya, hapus" }));
    expect(await screen.findByText("bot token dihapus.")).toBeInTheDocument();
    const [body] = bodies(api, "POST", `${U}/telegram`);
    expect(body).toMatchObject({ clearBotToken: true, clearAppHash: false, enabled: false, appId: 12345, chatUsername: "@ops" });
    expect(body).not.toHaveProperty("clear");
    expect(body).not.toHaveProperty("botToken");
    expect(await screen.findByTestId("tg-bot-token-status")).toHaveTextContent("Belum diatur");
  });

  it("enabling without the required values is explained client-side and sends nothing", async () => {
    const api = installFetch(routes(tg({ appId: 0, appHash: "", botToken: "", chatUsername: "", enabled: false })));
    mount(<TelegramSettings />);
    await screen.findByTestId("tg-app-hash-status");
    fireEvent.click(screen.getByRole("switch", { name: "Aktifkan notifikasi" }));
    fireEvent.click(screen.getByRole("button", { name: "Simpan pengaturan" }));
    expect((await screen.findAllByText("Wajib diisi saat notifikasi diaktifkan.")).length).toBe(4);
    expect(screen.getByLabelText("App ID")).toHaveAttribute("aria-invalid", "true");
    expect(api.calls.some((c) => c.method === "POST")).toBe(false);
  });

  it("a server error is shown localized and the typed values stay", async () => {
    installFetch(routes(tg(), { [`POST ${U}/telegram`]: () => ({ status: 400, body: errorBody("validation_failed") }) }));
    mount(<TelegramSettings />);
    await screen.findByTestId("tg-app-hash-status");
    fireEvent.change(screen.getByLabelText("Bot token"), { target: { value: "typed" } });
    fireEvent.click(screen.getByRole("button", { name: "Simpan pengaturan" }));
    expect(await screen.findByText("Data tidak valid. Periksa kolom yang ditandai.")).toBeInTheDocument();
    expect(screen.getByLabelText("Bot token")).toHaveValue("typed");
  });
});

describe("settings changed in another session (002 T058, FR-004, FR-017)", () => {
  const tg = (over: object = {}) => ({ config: { appId: 12345, appHash: "************abcd", botToken: "*****wxyz", chatUsername: "@ops", enabled: true, ...over } });
  const changed = (section: string, seq: number, origin = "c-99999999") => ({ protocol: "3", id: `evt-${seq}`, seq, topic: "settings", type: "settings.changed", ts: new Date().toISOString(), origin, payload: { section } });

  it("an untouched Telegram form follows a change saved elsewhere: ONE GET /telegram after settings.changed, none on focus", async () => {
    let config = tg();
    const api = installFetch(base({ [`GET ${U}/telegram`]: () => ({ status: 200, body: config }) }));
    mount(<TelegramSettings />);
    await screen.findByTestId("tg-app-hash-status");
    await act(async () => goLive(FakeWebSocket.instances[0]));
    expect(FakeWebSocket.instances[0].subscribedTopics()).toContain("settings");
    await act(async () => { window.dispatchEvent(new Event("visibilitychange")); await new Promise((r) => setTimeout(r, 50)); });
    expect(api.count("GET", `${U}/telegram`)).toBe(1);
    config = tg({ chatUsername: "@elsewhere" });
    await act(async () => FakeWebSocket.instances[0].emit(changed("telegram", 5)));
    await waitFor(() => expect(screen.getByLabelText("Username chat")).toHaveValue("@elsewhere"));
    expect(api.count("GET", `${U}/telegram`)).toBe(2);
    expect(screen.queryByTestId("settings-conflict")).toBeNull();
  });

  it("while typing, a Telegram change elsewhere keeps the typing and says so; Reload applies the saved values; our own save raises nothing", async () => {
    let config = tg();
    installFetch(base({ [`GET ${U}/telegram`]: () => ({ status: 200, body: config }), [`POST ${U}/telegram`]: () => ({ status: 200, body: { status: "updated", ...tg({ chatUsername: "@mine" }) } }) }));
    mount(<TelegramSettings />);
    await screen.findByTestId("tg-app-hash-status");
    await act(async () => goLive(FakeWebSocket.instances[0]));
    fireEvent.change(screen.getByLabelText("Username chat"), { target: { value: "@typing" } });
    config = tg({ chatUsername: "@elsewhere" });
    await act(async () => FakeWebSocket.instances[0].emit(changed("telegram", 6)));
    const notice = await screen.findByTestId("settings-conflict");
    expect(notice).toHaveAttribute("role", "status");
    expect(screen.getByLabelText("Username chat")).toHaveValue("@typing");
    fireEvent.click(within(notice).getByRole("button", { name: "Muat ulang" }));
    expect(screen.getByLabelText("Username chat")).toHaveValue("@elsewhere");
    expect(screen.queryByTestId("settings-conflict")).toBeNull();
    fireEvent.change(screen.getByLabelText("Username chat"), { target: { value: "@mine" } });
    fireEvent.click(screen.getByRole("button", { name: "Simpan pengaturan" }));
    await screen.findByText("Pengaturan Telegram disimpan.");
    await act(async () => FakeWebSocket.instances[0].emit(changed("telegram", 7, "c-0000test")));
    await act(async () => { await new Promise((r) => setTimeout(r, 400)); });
    expect(screen.queryByTestId("settings-conflict")).toBeNull();
    expect(screen.getByLabelText("Username chat")).toHaveValue("@mine");
  });

  it("GitLab: an untouched form follows settings.changed {section: gitlab} with ONE refetch; typing is kept and announced", async () => {
    let config = { baseUrl: "https://gitlab.com", tokenSet: false, tokenSource: "none" };
    const api = installFetch(base({ [`GET ${U}/settings/gitlab`]: () => ({ status: 200, body: config }) }));
    mount(<GitLabSettings />);
    await screen.findByText("Belum ada token tersimpan.");
    await act(async () => goLive(FakeWebSocket.instances[0]));
    expect(FakeWebSocket.instances[0].subscribedTopics()).toContain("settings");
    config = { baseUrl: "https://gitlab.example.com", tokenSet: true, tokenSource: "database" };
    await act(async () => FakeWebSocket.instances[0].emit(changed("gitlab", 9)));
    await waitFor(() => expect(screen.getByLabelText("URL GitLab")).toHaveValue("https://gitlab.example.com"));
    expect(screen.getByText("Token tersimpan.")).toBeInTheDocument();
    expect(api.count("GET", `${U}/settings/gitlab`)).toBe(2);
    expect(screen.queryByTestId("settings-conflict")).toBeNull();
    fireEvent.change(screen.getByLabelText("Token baru"), { target: { value: "glpat-typing" } });
    config = { baseUrl: "https://gitlab.other.com", tokenSet: true, tokenSource: "database" };
    await act(async () => FakeWebSocket.instances[0].emit(changed("gitlab", 10)));
    const notice = await screen.findByTestId("settings-conflict");
    expect(screen.getByLabelText("Token baru")).toHaveValue("glpat-typing");
    expect(screen.getByLabelText("URL GitLab")).toHaveValue("https://gitlab.example.com");
    fireEvent.click(within(notice).getByRole("button", { name: "Muat ulang" }));
    expect(screen.getByLabelText("URL GitLab")).toHaveValue("https://gitlab.other.com");
    expect(screen.getByLabelText("Token baru")).toHaveValue("");
  });

  it("GitHub: a token being typed is kept when the token is changed elsewhere; the status follows", async () => {
    let config = { config: { token: "****wxyz", hasToken: true, source: "db" } };
    installFetch(base({ [`GET ${U}/github`]: () => ({ status: 200, body: config }) }));
    mount(<GitHubSettings />);
    await screen.findByText("Token tersimpan: ****wxyz");
    await act(async () => goLive(FakeWebSocket.instances[0]));
    fireEvent.change(screen.getByLabelText("Token baru"), { target: { value: "ghp_typing" } });
    config = { config: { token: "****abcd", hasToken: true, source: "db" } };
    await act(async () => FakeWebSocket.instances[0].emit(changed("github", 8)));
    await screen.findByText("Token tersimpan: ****abcd");
    expect(screen.getByTestId("settings-conflict")).toBeInTheDocument();
    expect(screen.getByLabelText("Token baru")).toHaveValue("ghp_typing");
  });
});
