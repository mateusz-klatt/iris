import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "./App";
import type { Overview, WatchFrame } from "./api";
import { toneNameForAgent } from "./notificationSound";
import * as sounds from "./notificationSound";
import { soundPreferenceKey } from "./notificationSound";
import { server, sessionOverview } from "./test/server";
import { toneGlobalGapMs } from "./toneThrottle";

function mail(seq: number, sender: string, tone?: string, senderId?: string) {
  return {
    id: `ms_${seq}`,
    thread_id: `th_${seq}`,
    seq,
    sender,
    sender_id: senderId,
    tone,
    body: "sparkle",
  };
}

function wait(ms: number) {
  return new Promise((resolve) => {
    setTimeout(resolve, ms);
  });
}

beforeEach(() => {
  delete document.body.dataset.humanUnread;
});

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  window.localStorage.removeItem(soundPreferenceKey);
});

describe("a tone for every visible message", () => {
  it("keeps a saved on setting as mail addressed to the reader", async () => {
    window.localStorage.setItem(soundPreferenceKey, "on");
    render(<App connect={() => () => {}} />);
    expect(await screen.findByRole("button", {
      name: "Notification sound plays for mail addressed to you. Click to play every message.",
    })).toHaveAttribute("data-mode", "mine");
    expect(window.localStorage.getItem(soundPreferenceKey)).toBe("mine");
  });

  it("plays a new sender's tone, ignores the message body, and does not repeat the same list", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    const play = vi.spyOn(sounds, "playNotificationTone");
    let recent = [mail(1, "claude-host", "click", "ag_claude")];
    let fetches = 0;
    server.use(http.get("*/v1/ui/overview", () => {
      fetches += 1;
      return HttpResponse.json({
        ...sessionOverview,
        human_unread: 1,
        recent_mail: recent,
      });
    }));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={0} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    expect(play).not.toHaveBeenCalled();

    recent = [
      mail(2, "claude-host", "knock", "ag_claude"),
      mail(1, "claude-host", "click", "ag_claude"),
    ];
    act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    expect(play).toHaveBeenCalledWith("knock");

    const seen = fetches;
    act(() => onFrame?.({ cursor: 3, kind: "visible_mail" }));
    await waitFor(() => expect(fetches).toBeGreaterThan(seen));
    await act(async () => {
      await Promise.resolve();
    });
    expect(play).toHaveBeenCalledTimes(1);
  });

  it("uses the sender's stable tone when no tone was chosen", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    const play = vi.spyOn(sounds, "playNotificationTone");
    let recent = [mail(1, "other", "click", "ag_other")];
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      recent_mail: recent,
    })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    recent = [mail(2, "claude-host", undefined, "ag_claude"), mail(1, "other", "click", "ag_other")];
    act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    expect(play).toHaveBeenCalledWith(toneNameForAgent("ag_claude"));
  });

  it("plays senders in arrival order, spaced by the global gap, and a human message uses the chime", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    const play = vi.spyOn(sounds, "playNotificationTone");
    let recent = [mail(1, "claude-host", "click", "ag_claude")];
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      recent_mail: recent,
    })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();

    recent = [
      mail(3, "claude-host", "bell", "ag_claude"),
      mail(2, "human"),
      mail(1, "claude-host", "click", "ag_claude"),
    ];
    act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    expect(play).toHaveBeenNthCalledWith(1, "chime");
    await waitFor(() => expect(play).toHaveBeenCalledTimes(2), { timeout: toneGlobalGapMs + 1_500 });
    expect(play).toHaveBeenNthCalledWith(2, "bell");
  });

  it("plays one tone when the same sender arrives twice in one fetch", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    const play = vi.spyOn(sounds, "playNotificationTone");
    let recent = [mail(1, "claude-host", "click", "ag_claude")];
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      recent_mail: recent,
    })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    recent = [
      mail(3, "claude-host", "sparkle", "ag_claude"),
      mail(2, "claude-host", "knock", "ag_claude"),
    ];
    act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    expect(play).toHaveBeenCalledWith("knock");
    await wait(toneGlobalGapMs + 80);
    expect(play).toHaveBeenCalledTimes(1);
  });

  it("does not play the same sender again until the sender gap has passed", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    const play = vi.spyOn(sounds, "playNotificationTone");
    let recent = [mail(1, "other", "click", "ag_other")];
    let fetches = 0;
    server.use(http.get("*/v1/ui/overview", () => {
      fetches += 1;
      return HttpResponse.json({
        ...sessionOverview,
        recent_mail: recent,
      });
    }));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={0} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    recent = [mail(2, "claude-host", "knock", "ag_claude"), mail(1, "other", "click", "ag_other")];
    act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    recent = [mail(3, "claude-host", "bell", "ag_claude"), ...recent];
    const seen = fetches;
    act(() => onFrame?.({ cursor: 3, kind: "visible_mail" }));
    await waitFor(() => expect(fetches).toBeGreaterThan(seen));
    await act(async () => {
      await Promise.resolve();
    });
    expect(play).toHaveBeenCalledTimes(1);
    await wait(toneGlobalGapMs + 80);
    expect(play).toHaveBeenCalledTimes(1);
    expect(play).toHaveBeenCalledWith("knock");
  });

  it("in mail-to-me mode ignores other senders and still plays mail addressed to the reader", async () => {
    window.localStorage.setItem(soundPreferenceKey, "mine");
    const play = vi.spyOn(sounds, "playNotificationTone");
    let unread = 1;
    let recent = [mail(1, "claude-host", "click", "ag_claude")];
    let newest = { thread_id: "th_1", sender: "claude-host", tone: "click" };
    let fetches = 0;
    server.use(http.get("*/v1/ui/overview", () => {
      fetches += 1;
      return HttpResponse.json({
        ...sessionOverview,
        human_unread: unread,
        newest_mail: newest,
        recent_mail: recent,
      });
    }));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    expect(await screen.findByRole("button", { name: /Rollout check/ })).toBeVisible();
    recent = [mail(2, "codex-sample", "knock", "ag_codex"), mail(1, "claude-host", "click", "ag_claude")];
    const seen = fetches;
    act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
    await act(async () => {
      await Promise.resolve();
    });
    expect(fetches).toBe(seen);
    expect(play).not.toHaveBeenCalled();

    unread = 2;
    newest = { thread_id: "th_3", sender: "claude-host", tone: "bell" };
    recent = [mail(3, "claude-host", "bell", "ag_claude"), ...recent];
    act(() => onFrame?.({ cursor: 3, kind: "person_mail" }));
    expect(await screen.findByRole("status")).toHaveTextContent("claude-host wrote");
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    expect(play).toHaveBeenCalledWith("bell");
  });

  it("stays silent for other senders while sound is off", async () => {
    const play = vi.spyOn(sounds, "playNotificationTone");
    let recent = [mail(1, "claude-host", "click", "ag_claude")];
    let fetches = 0;
    server.use(http.get("*/v1/ui/overview", () => {
      fetches += 1;
      return HttpResponse.json({
        ...sessionOverview,
        recent_mail: recent,
      });
    }));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    recent = [mail(2, "codex-sample", "knock", "ag_codex")];
    const seen = fetches;
    act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
    await act(async () => {
      await Promise.resolve();
    });
    expect(fetches).toBe(seen);
    expect(play).not.toHaveBeenCalled();
  });

  it("plays mail to the reader once when that message is also in the visible list", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    const play = vi.spyOn(sounds, "playNotificationTone");
    let unread = 1;
    let recent = [mail(1, "claude-host", "click", "ag_claude")];
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      human_unread: unread,
      newest_mail: { thread_id: "th_1", sender: "claude-host", tone: "click" },
      recent_mail: recent,
    })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    expect(await screen.findByRole("button", { name: /Rollout check/ })).toBeVisible();
    unread = 2;
    recent = [
      mail(2, "claude-host", "bell", "ag_claude"),
      mail(1, "claude-host", "click", "ag_claude"),
    ];
    act(() => onFrame?.({ cursor: 4, kind: "person_mail" }));
    expect(await screen.findByRole("status")).toHaveTextContent("claude-host wrote");
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    expect(play).toHaveBeenCalledWith("bell");
    await wait(toneGlobalGapMs + 80);
    expect(play).toHaveBeenCalledTimes(1);
  });

  it("still plays mail to the reader when an older hub sends no visible list", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    const play = vi.spyOn(sounds, "playNotificationTone");
    let unread = 1;
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      human_unread: unread,
      newest_mail: { thread_id: "th_1", sender: "claude-host", tone: "knock" },
    })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    unread = 2;
    act(() => onFrame?.({ cursor: 2, kind: "person_mail" }));
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    expect(play).toHaveBeenCalledWith("knock");
  });

  it("drops a queued tone when sound is turned off before the gap", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    const play = vi.spyOn(sounds, "playNotificationTone");
    const user = userEvent.setup();
    let recent = [mail(1, "claude-host", "click", "ag_claude")];
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      recent_mail: recent,
    })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    recent = [mail(3, "claude-host", "bell", "ag_claude"), mail(2, "human")];
    act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    await user.click(screen.getByRole("button", {
      name: "Notification sound plays for every message. Click to turn sound off.",
    }));
    await wait(toneGlobalGapMs + 80);
    expect(play).toHaveBeenCalledTimes(1);
  });

  it("drops a queued tone when the console unmounts before the gap", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    const play = vi.spyOn(sounds, "playNotificationTone");
    let recent = [mail(1, "claude-host", "click", "ag_claude")];
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      recent_mail: recent,
    })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    const view = render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    recent = [mail(3, "claude-host", "bell", "ag_claude"), mail(2, "human")];
    act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    view.unmount();
    await wait(toneGlobalGapMs + 80);
    expect(play).toHaveBeenCalledTimes(1);
  });

  it("leaves the console up when a visible-message tone throws", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    const play = vi.spyOn(sounds, "playNotificationTone").mockImplementation(() => {
      throw new Error("no audio");
    });
    let recent = [mail(1, "claude-host", "click", "ag_claude")];
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      recent_mail: recent,
    })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    recent = [mail(2, "human")];
    act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
    await waitFor(() => expect(play).toHaveBeenCalledWith("chime"));
    expect(screen.getByRole("heading", { name: "My messages" })).toBeVisible();
    expect(screen.queryByText("Iris could not load this view.")).toBeNull();
  });

  it("takes the current list as the baseline when every-message sound is turned on", async () => {
    window.localStorage.setItem(soundPreferenceKey, "mine");
    const play = vi.spyOn(sounds, "playNotificationTone");
    const user = userEvent.setup();
    let recent = [mail(1, "claude-host", "click", "ag_claude")];
    let fetches = 0;
    server.use(http.get("*/v1/ui/overview", () => {
      fetches += 1;
      return HttpResponse.json({ ...sessionOverview, recent_mail: recent });
    }));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    recent = [mail(2, "codex-sample", "knock", "ag_codex"), mail(1, "claude-host", "click", "ag_claude")];
    const seen = fetches;
    await user.click(screen.getByRole("button", {
      name: "Notification sound plays for mail addressed to you. Click to play every message.",
    }));
    await waitFor(() => expect(fetches).toBeGreaterThan(seen));
    await act(async () => {
      await Promise.resolve();
    });
    expect(play).not.toHaveBeenCalled();
    recent = [mail(3, "codex-sample", "bell", "ag_codex"), ...recent];
    act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    expect(play).toHaveBeenCalledWith("bell");
  });

  it("uses a post-switch overview for the baseline even when an older refresh lands first", async () => {
    window.localStorage.setItem(soundPreferenceKey, "mine");
    const play = vi.spyOn(sounds, "playNotificationTone");
    const user = userEvent.setup();
    const first = mail(1, "claude-host", "click", "ag_claude");
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({ ...sessionOverview, recent_mail: [first] })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={0} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    const answers: ((overview: Overview) => void)[] = [];
    server.use(http.get("*/v1/ui/overview", () => new Promise<Response>((resolve) => answers.push((overview) => resolve(HttpResponse.json(overview))))));
    act(() => onFrame?.({ cursor: 2, kind: "changed" }));
    await waitFor(() => expect(answers).toHaveLength(1));
    await user.click(screen.getByRole("button", {
      name: "Notification sound plays for mail addressed to you. Click to play every message.",
    }));
    await waitFor(() => expect(answers).toHaveLength(2));

    act(() => answers[0]!({ ...sessionOverview, agents: [], recent_mail: [first] }));
    expect(await screen.findByRole("button", { name: "Fleet0" })).toBeVisible();
    const older = mail(2, "codex-sample", "knock", "ag_codex");
    act(() => answers[1]!({ ...sessionOverview, recent_mail: [older, first] }));
    expect(await screen.findByRole("button", { name: "Fleet1" })).toBeVisible();
    expect(play).not.toHaveBeenCalled();

    act(() => onFrame?.({ cursor: 3, kind: "visible_mail" }));
    await waitFor(() => expect(answers).toHaveLength(3));
    const fresh = mail(3, "codex-sample", "bell", "ag_codex");
    act(() => answers[2]!({ ...sessionOverview, recent_mail: [fresh, older, first] }));
    await waitFor(() => expect(play.mock.calls).toEqual([["bell"]]));
  });

  it("does not play a queued every-message tone after sound is turned off and back to mail", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    const play = vi.spyOn(sounds, "playNotificationTone");
    const user = userEvent.setup();
    let recent = [mail(1, "claude-host", "click", "ag_claude")];
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      recent_mail: recent,
    })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    recent = [mail(3, "claude-host", "bell", "ag_claude"), mail(2, "human")];
    act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    await user.click(screen.getByRole("button", {
      name: "Notification sound plays for every message. Click to turn sound off.",
    }));
    await user.click(screen.getByRole("button", {
      name: "Notification sound off. Click to play mail addressed to you.",
    }));
    await wait(toneGlobalGapMs + 80);
    expect(play).toHaveBeenNthCalledWith(1, "chime");
    expect(play).not.toHaveBeenCalledWith("bell");
    expect(play.mock.calls).toHaveLength(2);
  });

  it("refetches once when mail to the reader and any visible mail arrive together", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    let fetches = 0;
    server.use(http.get("*/v1/ui/overview", () => {
      fetches += 1;
      return HttpResponse.json(sessionOverview);
    }));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    const seen = fetches;
    act(() => onFrame?.({ cursor: 2, kind: "person_mail" }));
    act(() => onFrame?.({ cursor: 3, kind: "visible_mail" }));
    await waitFor(() => expect(fetches).toBe(seen + 1));
    await act(async () => {
      await Promise.resolve();
    });
    expect(fetches).toBe(seen + 1);
  });

  it("does not refetch visible mail again while a refresh is still inside the gap", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    let fetches = 0;
    server.use(http.get("*/v1/ui/overview", () => {
      fetches += 1;
      return HttpResponse.json({
        ...sessionOverview,
        repositories: [{ id: "rp_iris", name: fetches === 1 ? "iris" : "iris-refreshed", aliases: ["iris-wt"] }],
      });
    }));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    const view = render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    act(() => onFrame?.({ cursor: 1, kind: "changed" }));
    expect(await screen.findByRole("option", { name: "iris-refreshed · rp_iris" })).toBeVisible();
    const seen = fetches;
    act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
    await act(async () => {
      await Promise.resolve();
    });
    expect(fetches).toBe(seen);
    view.unmount();
  });

  it("refreshes the thread list when visible mail is followed by changed, without waiting out the gap", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    let threadLists = 0;
    server.use(http.get("*/v1/ui/threads", ({ request }) => {
      const url = new URL(request.url);
      if (url.pathname !== "/v1/ui/threads") {
        return undefined;
      }
      threadLists += 1;
      return HttpResponse.json({
        threads: [{
          id: "ms_root",
          subject: threadLists === 1 ? "Rollout check" : "Fresh thread",
          participants: ["claude-host", "human"],
          count: 1,
          last_at: "2026-11-06T10:05:00Z",
          unread: 1,
        }],
      });
    }));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    const view = render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("button", { name: /Rollout check/ })).toBeVisible();
    const seen = threadLists;
    act(() => {
      onFrame?.({ cursor: 2, kind: "visible_mail" });
      onFrame?.({ cursor: 3, kind: "changed" });
    });
    expect(await screen.findByRole("button", { name: /Fresh thread/ })).toBeVisible();
    expect(threadLists).toBe(seen + 1);
    view.unmount();
  });

  it("does not refetch visible mail while the tab is hidden", async () => {
    window.localStorage.setItem(soundPreferenceKey, "all");
    const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    let fetches = 0;
    server.use(http.get("*/v1/ui/overview", () => {
      fetches += 1;
      return HttpResponse.json(sessionOverview);
    }));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    try {
      render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
      expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
      const seen = fetches;
      act(() => {
        document.dispatchEvent(new Event("visibilitychange"));
      });
      act(() => onFrame?.({ cursor: 2, kind: "visible_mail" }));
      await act(async () => {
        await Promise.resolve();
      });
      expect(fetches).toBe(seen);
    } finally {
      visibility.mockRestore();
    }
  });
});
