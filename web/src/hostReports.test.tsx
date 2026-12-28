import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { describe, expect, it, vi } from "vitest";

import { App } from "./App";
import type { Agent, DoctorReports } from "./api";
import { englishTranslation, formatWhen } from "./i18n";
import { doctorReport, emptyOverview, server } from "./test/server";

// ADR 007: each host keeps its own report. A run on one machine no longer replaces another's,
// an old report fades instead of looking healthy forever, and an older doctor's report is
// shown as such.
describe("doctor reports per host", () => {
  it("shows each host apart, greys an old report and names an older doctor's", async () => {
    const fresh = new Date(Date.now() - 60 * 60 * 1000).toISOString();
    const old = new Date(Date.now() - 3 * 24 * 60 * 60 * 1000).toISOString();
    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json(emptyOverview)),
      http.get("*/v1/ui/doctor", () =>
        HttpResponse.json({
          hosts: [
            { ...doctorReport, host: "mac", checked_at: fresh },
            { ...doctorReport, host: "pc", checked_at: old },
            { ...doctorReport, host: "unknown", checked_at: null },
          ],
        } satisfies DoctorReports),
      ),
    );
    render(<App connect={() => () => {}} />);
    const mac = await screen.findByRole("region", { name: "mac" });
    const pc = screen.getByRole("region", { name: "pc" });
    const unknown = screen.getByRole("region", { name: englishTranslation.operator.doctorUnknownHost });
    expect(within(mac).getByRole("heading", { name: "mac" })).toBeVisible();
    expect(mac.dataset.stale).toBe("no");
    expect(within(mac).queryByText(/more than a day ago/)).toBeNull();
    expect(pc.dataset.stale).toBe("yes");
    expect(within(pc).getByText(/more than a day ago/)).toBeVisible();
    expect(within(unknown).getByRole("heading", { name: "A doctor too old to name its machine" })).toBeVisible();
    expect(unknown.dataset.stale).toBe("yes");
    // No check time to show, only the note that the report is too old to trust.
    expect(within(unknown).queryByText(/^Checked (?!more)/)).toBeNull();
  });

  it("says no report is stored when no host has reported", async () => {
    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json(emptyOverview)),
      http.get("*/v1/ui/doctor", () => HttpResponse.json({ hosts: [] } satisfies DoctorReports)),
    );
    render(<App connect={() => () => {}} />);
    expect(await screen.findByText(/No doctor report is stored yet/)).toBeVisible();
    expect(document.querySelector(".host-report")).toBeNull();
  });
});

describe("the summary per computer", () => {
  const session = { id: "a", name: "", client: "claude", host: "", repository_id: "rp_iris", worktree: "/w", branch: "main", state: "active", last_seen: null };

  it("puts when a computer was last seen beside its last report, and marks what is old, missing or unknown", async () => {
    const fresh = new Date(Date.now() - 60 * 60 * 1000).toISOString();
    const old = new Date(Date.now() - 3 * 24 * 60 * 60 * 1000).toISOString();
    const now = new Date().toISOString();
    const ahead = new Date(Date.now() + 5 * 60 * 60 * 1000).toISOString();
    const client = { client: "claude", version: "", status: "ok" as const, detail: "", last_hook_at: "" };
    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json({
        ...emptyOverview,
        agents: [
          { ...session, id: "a1", name: "one", host: "tower", last_seen: old, hook_seen: now },
          { ...session, id: "a2", name: "two", host: "tower", last_seen: old },
          { ...session, id: "a3", name: "three", host: "bare" },
          { ...session, id: "a5", name: "five", host: "bench", last_seen: old },
          { ...session, id: "a4", name: "human", host: "operator", client: "human", last_seen: now },
        ],
      })),
      http.get("*/v1/ui/doctor", () => HttpResponse.json({
        hosts: [
          { host: "tower", checked_at: old, clients: [client, { ...client, client: "codex" }, { ...client, client: "kimi", status: "slow" }] },
          // Its sessions have ended, so only the hub knows when it was seen, whatever its report claims.
          { host: "laptop", checked_at: fresh, last_seen: now, clients: [{ ...client, last_hook_at: ahead }] },
          { host: "shed", checked_at: "yesterday", clients: [{ ...client, last_hook_at: fresh }] },
          { host: "unknown", checked_at: null, clients: [client] },
        ],
        // Neither ran doctor. One has a listed session that is older than one that ended.
        unreported: [{ host: "attic", last_seen: old }, { host: "bench", last_seen: fresh }],
      } satisfies DoctorReports)),
    );
    render(<App connect={() => () => {}} />);
    await userEvent.setup().click(await screen.findByRole("button", { name: "Diagnostics" }));
    const table = within(await screen.findByRole("table", { name: "Computer" }));
    const cells = (name: string) => within(table.getByRole("rowheader", { name }).closest("tr")!).getAllByRole("cell").map((cell) => cell.textContent);
    const at = (time: string) => formatWhen(time, "en");
    expect(table.getAllByRole("rowheader").map((header) => header.textContent)).toEqual(["attic", "bare", "bench", "laptop", "shed", "tower", "A doctor too old to name its machine"]);
    expect(cells("tower")).toEqual([at(now), `${at(old)}Stale (>24 h)`, "Hook received: claude, codexSlow: kimi"]);
    expect(cells("laptop")).toEqual([at(now), at(fresh), "Hook received: claude"]);
    expect(cells("shed")).toEqual(["No activity recorded", "Date unknown", "Hook received: claude"]);
    expect(cells("bare")).toEqual(["No activity recorded", "No report from this host", "–"]);
    expect(cells("attic")).toEqual([at(old), "No report from this host", "–"]);
    expect(cells("bench")).toEqual([at(fresh), "No report from this host", "–"]);
    expect(cells("A doctor too old to name its machine")).toEqual(["No activity recorded", "Date unknown", "Hook received: claude"]);
  });
});

// Windows and WSL on one computer can share its name, and each sends a report of its own (#987).
describe("a computer with two systems", () => {
  const client = { client: "claude", version: "", status: "ok" as const, detail: "", last_hook_at: "" };
  const fresh = new Date(Date.now() - 60 * 60 * 1000).toISOString();
  const old = new Date(Date.now() - 3 * 24 * 60 * 60 * 1000).toISOString();
  const linux = { host: "home", platform: "linux" as const, checked_at: old, clients: [client, { ...client, client: "codex", status: "slow" as const }] };
  const windows = { host: "home", platform: "windows" as const, checked_at: fresh, clients: [{ ...client, status: "needs_human" as const }] };

  function show(hosts: DoctorReports["hosts"], agents: Partial<Agent>[] = []) {
    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json({
        ...emptyOverview,
        repositories: [{ id: "rp_iris", name: "iris", aliases: [] }],
        agents: agents.map((agent, index) => ({ id: `a${index}`, client: "claude", host: "home", repository_id: "rp_iris", branch: "main", state: "active", last_seen: fresh, unread: 0, ...agent })),
      })),
      http.get("*/v1/ui/doctor", () => HttpResponse.json({ hosts } satisfies DoctorReports)),
    );
    render(<App connect={() => () => {}} />);
  }

  // The state that Fleet shows beside a session.
  async function inFleet() {
    await userEvent.setup().click(await screen.findByRole("button", { name: /^Fleet/ }));
    const table = within(await screen.findByRole("table", { name: "Agents" }));
    return (name: string) => table.getByRole("rowheader", { name }).closest("tr")!.querySelector("[data-health]")!.getAttribute("data-health");
  }

  it("keeps one row for the computer and names each system in it, and over the whole reports", async () => {
    show([{ ...windows, host: "alone" }, linux, windows]);
    const home = await screen.findByRole("region", { name: "home · Linux" });
    expect(within(home).getByRole("heading", { name: "home · Linux" })).toBeVisible();
    expect(home.dataset.stale).toBe("yes");
    expect(screen.getByRole("region", { name: "home · Windows" }).dataset.stale).toBe("no");
    // A computer with one report needs no system's name.
    expect(screen.getByRole("region", { name: "alone" })).toBeVisible();

    await userEvent.setup().click(screen.getByRole("button", { name: "Diagnostics" }));
    const table = within(screen.getByRole("table", { name: "Computer" }));
    const cells = (name: string) => within(table.getByRole("rowheader", { name }).closest("tr")!).getAllByRole("cell").map((cell) => cell.textContent);
    expect(table.getAllByRole("rowheader").map((header) => header.textContent)).toEqual(["alone", "home"]);
    expect(cells("home").slice(1)).toEqual([
      `Linux${formatWhen(old, "en")}Stale (>24 h)Windows${formatWhen(fresh, "en")}`,
      "LinuxHook received: claudeSlow: codexWindowsNeeds a human step: claude",
    ]);
    expect(cells("alone").slice(1)).toEqual([formatWhen(fresh, "en"), "Needs a human step: claude"]);
  });

  it("shows a session the report of the system that its folder is on", async () => {
    const sessions = [
      { name: "on-windows", worktree: "D:\\projects\\iris" },
      { name: "on-a-share", worktree: "\\\\nas\\iris" },
      { name: "on-a-share-in-git", worktree: "//nas/iris" },
      { name: "on-a-share-of-both", worktree: "\\/nas/iris" },
      { name: "on-wsl", worktree: "/home/me/iris" },
      { name: "without-a-folder", worktree: "" },
    ];
    show([linux, windows], sessions);
    const health = await inFleet();
    // Nothing tells which system a session without a folder is on, so it shows neither report.
    expect(sessions.map(({ name }) => health(name))).toEqual(["needs_human", "needs_human", "needs_human", "needs_human", "ok", "none"]);
  });

  it("names a report without a system as such beside another one, and shows it to a session that has no better one", async () => {
    // WSL has a new doctor, and the older one on Windows doesn't say its system.
    const older = { ...windows, platform: undefined };
    const noise = vi.spyOn(console, "error");
    show([older, linux], [{ name: "on-windows", worktree: "D:\\projects\\iris" }, { name: "on-wsl", worktree: "/home/me/iris" }]);
    const health = await inFleet();
    expect([health("on-windows"), health("on-wsl")]).toEqual(["needs_human", "ok"]);
    expect(screen.getAllByRole("region", { name: /^home · /, hidden: true }).map((region) => region.getAttribute("aria-label"))).toEqual(["home · System unknown", "home · Linux"]);
    await userEvent.setup().click(screen.getByRole("button", { name: "Diagnostics" }));
    expect(within(screen.getByRole("table", { name: "Computer" })).getAllByText("System unknown")).toHaveLength(2);
    expect(noise).not.toHaveBeenCalled();
    noise.mockRestore();
  });

  it("shows neither report to a session whose folder can be on either system", async () => {
    // A Mac and a Linux computer with the same name: both have folders like this one.
    show([{ ...windows, platform: "darwin" }, linux], [{ name: "on-one-of-them", worktree: "/home/me/iris" }]);
    const health = await inFleet();
    expect(health("on-one-of-them")).toBe("none");
  });

  it("doesn't take one system's report for the other's, unless the report names none", async () => {
    const sessions = [{ name: "on-windows", worktree: "D:\\projects\\iris" }, { name: "on-wsl", worktree: "/home/me/iris" }];
    show([windows, { ...linux, host: "shed", platform: undefined }, { ...windows, host: "shed" }], [...sessions, { ...sessions[1], name: "in-the-shed", host: "shed" }]);
    const health = await inFleet();
    expect([health("on-windows"), health("on-wsl"), health("in-the-shed")]).toEqual(["needs_human", "none", "ok"]);
  });
});

// ADR 007: beside each session, live Execution telemetry stays separate from the host's last
// doctor report, which shows its check time, fades when stale, and distinguishes 24 h fail-open
// warnings from silent clients.
describe("a session's health", () => {
  it("shows live session activity separately from host doctor reports with age, staleness and fail-open distinction", async () => {
    const fresh = new Date(Date.now() - 10 * 60 * 1000).toISOString();
    const old = new Date(Date.now() - 3 * 24 * 60 * 60 * 1000).toISOString();
    const nowIso = new Date().toISOString();
    const agent = { id: "a", name: "", client: "claude", host: "", repository_id: "rp_iris", worktree: "/w", branch: "main", state: "active", last_seen: "", unread: 0 };
    server.use(
      http.get("*/v1/ui/overview", () =>
        HttpResponse.json({
          ...emptyOverview,
          repositories: [{ id: "rp_iris", name: "iris", aliases: [] }],
          agents: [
            { ...agent, id: "a1", name: "on-mac", host: "mac", last_seen: nowIso, hook_seen: nowIso, watch_seen: nowIso },
            { ...agent, id: "a2", name: "on-pc", host: "pc", last_seen: nowIso, hook_seen: nowIso },
            { ...agent, id: "a3", name: "on-mac-codex", host: "mac", client: "codex" },
            { ...agent, id: "a4", name: "on-stale-kimi", host: "holzera", client: "kimi", last_seen: nowIso, hook_seen: nowIso },
            { ...agent, id: "a5", name: "on-unknown-host", host: "unknown", client: "claude" },
          ],
        }),
      ),
      http.get("*/v1/ui/doctor", () =>
        HttpResponse.json({
          hosts: [
            { host: "mac", checked_at: fresh, clients: [{ client: "claude", version: "", status: "ok", detail: "", last_hook_at: "" }] },
            {
              host: "pc",
              checked_at: fresh,
              clients: [
                {
                  client: "claude",
                  version: "",
                  status: "silent",
                  detail: "hook failed open in the last 24 h; edits may have gone unclaimed: UserPromptSubmit session: hook deadline exceeded",
                  last_hook_at: nowIso,
                },
              ],
            },
            {
              host: "holzera",
              checked_at: old,
              clients: [{ client: "kimi", version: "2.7.2", status: "needs_human", detail: "configuration differs from what iris integrate installs", last_hook_at: nowIso }],
            },
            {
              host: "unknown",
              checked_at: null,
              clients: [{ client: "claude", version: "", status: "silent", detail: "", last_hook_at: "" }],
            },
          ],
        } satisfies DoctorReports),
      ),
    );
    render(<App connect={() => () => {}} />);
    await userEvent.setup().click(await screen.findByRole("button", { name: /^Fleet/ }));
    expect(screen.getByRole("columnheader", { name: "Session activity" })).toBeVisible();
    expect(screen.getByRole("columnheader", { name: "Host doctor" })).toBeVisible();
    const row = async (name: string) => (await screen.findByRole("rowheader", { name })).closest("tr") as HTMLElement;

    const macRow = await row("on-mac");
    expect(within(macRow).getByText(/Seen .* · Hook .* · Watch /)).toBeVisible();
    const macDoctor = macRow.querySelector("td[data-health='ok']") as HTMLElement;
    expect(macDoctor).toHaveTextContent("Hook received");
    expect(macDoctor).toHaveTextContent(/Checked /);
    expect(macDoctor.dataset.stale).toBe("no");
    expect(macDoctor.getAttribute("title")).toBeNull();

    // Active agent on a host with a 24 h fail-open warning shows live Hook telemetry AND a
    // truthful fail-open label (not "Silent" / "No response") with detail tooltip.
    const pcRow = await row("on-pc");
    expect(within(pcRow).getByText(/Seen .* · Hook /)).toBeVisible();
    const pcDoctor = pcRow.querySelector("td[data-health='silent']") as HTMLElement;
    expect(pcDoctor).toHaveTextContent("Hook failed open (24 h)");
    expect(pcDoctor.getAttribute("title")).toContain("hook failed open in the last 24 h");
    expect(pcDoctor.dataset.stale).toBe("no");

    const codexRow = await row("on-mac-codex");
    expect(within(codexRow).getByText("No activity signal yet")).toBeVisible();
    expect(within(codexRow).getByText("No report from this host")).toBeVisible();

    // Active Kimi print-mode delegate shows live Seen + Hook telemetry; stale host doctor report
    // is dimmed and marked stale with its check time and detail tooltip.
    const kimiRow = await row("on-stale-kimi");
    expect(within(kimiRow).getByText(/Seen .* · Hook /)).toBeVisible();
    const kimiDoctor = kimiRow.querySelector("td[data-health='needs_human']") as HTMLElement;
    expect(kimiDoctor).toHaveTextContent("Needs a human step");
    expect(kimiDoctor).toHaveTextContent("Stale (>24 h)");
    expect(kimiDoctor.dataset.stale).toBe("yes");
    expect(kimiDoctor.getAttribute("title")).toContain("configuration differs");

    // Report without checked_at is marked stale and shows genuinely Silent when detail is empty.
    const unknownRow = await row("on-unknown-host");
    const unknownDoctor = unknownRow.querySelector("td[data-health='silent']") as HTMLElement;
    expect(unknownDoctor).toHaveTextContent("Silent");
    expect(unknownDoctor).toHaveTextContent("Stale (>24 h)");
    expect(unknownDoctor.dataset.stale).toBe("yes");
    expect(unknownDoctor).not.toHaveTextContent(/Checked /);

    // Diagnostics tab uses the same fail-open label too.
    await userEvent.setup().click(screen.getByRole("button", { name: "Diagnostics" }));
    const pcRegion = await screen.findByRole("region", { name: "pc" });
    expect(within(pcRegion).getByText("Hook failed open (24 h)")).toBeVisible();
  });
});
