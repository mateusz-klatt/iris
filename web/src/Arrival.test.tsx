import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, describe, expect, it, vi } from "vitest";

import { App } from "./App";
import type { WatchFrame } from "./api";
import * as sounds from "./notificationSound";
import { soundPreferenceKey } from "./notificationSound";
import { server, sessionOverview } from "./test/server";

function trackRequests() {
  const counts = { overview: 0, doctor: 0, threads: 0 };
  const listener = ({ request }: { request: Request }) => {
    const path = new URL(request.url).pathname;
    if (path === "/v1/ui/overview") counts.overview += 1;
    else if (path === "/v1/ui/doctor") counts.doctor += 1;
    else if (path === "/v1/ui/threads") counts.threads += 1;
  };
  server.events.on("request:start", listener);
  return {
    snapshot: () => ({ ...counts }),
    reset: () => {
      counts.overview = 0;
      counts.doctor = 0;
      counts.threads = 0;
    },
    stop: () => server.events.removeListener("request:start", listener),
  };
}

function hideTab(): () => void {
  const original = Object.getOwnPropertyDescriptor(document, "visibilityState");
  Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "hidden" });
  act(() => {
    document.dispatchEvent(new Event("visibilitychange"));
  });
  return () => {
    if (original === undefined) {
      Reflect.deleteProperty(document, "visibilityState");
      return;
    }
    Object.defineProperty(document, "visibilityState", original);
  };
}

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  window.localStorage.removeItem(soundPreferenceKey);
});

describe("mail addressed to the person", () => {
  it("announces the newest sender once, plays that tone, and opens the thread", async () => {
    window.localStorage.setItem(soundPreferenceKey, "on");
    const play = vi.spyOn(sounds, "playNotificationTone");
    const notify = vi.fn();
    vi.stubGlobal("Notification", notify);
    let unread = 1;
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      human_unread: unread,
      newest_mail: { thread_id: "ms_root", sender: "claude-host", label: "Zebra", tone: "bell" },
    })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    expect(await screen.findByRole("button", { name: /Rollout check/ })).toBeVisible();
    expect(play).not.toHaveBeenCalled();
    expect(screen.queryByRole("button", { name: "Open the conversation" })).toBeNull();

    unread = 4;
    act(() => onFrame?.({ cursor: 2, kind: "person_mail" }));
    const banner = await screen.findByRole("status");
    expect(banner).toHaveTextContent("claude-host agent label: Zebra wrote, 3 new");
    expect(banner.querySelector(".agent-label")).toHaveTextContent("Zebra");
    expect(play).toHaveBeenCalledTimes(1);
    expect(play).toHaveBeenCalledWith("bell");
    expect(notify).not.toHaveBeenCalled();
    await userEvent.setup().click(screen.getByRole("button", { name: "Open the conversation" }));
    expect(await screen.findByRole("heading", { name: "Rollout check" })).toBeVisible();
  });

  it("plays an omitted compact sender's stable tone from recent_mail.sender_id", async () => {
    window.localStorage.setItem(soundPreferenceKey, "on");
    const play = vi.spyOn(sounds, "playNotificationTone");
    let unread = 0;
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      agents: [],
      agent_count: 1,
      hidden_agents: 1,
      human_unread: unread,
      visible_mail: unread,
      ...(unread > 0
        ? {
            newest_mail: { id: "ms_compact_1", thread_id: "ms_root", sender: "codex-inactive" },
            recent_mail: [{ id: "ms_compact_1", thread_id: "ms_root", sender: "codex-inactive", sender_id: "ag_inactive_tone" }],
          }
        : { recent_mail: [] }),
    })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    expect(await screen.findByRole("button", { name: /Rollout check/ })).toBeVisible();

    unread = 1;
    act(() => onFrame?.({ cursor: 2, kind: "person_mail" }));
    expect(await screen.findByRole("status")).toHaveTextContent("codex-inactive wrote");
    expect(play).toHaveBeenCalledWith(sounds.toneNameForAgent("ag_inactive_tone"));
  });

  it("fetches only the overview for person mail while hidden, and ignores visible mail and an unknown kind", async () => {
    const tracker = trackRequests();
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    try {
      render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
      expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
      expect(await screen.findByRole("button", { name: /Rollout check/ })).toBeVisible();
      tracker.reset();
      act(() => onFrame?.({ cursor: 2, kind: "future" }));
      await act(async () => {
        await Promise.resolve();
      });
      expect(tracker.snapshot()).toEqual({ overview: 0, doctor: 0, threads: 0 });

      const restore = hideTab();
      try {
        act(() => onFrame?.({ cursor: 3, kind: "person_mail" }));
        await waitFor(() => expect(tracker.snapshot()).toEqual({ overview: 1, doctor: 0, threads: 0 }));
        tracker.reset();
        act(() => onFrame?.({ cursor: 4, kind: "visible_mail" }));
        await act(async () => {
          await Promise.resolve();
        });
        expect(tracker.snapshot()).toEqual({ overview: 0, doctor: 0, threads: 0 });
      } finally {
        restore();
      }
    } finally {
      tracker.stop();
    }
  });

  it("says mail arrived when an older hub sent no newest mail, and stays quiet when sound is off", async () => {
    const contexts = vi.fn();
    vi.stubGlobal("AudioContext", contexts);
    const play = vi.spyOn(sounds, "playNotificationTone");
    let unread = 1;
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({ ...sessionOverview, human_unread: unread })));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    unread = 2;
    act(() => onFrame?.({ cursor: 2, kind: "person_mail" }));
    expect(await screen.findByText("New mail arrived")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Open the conversation" })).toBeNull();
    expect(play).toHaveBeenCalledWith("chime");
    expect(contexts).not.toHaveBeenCalled();
  });

  it("leaves the console up when the mail ping fails", async () => {
    let fail = false;
    server.use(http.get("*/v1/ui/overview", () => fail
      ? new HttpResponse(null, { status: 500 })
      : HttpResponse.json(sessionOverview)));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    const tracker = trackRequests();
    try {
      fail = true;
      const before = tracker.snapshot().overview;
      act(() => onFrame?.({ cursor: 2, kind: "person_mail" }));
      await waitFor(() => expect(tracker.snapshot().overview).toBe(before + 1));
      expect(screen.getByRole("heading", { name: "My messages" })).toBeVisible();
      expect(screen.queryByText("Iris could not load this view.")).toBeNull();
    } finally {
      tracker.stop();
    }
  });

  it("drops a mail ping that a full reload has already overtaken", async () => {
    const waiting: Array<(body: unknown) => void> = [];
    let served = 0;
    server.use(http.get("*/v1/ui/overview", () => {
      served += 1;
      if (served === 1) {
        return HttpResponse.json(sessionOverview);
      }
      return new Promise((resolve) => {
        waiting.push((body) => resolve(HttpResponse.json(body as Record<string, unknown>)));
      });
    }));
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={0} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    expect(await screen.findByRole("button", { name: /Rollout check/ })).toBeVisible();
    act(() => onFrame?.({ cursor: 2, kind: "person_mail" }));
    act(() => onFrame?.({ cursor: 3, kind: "changed" }));
    await act(async () => {
      await Promise.resolve();
    });
    expect(waiting.length).toBeGreaterThanOrEqual(2);
    waiting[0]!({
      ...sessionOverview,
      human_unread: 9,
      newest_mail: { thread_id: "ms_stale", sender: "stale-sender" },
    });
    await act(async () => {
      await Promise.resolve();
    });
    expect(screen.queryByText(/stale-sender/)).toBeNull();
    waiting[1]!({
      ...sessionOverview,
      human_unread: 2,
      newest_mail: { thread_id: "ms_root", sender: "claude-host", label: "Zebra" },
    });
    expect(await screen.findByRole("status")).toHaveTextContent("claude-host agent label: Zebra wrote");
    expect(screen.queryByText(/stale-sender/)).toBeNull();
  });

  it("clears an active repository filter when opening arrived mail from another repository", async () => {
    const user = userEvent.setup();
    let unread = 1;
    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json({
        ...sessionOverview,
        repositories: [
          ...sessionOverview.repositories,
          { id: "rp_sample", name: "sample", aliases: ["sample-wt"], console_access: "rw" },
        ],
        human_unread: unread,
        newest_mail: { thread_id: "ms_sample", sender: "codex-sample" },
      })),
      http.get("*/v1/ui/threads/:id", ({ params, request }) => {
        const repo = new URL(request.url).searchParams.get("repository_id") ?? "";
        if (params.id === "ms_sample" && repo === "") {
          return HttpResponse.json({
            id: "ms_sample",
            high_water_message_id: "ms_sample",
            messages: [{
              id: "ms_sample",
              sender: "codex-sample",
              repository_id: "rp_sample",
              recipients: [{ name: "human", state: "pending" }],
              subject: "Sample alert",
              body: "Check sample build.",
              created_at: "2026-11-06T12:00:00Z",
            }],
          });
        }
        return HttpResponse.json({ error: { code: "not_found", message: "unknown thread" } }, { status: 404 });
      }),
    );
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={60_000} />);
    const repoSelect = await screen.findByRole("combobox", { name: "Repository" });
    await user.selectOptions(repoSelect, "rp_iris");
    expect(window.location.hash).toBe("#/messages?repository_id=rp_iris");

    unread = 2;
    act(() => onFrame?.({ cursor: 2, kind: "person_mail" }));
    await user.click(await screen.findByRole("button", { name: "Open the conversation" }));

    expect(await screen.findByRole("heading", { name: "Sample alert" })).toBeVisible();
    expect(screen.getByRole("combobox", { name: "Repository" })).toHaveValue("");
    expect(window.location.hash).toBe("#/messages/thread/ms_sample");
    expect(screen.queryByText("This link is unavailable.")).toBeNull();
  });

  it("versions concurrent overview pings so an older unread count cannot replay an arrival", async () => {
    window.localStorage.setItem(soundPreferenceKey, "on");
    const play = vi.spyOn(sounds, "playNotificationTone");
    const overviews: Array<(body: unknown) => void> = [];
    const doctors: Array<() => void> = [];
    let served = 0;
    server.use(
      http.get("*/v1/ui/overview", () => {
        served += 1;
        if (served === 1) {
          return HttpResponse.json({ ...sessionOverview, human_unread: 1 });
        }
        return new Promise((resolve) => {
          overviews.push((body) => resolve(HttpResponse.json(body as Record<string, unknown>)));
        });
      }),
      http.get("*/v1/ui/doctor", () => {
        if (served <= 1) {
          return HttpResponse.json({ hosts: [] });
        }
        return new Promise((resolve) => {
          doctors.push(() => resolve(HttpResponse.json({ hosts: [] })));
        });
      }),
    );
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={0} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    expect(await screen.findByRole("button", { name: /Rollout check/ })).toBeVisible();
    expect(play).not.toHaveBeenCalled();

    // Two concurrent person_mail pings: the second settles before the first.
    act(() => onFrame?.({ cursor: 2, kind: "person_mail" }));
    act(() => onFrame?.({ cursor: 3, kind: "person_mail" }));
    await waitFor(() => expect(overviews).toHaveLength(2));

    act(() => overviews[1]!({
      ...sessionOverview,
      human_unread: 3,
      newest_mail: { thread_id: "ms_second", sender: "claude-host", tone: "bell" },
    }));
    expect(await screen.findByRole("status")).toHaveTextContent("claude-host wrote, 2 new");
    expect(play).toHaveBeenCalledTimes(1);
    expect(document.body.dataset.humanUnread).toBe("3");

    // The older ping resolves late with human_unread=2; it must not regress humanUnread.
    act(() => overviews[0]!({
      ...sessionOverview,
      human_unread: 2,
      newest_mail: { thread_id: "ms_first", sender: "claude-host", tone: "click" },
    }));
    await act(async () => {
      await Promise.resolve();
    });
    expect(document.body.dataset.humanUnread).toBe("3");

    // A full reload starts (seeing human_unread=3), and while doctor is in flight a newer
    // person_mail ping lands with human_unread=4; finishing doctor must not regress to 3.
    act(() => onFrame?.({ cursor: 4, kind: "changed" }));
    await waitFor(() => expect(overviews).toHaveLength(3));
    act(() => overviews[2]!({
      ...sessionOverview,
      human_unread: 3,
      newest_mail: { thread_id: "ms_second", sender: "claude-host", tone: "bell" },
    }));
    act(() => onFrame?.({ cursor: 5, kind: "person_mail" }));
    await waitFor(() => expect(overviews).toHaveLength(4));
    act(() => overviews[3]!({
      ...sessionOverview,
      human_unread: 4,
      newest_mail: { thread_id: "ms_fourth", sender: "codex-sample", tone: "sparkle" },
    }));
    await waitFor(() => expect(document.body.dataset.humanUnread).toBe("4"));
    await waitFor(() => expect(play).toHaveBeenCalledTimes(2));
    expect(play).toHaveBeenLastCalledWith("sparkle");

    act(() => doctors[0]!());
    await act(async () => {
      await Promise.resolve();
    });
    expect(document.body.dataset.humanUnread).toBe("4");

    // Subsequent refresh at human_unread=4 does not re-announce or replay the tone.
    act(() => onFrame?.({ cursor: 6, kind: "person_mail" }));
    await waitFor(() => expect(overviews).toHaveLength(5));
    act(() => overviews[4]!({
      ...sessionOverview,
      human_unread: 4,
      newest_mail: { thread_id: "ms_fourth", sender: "claude-host", tone: "sparkle" },
    }));
    await act(async () => {
      await Promise.resolve();
    });
    expect(play).toHaveBeenCalledTimes(2);
  });
});
