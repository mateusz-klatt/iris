import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "./App";
import type { Agent, WatchFrame } from "./api";
import * as sounds from "./notificationSound";
import { soundPreferenceKey, toneNameForAgent } from "./notificationSound";
import { server, sessionOverview } from "./test/server";
import { silenceMinutesKey, silencePreferenceKey } from "./silenceAlert";
import { toneGlobalGapMs, toneSenderGapMs } from "./toneThrottle";

const minute = 60_000;

function ago(minutes: number): string {
  return new Date(Date.now() - minutes * minute).toISOString();
}

function fleetAgent(overrides: Partial<Agent>): Agent {
  return { ...sessionOverview.agents[0]!, unread: 0, ...overrides };
}

beforeEach(() => {
  delete document.body.dataset.humanUnread;
});

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  window.localStorage.removeItem(soundPreferenceKey);
  window.localStorage.removeItem(silencePreferenceKey);
  window.localStorage.removeItem(silenceMinutesKey);
});

describe("an alert when an active agent has been quiet", () => {
  it("shows the limit, then names a quiet agent once and plays that agent's tone", async () => {
    window.localStorage.setItem(soundPreferenceKey, "mine");
    const play = vi.spyOn(sounds, "playNotificationTone");
    const user = userEvent.setup();
    const agents = [fleetAgent({ label: "Zebra", tone: "bell", last_seen: ago(40), hook_seen: ago(90), watch_seen: ago(80), last_sent: ago(70) })];
    let fetches = 0;
    server.use(http.get("*/v1/ui/overview", () => {
      fetches += 1;
      return HttpResponse.json({ ...sessionOverview, agents });
    }));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    const help = await screen.findByText(/advice, not a health check/);
    const off = screen.getByRole("button", { name: "Silence alert off. Click to turn it on." });
    expect(off).toHaveAttribute("aria-describedby", help.id);
    expect(screen.queryByText(/has been quiet/)).toBeNull();

    await user.click(off);
    expect(await screen.findByRole("status")).toHaveTextContent("claude-host agent label: Zebra has been quiet for 40 min");
    expect(screen.getByRole("status").querySelector(".agent-label")).toHaveTextContent("Zebra");
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    expect(play).toHaveBeenCalledWith("bell");
    expect(window.localStorage.getItem(silencePreferenceKey)).toBe("on");
    const minutes = screen.getByRole("spinbutton", { name: "Minutes an active agent may be quiet before the alert" });
    expect(minutes).toHaveValue(30);
    expect(minutes).toHaveAttribute("aria-describedby", help.id);

    const seen = fetches;
    act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
    await waitFor(() => expect(fetches).toBeGreaterThan(seen));
    await act(async () => {
      await Promise.resolve();
    });
    expect(play).toHaveBeenCalledTimes(1);

    await user.click(screen.getByRole("button", { name: "Silence alert on. Click to turn it off." }));
    await waitFor(() => expect(screen.queryByText(/has been quiet/)).toBeNull());
    expect(window.localStorage.getItem(silencePreferenceKey)).toBe("off");
  });

  it("stays on screen without a tone while sound is off", async () => {
    const play = vi.spyOn(sounds, "playNotificationTone");
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      agents: [fleetAgent({ last_seen: ago(45) })],
    })));
    render(<App connect={() => () => {}} />);
    await userEvent.setup().click(await screen.findByRole("button", { name: "Silence alert off. Click to turn it on." }));
    expect(await screen.findByText(/claude-host has been quiet for 45 min/)).toBeVisible();
    expect(play).not.toHaveBeenCalled();
  });

  it("spaces two quiet agents and skips anyone who is not active or was just heard", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    const play = vi.spyOn(sounds, "playNotificationTone");
    const second = toneNameForAgent("ag_codex");
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      agents: [
        fleetAgent({ id: "ag_claude", name: "claude-host", tone: "knock", last_seen: ago(50) }),
        fleetAgent({ id: "ag_codex", name: "codex-host", last_seen: ago(50) }),
        fleetAgent({ id: "ag_ended", name: "ended-host", state: "ended", last_seen: ago(400) }),
        fleetAgent({ id: "ag_off", name: "offline-host", state: "offline", last_seen: ago(400) }),
        fleetAgent({ id: "ag_seen", name: "seen-host", last_seen: ago(400), hook_seen: ago(1) }),
        fleetAgent({ id: "ag_wrote", name: "wrote-host", last_seen: ago(400), last_sent: ago(1) }),
        fleetAgent({ id: "ag_watch", name: "watch-host", last_seen: ago(400), watch_seen: ago(1) }),
        fleetAgent({ id: "ag_none", name: "unmeasured-host", state: "active", last_seen: null }),
      ],
    })));
    render(<App connect={() => () => {}} />);
    await userEvent.setup().click(await screen.findByRole("button", { name: "Silence alert off. Click to turn it on." }));
    const banner = await screen.findByRole("status");
    expect(banner).toHaveTextContent("claude-host has been quiet for 50 min");
    expect(banner).toHaveTextContent("codex-host has been quiet for 50 min");
    expect(banner).not.toHaveTextContent("ended-host");
    expect(banner).not.toHaveTextContent("offline-host");
    expect(banner).not.toHaveTextContent("seen-host");
    expect(banner).not.toHaveTextContent("wrote-host");
    expect(banner).not.toHaveTextContent("watch-host");
    expect(banner).not.toHaveTextContent("unmeasured-host");
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    expect(play).toHaveBeenNthCalledWith(1, "knock");
    await waitFor(() => expect(play).toHaveBeenCalledTimes(2), { timeout: toneGlobalGapMs + 1_500 });
    expect(play).toHaveBeenNthCalledWith(2, second);
  });

  it("clears when the agent is heard and alerts again after the next quiet stretch", async () => {
    window.localStorage.setItem(soundPreferenceKey, "mine");
    const play = vi.spyOn(sounds, "playNotificationTone");
    let lastSeen = ago(35);
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      agents: [fleetAgent({ tone: "bell", last_seen: lastSeen })],
    })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    await userEvent.setup().click(await screen.findByRole("button", { name: "Silence alert off. Click to turn it on." }));
    expect(await screen.findByText(/has been quiet for 35 min/)).toBeVisible();
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));

    lastSeen = new Date().toISOString();
    act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
    await waitFor(() => expect(screen.queryByText(/has been quiet/)).toBeNull());
    // The sender gap would swallow a new episode that starts immediately.
    await new Promise((resolve) => {
      setTimeout(resolve, toneSenderGapMs + 50);
    });

    lastSeen = ago(35);
    act(() => onFrame?.({ cursor: 3, kind: "visible_mail" }));
    expect(await screen.findByText(/has been quiet for 35 min/)).toBeVisible();
    await waitFor(() => expect(play).toHaveBeenCalledTimes(2));
    expect(play).toHaveBeenLastCalledWith("bell");
  });

  it("follows the minute threshold and ignores a value that is not a whole minute", async () => {
    window.localStorage.setItem(soundPreferenceKey, "mine");
    const play = vi.spyOn(sounds, "playNotificationTone");
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      agents: [fleetAgent({ tone: "click", last_seen: ago(10) })],
    })));
    render(<App connect={() => () => {}} />);
    await userEvent.setup().click(await screen.findByRole("button", { name: "Silence alert off. Click to turn it on." }));
    const input = await screen.findByRole("spinbutton", { name: "Minutes an active agent may be quiet before the alert" });
    expect(screen.queryByText(/has been quiet/)).toBeNull();
    fireEvent.change(input, { target: { value: "0" } });
    fireEvent.change(input, { target: { value: "1.5" } });
    expect(input).toHaveValue(30);
    expect(window.localStorage.getItem(silenceMinutesKey)).toBeNull();
    fireEvent.change(input, { target: { value: "5" } });
    expect(input).toHaveValue(5);
    expect(window.localStorage.getItem(silenceMinutesKey)).toBe("5");
    expect(await screen.findByText(/has been quiet for 10 min/)).toBeVisible();
    await waitFor(() => expect(play).toHaveBeenCalledWith("click"));
    fireEvent.change(input, { target: { value: "60" } });
    await waitFor(() => expect(screen.queryByText(/has been quiet/)).toBeNull());
  });

  it("restores a saved alert and its threshold", async () => {
    window.localStorage.setItem(silencePreferenceKey, "on");
    window.localStorage.setItem(silenceMinutesKey, "10");
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      agents: [fleetAgent({ last_seen: ago(12) })],
    })));
    render(<App connect={() => () => {}} />);
    expect(await screen.findByRole("button", { name: "Silence alert on. Click to turn it off." })).toHaveAttribute("aria-pressed", "true");
    expect(screen.getByRole("spinbutton", { name: "Minutes an active agent may be quiet before the alert" })).toHaveValue(10);
    expect(await screen.findByText(/has been quiet for 12 min/)).toBeVisible();
  });
});
