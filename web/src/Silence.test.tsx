import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "./App";
import type { Agent, WatchFrame } from "./api";
import * as sounds from "./notificationSound";
import { soundPreferenceKey, toneNameForAgent } from "./notificationSound";
import { server, sessionOverview } from "./test/server";
import { silenceHiddenRefreshMs, silenceMinutesKey, silencePreferenceKey } from "./silenceAlert";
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
  it("keeps the limit in the top bar until the disclosure is opened", async () => {
    const user = userEvent.setup();
    render(<App connect={() => () => {}} />);
    const off = await screen.findByRole("button", { name: "Silence alert off. Click to turn it on." });
    const about = screen.getByRole("button", { name: "What the silence alert counts" });
    const help = document.getElementById(off.getAttribute("aria-describedby") ?? "");
    const header = document.querySelector("header.topbar");
    expect(help).not.toBeNull();
    expect(header?.nextElementSibling).toHaveClass("console-workspace");
    expect(header?.contains(help)).toBe(true);
    expect(help).toHaveClass("sr-only");
    expect(help).toHaveAttribute("tabindex", "-1");
    expect(help).toHaveTextContent(/advice, not a health check/);
    expect(about).toHaveAttribute("aria-expanded", "false");
    expect(about).toHaveAttribute("aria-controls", help?.id);

    about.focus();
    await user.keyboard("x");
    expect(about).toHaveAttribute("aria-expanded", "false");

    await user.click(about);
    expect(about).toHaveFocus();
    expect(about).toHaveAttribute("aria-expanded", "true");
    expect(help).toHaveClass("silence-limit");
    expect(help).toHaveAttribute("tabindex", "0");
    expect(help).not.toHaveClass("sr-only");
    expect(header?.nextElementSibling).toHaveClass("console-workspace");

    const press = new MouseEvent("mousedown", { bubbles: true, cancelable: true });
    help!.dispatchEvent(press);
    expect(press.defaultPrevented).toBe(false);
    await user.click(help!);
    expect(help).toHaveFocus();
    expect(about).toHaveAttribute("aria-expanded", "true");

    await user.keyboard("{Escape}");
    expect(about).toHaveFocus();
    expect(about).toHaveAttribute("aria-expanded", "false");
    expect(help).toHaveClass("sr-only");
    expect(help).toHaveAttribute("tabindex", "-1");
    expect(header?.nextElementSibling).toHaveClass("console-workspace");

    await user.click(about);
    await user.tab();
    expect(help).toHaveFocus();
    expect(about).toHaveAttribute("aria-expanded", "true");
    await user.tab();
    expect(about).toHaveAttribute("aria-expanded", "false");
    expect(help).toHaveClass("sr-only");

    await user.click(about);
    await user.click(about);
    expect(about).toHaveAttribute("aria-expanded", "false");
    expect(help).toHaveClass("sr-only");

    await user.click(off);
    const minutes = await screen.findByRole("spinbutton", { name: "Minutes an active agent may be quiet before the alert" });
    expect(minutes).toHaveAttribute("aria-describedby", help?.id);
    expect(header?.nextElementSibling).toHaveClass("console-workspace");
  });

  it("shows the limit, then names a quiet agent once and plays that agent's tone", async () => {
    window.localStorage.setItem(soundPreferenceKey, "mine");
    const play = vi.spyOn(sounds, "playNotificationTone");
    const user = userEvent.setup();
    const agents = [fleetAgent({ label: "Zebra", tone: "bell", last_seen: new Date().toISOString(), watch_seen: new Date().toISOString(), hook_seen: ago(40), last_sent: ago(70) })];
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
    await act(async () => {
      await Promise.resolve();
    });
    expect(fetches).toBe(seen);
    expect(play).toHaveBeenCalledTimes(1);

    await user.click(screen.getByRole("button", { name: "Silence alert on. Click to turn it off." }));
    await waitFor(() => expect(screen.queryByText(/has been quiet/)).toBeNull());
    expect(window.localStorage.getItem(silencePreferenceKey)).toBe("off");
  });

  it("stays on screen without a tone while sound is off", async () => {
    const play = vi.spyOn(sounds, "playNotificationTone");
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      agents: [fleetAgent({ last_seen: new Date().toISOString(), watch_seen: new Date().toISOString(), hook_seen: ago(45) })],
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
        fleetAgent({ id: "ag_claude", name: "claude-host", tone: "knock", last_seen: new Date().toISOString(), watch_seen: new Date().toISOString(), hook_seen: ago(50) }),
        fleetAgent({ id: "ag_codex", name: "codex-host", last_seen: new Date().toISOString(), last_sent: ago(50) }),
        fleetAgent({ id: "ag_ended", name: "ended-host", state: "ended", hook_seen: ago(400) }),
        fleetAgent({ id: "ag_off", name: "offline-host", state: "offline", last_sent: ago(400) }),
        fleetAgent({ id: "ag_seen", name: "seen-host", last_seen: ago(400), hook_seen: ago(1) }),
        fleetAgent({ id: "ag_wrote", name: "wrote-host", last_seen: ago(400), hook_seen: ago(400), last_sent: ago(1) }),
        fleetAgent({ id: "ag_watch", name: "watch-host", last_seen: new Date().toISOString(), watch_seen: new Date().toISOString(), hook_seen: ago(50) }),
        fleetAgent({ id: "ag_none", name: "unmeasured-host", state: "active", last_seen: new Date().toISOString(), watch_seen: new Date().toISOString(), hook_seen: null, last_sent: null }),
      ],
    })));
    render(<App connect={() => () => {}} />);
    await userEvent.setup().click(await screen.findByRole("button", { name: "Silence alert off. Click to turn it on." }));
    const banner = await screen.findByRole("status");
    expect(banner).toHaveTextContent("claude-host has been quiet for 50 min");
    expect(banner).toHaveTextContent("codex-host has been quiet for 50 min");
    expect(banner).toHaveTextContent("watch-host has been quiet for 50 min");
    expect(banner).not.toHaveTextContent("ended-host");
    expect(banner).not.toHaveTextContent("offline-host");
    expect(banner).not.toHaveTextContent("seen-host");
    expect(banner).not.toHaveTextContent("wrote-host");
    expect(banner).not.toHaveTextContent("unmeasured-host");
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    expect(play).toHaveBeenNthCalledWith(1, "knock");
    await waitFor(() => expect(play).toHaveBeenCalledTimes(3), { timeout: toneGlobalGapMs * 2 + 1_500 });
    expect(play).toHaveBeenNthCalledWith(2, second);
    expect(play).toHaveBeenNthCalledWith(3, toneNameForAgent("ag_watch"));
  });

  it("clears when the agent is heard and alerts again after the next quiet stretch", async () => {
    window.localStorage.setItem(soundPreferenceKey, "mine");
    const play = vi.spyOn(sounds, "playNotificationTone");
    let hookSeen = ago(35);
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      agents: [fleetAgent({ tone: "bell", last_seen: new Date().toISOString(), watch_seen: new Date().toISOString(), hook_seen: hookSeen })],
    })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    await userEvent.setup().click(await screen.findByRole("button", { name: "Silence alert off. Click to turn it on." }));
    expect(await screen.findByText(/has been quiet for 35 min/)).toBeVisible();
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));

    hookSeen = new Date().toISOString();
    act(() => onFrame?.({ cursor: 2, kind: "person_mail" }));
    await waitFor(() => expect(screen.queryByText(/has been quiet/)).toBeNull());
    // The sender gap would swallow a new episode that starts immediately.
    await new Promise((resolve) => {
      setTimeout(resolve, toneSenderGapMs + 50);
    });

    hookSeen = ago(35);
    act(() => onFrame?.({ cursor: 3, kind: "person_mail" }));
    expect(await screen.findByText(/has been quiet for 35 min/)).toBeVisible();
    await waitFor(() => expect(play).toHaveBeenCalledTimes(2));
    expect(play).toHaveBeenLastCalledWith("bell");
  });

  it("follows the minute threshold and ignores a value that is not a whole minute", async () => {
    window.localStorage.setItem(soundPreferenceKey, "mine");
    const play = vi.spyOn(sounds, "playNotificationTone");
    const user = userEvent.setup();
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      agents: [fleetAgent({ tone: "click", last_seen: new Date().toISOString(), hook_seen: ago(10) })],
    })));
    render(<App connect={() => () => {}} />);
    await user.click(await screen.findByRole("button", { name: "Silence alert off. Click to turn it on." }));
    const input = await screen.findByRole("spinbutton", { name: "Minutes an active agent may be quiet before the alert" });
    expect(screen.queryByText(/has been quiet/)).toBeNull();
    await user.clear(input);
    await user.type(input, "5");
    expect(input).toHaveValue(5);
    expect(screen.queryByText(/has been quiet/)).toBeNull();
    expect(window.localStorage.getItem(silenceMinutesKey)).toBeNull();
    await user.tab();
    expect(window.localStorage.getItem(silenceMinutesKey)).toBe("5");
    expect(await screen.findByText(/has been quiet for 10 min/)).toBeVisible();
    await waitFor(() => expect(play).toHaveBeenCalledWith("click"));
    await user.clear(input);
    await user.type(input, "0");
    await user.tab();
    expect(input).toHaveValue(5);
    expect(window.localStorage.getItem(silenceMinutesKey)).toBe("5");
    await user.clear(input);
    await user.type(input, "1.5");
    await user.keyboard("{Enter}");
    expect(input).toHaveValue(5);
    expect(screen.getByText(/has been quiet for 10 min/)).toBeVisible();
    await user.clear(input);
    await user.type(input, "60");
    await user.keyboard("{Enter}");
    await waitFor(() => expect(screen.queryByText(/has been quiet/)).toBeNull());
    expect(window.localStorage.getItem(silenceMinutesKey)).toBe("60");
  });

  it("restores a saved alert and its threshold", async () => {
    window.localStorage.setItem(silencePreferenceKey, "on");
    window.localStorage.setItem(silenceMinutesKey, "10");
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      agents: [fleetAgent({ last_seen: new Date().toISOString(), watch_seen: new Date().toISOString(), hook_seen: ago(12) })],
    })));
    render(<App connect={() => () => {}} />);
    expect(await screen.findByRole("button", { name: "Silence alert on. Click to turn it off." })).toHaveAttribute("aria-pressed", "true");
    expect(screen.getByRole("spinbutton", { name: "Minutes an active agent may be quiet before the alert" })).toHaveValue(10);
    expect(await screen.findByText(/has been quiet for 12 min/)).toBeVisible();
  });

  it("spaces a mail tone and a silence tone by the global gap", async () => {
    document.body.dataset.humanUnread = "0";
    window.localStorage.setItem(soundPreferenceKey, "mine");
    window.localStorage.setItem(silencePreferenceKey, "on");
    const play = vi.spyOn(sounds, "playNotificationTone");
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      human_unread: 1,
      newest_mail: { thread_id: "th_1", sender: "claude-host", tone: "bell" },
      agents: [fleetAgent({ tone: "knock", last_seen: new Date().toISOString(), hook_seen: ago(40) })],
    })));
    render(<App connect={() => () => {}} />);
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    expect(play).toHaveBeenCalledWith("bell");
    await waitFor(() => expect(play).toHaveBeenCalledTimes(2), { timeout: toneGlobalGapMs + 1_000 });
    expect(play).toHaveBeenLastCalledWith("knock");
  });

  it("refetches a hidden overview while the alert is on before it names anyone", async () => {
    vi.useFakeTimers();
    window.localStorage.setItem(silencePreferenceKey, "on");
    const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    let fetches = 0;
    let hookSeen = new Date(Date.now() - 20 * minute).toISOString();
    server.use(http.get("*/v1/ui/overview", () => {
      fetches += 1;
      return HttpResponse.json({
        ...sessionOverview,
        agents: [fleetAgent({ last_seen: new Date().toISOString(), hook_seen: hookSeen })],
      });
    }));
    const flush = async () => {
      for (let step = 0; step < 20; step += 1) {
        await act(async () => {
          await vi.advanceTimersByTimeAsync(1);
        });
      }
    };
    try {
      render(<App connect={() => () => {}} />);
      await flush();
      expect(screen.getByRole("heading", { name: "My messages" })).toBeVisible();
      expect(screen.queryByText(/has been quiet/)).toBeNull();
      const seen = fetches;
      hookSeen = new Date(Date.now() - 40 * minute).toISOString();
      await act(async () => {
        await vi.advanceTimersByTimeAsync(silenceHiddenRefreshMs);
      });
      await flush();
      expect(fetches).toBeGreaterThan(seen);
      expect(screen.getByText(/has been quiet for/)).toBeVisible();
    } finally {
      visibility.mockRestore();
      vi.useRealTimers();
    }
  });
});
