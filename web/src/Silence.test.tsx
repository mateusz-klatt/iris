import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "./App";
import type { Agent, WatchFrame } from "./api";
import * as sounds from "./notificationSound";
import { soundPreferenceKey } from "./notificationSound";
import { server, sessionOverview } from "./test/server";
import { silenceMinutesKey } from "./silenceAlert";

const minute = 60_000;

function ago(minutes: number): string {
  return new Date(Date.now() - minutes * minute).toISOString();
}

function fleetAgent(overrides: Partial<Agent>): Agent {
  return { ...sessionOverview.agents[0]!, unread: 0, ...overrides };
}

async function fleetNav(count: number) {
  const button = await screen.findByRole("button", { name: new RegExp(`^Fleet\\s*${count}$`) });
  expect(button).not.toHaveTextContent(/quiet/i);
  expect(screen.getByRole("navigation")).not.toHaveTextContent(/quiet/i);
  return button;
}

function blockLocalStorage(): () => void {
  const descriptor = Object.getOwnPropertyDescriptor(globalThis, "localStorage");
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true,
    get() {
      throw new DOMException("storage is blocked", "SecurityError");
    },
  });
  return () => {
    if (descriptor === undefined) {
      Reflect.deleteProperty(globalThis, "localStorage");
      return;
    }
    Object.defineProperty(globalThis, "localStorage", descriptor);
  };
}

beforeEach(() => {
  delete document.body.dataset.humanUnread;
});

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  window.localStorage.removeItem(soundPreferenceKey);
  window.localStorage.removeItem(silenceMinutesKey);
  window.localStorage.removeItem("irisSilence");
});

describe("quiet agents in the fleet", () => {
  it("keeps quiet out of the top bar, plays no tone, and shows it only in the fleet", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    const play = vi.spyOn(sounds, "playNotificationTone");
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      agents: [fleetAgent({
        label: "Zebra",
        tone: "bell",
        last_seen: new Date().toISOString(),
        watch_seen: new Date().toISOString(),
        hook_seen: ago(40),
        last_sent: ago(70),
      })],
    })));
    render(<App connect={() => () => {}} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    expect(await screen.findByRole("button", { name: /Rollout check/ })).toBeVisible();
    expect(screen.queryByRole("button", { name: /Silence alert/ })).toBeNull();
    expect(screen.queryByRole("button", { name: "What the silence alert counts" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Quiet settings" })).toBeNull();
    for (const quietLine of screen.queryAllByText(/Quiet for/)) {
      expect(quietLine.closest("[hidden]")).not.toBeNull();
    }
    expect(screen.queryByText(/has been quiet/)).toBeNull();
    expect(screen.queryByRole("status")).toBeNull();
    expect(play).not.toHaveBeenCalled();

    await userEvent.setup().click(await fleetNav(1));
    const row = screen.getByRole("rowheader", { name: /claude-host/ }).closest("tr") as HTMLElement;
    expect(within(row).getByText("Quiet for 40 min")).toBeVisible();
    expect(within(row).getByText("Zebra")).toBeVisible();
    expect(row).not.toHaveTextContent("has been quiet");
    expect(within(row).queryByRole("img")).toBeNull();
    expect(screen.getByRole("columnheader", { name: "Session activity" })).toBeVisible();
    expect(screen.getByRole("columnheader", { name: "Agent" })).toBeVisible();
    expect(screen.getByRole("button", { name: "Quiet (1)" })).toBeVisible();
    expect(play).not.toHaveBeenCalled();
    expect((await fleetNav(1)).closest("[aria-live]")).toBeNull();
    expect(within(row).getByText("Quiet for 40 min").closest("[aria-live]")).toBeNull();
  });

  it("filters the same table with the quiet chip and the search, and hides a zero count", async () => {
    const user = userEvent.setup();
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      agents: [
        fleetAgent({ id: "ag_claude", name: "claude-host", branch: "main", last_seen: ago(1), hook_seen: ago(40) }),
        fleetAgent({ id: "ag_codex", name: "codex-host", branch: "live", last_seen: ago(1), hook_seen: ago(1) }),
        fleetAgent({ id: "ag_bare", name: "bare-host", branch: "idle", state: "active", last_seen: new Date().toISOString(), watch_seen: new Date().toISOString(), hook_seen: null, last_sent: null }),
        fleetAgent({ id: "ag_ended", name: "ended-host", state: "ended", hook_seen: ago(400), last_seen: null }),
      ],
    })));
    render(<App connect={() => () => {}} />);
    await user.click(await fleetNav(3));
    const table = screen.getByRole("table", { name: "Agents" });
    expect(screen.getByRole("button", { name: "Quiet (1)" })).toHaveAttribute("aria-pressed", "false");
    expect(within(table).getByRole("rowheader", { name: "claude-host" })).toBeVisible();
    expect(within(table).getByRole("rowheader", { name: "codex-host" })).toBeVisible();
    const bare = within(table).getByRole("rowheader", { name: "bare-host" }).closest("tr") as HTMLElement;
    expect(within(bare).getByText("No activity signal yet")).toBeVisible();
    expect(within(bare).getByText(/Seen /)).toBeVisible();
    expect(within(table).queryByRole("rowheader", { name: "ended-host" })).toBeNull();
    expect(screen.queryByRole("status")).toBeNull();

    await user.click(screen.getByRole("button", { name: "Quiet (1)" }));
    expect(screen.getByRole("button", { name: "Quiet (1)" })).toHaveAttribute("aria-pressed", "true");
    expect(within(table).getByRole("rowheader", { name: "claude-host" })).toBeVisible();
    expect(within(table).queryByRole("rowheader", { name: "codex-host" })).toBeNull();
    expect(within(table).queryByRole("rowheader", { name: "bare-host" })).toBeNull();
    expect(screen.getByRole("status")).toHaveAttribute("aria-live", "polite");
    expect(screen.getByRole("status")).toHaveTextContent("1 agents");

    await user.type(screen.getByRole("searchbox", { name: "Find an agent" }), "live");
    expect(screen.getByText("No agents match these filters.")).toBeVisible();
    expect(screen.getByRole("button", { name: "Quiet (1)" })).toBeVisible();
    expect(screen.getByRole("status")).toHaveTextContent("0 agents");

    await user.clear(screen.getByRole("searchbox", { name: "Find an agent" }));
    expect(within(screen.getByRole("table", { name: "Agents" })).getByRole("rowheader", { name: "claude-host" })).toBeVisible();
    expect(screen.getByRole("status")).toHaveTextContent("1 agents");
    await user.click(screen.getByRole("button", { name: "Quiet (1)" }));
    await user.type(screen.getByRole("searchbox", { name: "Find an agent" }), "codex");
    const searched = screen.getByRole("table", { name: "Agents" });
    expect(within(searched).getByRole("rowheader", { name: "codex-host" })).toBeVisible();
    expect(within(searched).queryByRole("rowheader", { name: "claude-host" })).toBeNull();
    expect(screen.getByRole("status")).toHaveTextContent("1 agents");
  });

  it("does not announce a refresh, and keeps an ended session on its own wording", async () => {
    const user = userEvent.setup();
    let quiet = true;
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      agents: [
        fleetAgent({ id: "ag_claude", name: "claude-host", hook_seen: quiet ? ago(40) : ago(1), last_seen: ago(1) }),
        fleetAgent({ id: "ag_codex", name: "codex-host", hook_seen: ago(1), last_seen: ago(1) }),
        fleetAgent({ id: "ag_old", name: "ended-host", state: "ended", last_seen: null, hook_seen: null, watch_seen: null, last_sent: null }),
      ],
    })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    await user.click(await fleetNav(2));
    expect(screen.queryByRole("status")).toBeNull();
    await user.click(screen.getByRole("checkbox", { name: "Include inactive agents" }));
    const ended = screen.getByRole("rowheader", { name: "ended-host" }).closest("tr") as HTMLElement;
    expect(within(ended).getByText("No activity recorded")).toBeVisible();
    expect(screen.queryByRole("status")).toBeNull();

    quiet = false;
    act(() => onFrame?.({ cursor: 2, kind: "person_mail" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Quiet (0)" })).toBeVisible());
    expect(screen.getByRole("navigation")).not.toHaveTextContent("quiet");
    expect(screen.queryByRole("status")).toBeNull();

    await user.click(screen.getByRole("button", { name: "Quiet (0)" }));
    expect(screen.getByRole("status")).toHaveTextContent("0 agents");
    quiet = true;
    act(() => onFrame?.({ cursor: 3, kind: "person_mail" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Quiet (1)" })).toBeVisible());
    expect(screen.getByRole("button", { name: /^Fleet\s*2$/ })).not.toHaveTextContent(/quiet/i);
    expect(screen.getByRole("status")).toHaveTextContent("0 agents");
  });

  it("commits a whole-minute threshold, reverts anything else, and returns focus on Escape", async () => {
    const user = userEvent.setup();
    window.localStorage.setItem("irisSilence", "off");
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      agents: [fleetAgent({ last_seen: new Date().toISOString(), hook_seen: ago(10) })],
    })));
    render(<App connect={() => () => {}} />);
    await user.click(await fleetNav(1));
    expect(screen.getByRole("button", { name: "Quiet (0)" })).toBeVisible();
    expect(screen.queryByText("Quiet for 10 min")).toBeNull();
    const settings = screen.getByRole("button", { name: "Quiet settings" });
    expect(settings).toHaveAttribute("aria-expanded", "false");
    settings.focus();
    await user.keyboard("{Escape}");
    expect(settings).toHaveAttribute("aria-expanded", "false");
    expect(settings).toHaveFocus();

    await user.click(settings);
    expect(settings).toHaveAttribute("aria-expanded", "true");
    expect(screen.getByRole("heading", { name: "What Quiet measures" })).toBeVisible();
    expect(screen.getByText(/Heartbeats and watch check-ins only show presence/)).toBeVisible();
    expect(screen.getByText(/Iris misses reads, searches and commands/)).toBeVisible();
    const input = screen.getByRole("spinbutton", { name: "Minutes before an active agent counts as quiet" });
    expect(input).toHaveValue(30);
    await user.clear(input);
    await user.type(input, "5");
    expect(window.localStorage.getItem(silenceMinutesKey)).toBeNull();
    expect(screen.queryByText("Quiet for 10 min")).toBeNull();
    await user.tab();
    expect(window.localStorage.getItem(silenceMinutesKey)).toBe("5");
    expect(screen.getByText("Quiet for 10 min")).toBeVisible();
    expect(screen.getByRole("button", { name: "Quiet (1)" })).toBeVisible();

    await user.clear(input);
    await user.type(input, "0");
    await user.tab();
    expect(input).toHaveValue(5);
    expect(window.localStorage.getItem(silenceMinutesKey)).toBe("5");
    await user.clear(input);
    await user.type(input, "1.5");
    await user.keyboard("{Enter}");
    expect(input).toHaveValue(5);
    expect(screen.getByText("Quiet for 10 min")).toBeVisible();
    await user.clear(input);
    await user.type(input, "60");
    await user.keyboard("{Enter}");
    await waitFor(() => expect(screen.queryByText("Quiet for 10 min")).toBeNull());
    expect(window.localStorage.getItem(silenceMinutesKey)).toBe("60");
    expect(screen.getByRole("button", { name: "Quiet (0)" })).toBeVisible();

    await user.click(input);
    await user.keyboard("{Escape}");
    expect(settings).toHaveFocus();
    expect(settings).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByRole("heading", { name: "What Quiet measures" })).toBeNull();
    await user.click(settings);
    await user.click(settings);
    expect(settings).toHaveAttribute("aria-expanded", "false");
  });

  it("uses a saved threshold and ignores the old on/off choice", async () => {
    window.localStorage.setItem("irisSilence", "off");
    window.localStorage.setItem(silenceMinutesKey, "10");
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      agents: [fleetAgent({ last_seen: new Date().toISOString(), watch_seen: new Date().toISOString(), hook_seen: ago(12) })],
    })));
    render(<App connect={() => () => {}} />);
    await userEvent.setup().click(await fleetNav(1));
    expect(screen.getByRole("button", { name: "Quiet (1)" })).toBeVisible();
    expect(screen.getByText("Quiet for 12 min")).toBeVisible();
    await userEvent.setup().click(screen.getByRole("button", { name: "Quiet settings" }));
    expect(screen.getByRole("spinbutton", { name: "Minutes before an active agent counts as quiet" })).toHaveValue(10);
  });

  it("keeps the number on screen when storage rejects the commit", async () => {
    const user = userEvent.setup();
    render(<App connect={() => () => {}} />);
    await user.click(await fleetNav(1));
    await user.click(screen.getByRole("button", { name: "Quiet settings" }));
    const input = screen.getByRole("spinbutton", { name: "Minutes before an active agent counts as quiet" });
    const restore = blockLocalStorage();
    try {
      await user.clear(input);
      await user.type(input, "15");
      await user.tab();
      expect(input).toHaveValue(15);
      expect(screen.getByRole("heading", { name: "Fleet" })).toBeVisible();
    } finally {
      restore();
    }
  });
});
