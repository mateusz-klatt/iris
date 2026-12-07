import { afterEach, describe, expect, it, vi } from "vitest";

import {
  activityMs,
  defaultSilenceMinutes,
  quietAgents,
  setSilenceEnabled,
  setSilenceMinutes,
  silenceEnabled,
  silenceMinutes,
  silenceMinutesKey,
  silencePreferenceKey,
  type SilenceAgent,
} from "./silenceAlert";

const now = Date.parse("2026-12-07T12:00:00Z");
const minute = 60_000;

function at(minutesAgo: number): string {
  return new Date(now - minutesAgo * minute).toISOString();
}

function agent(overrides: Partial<SilenceAgent> = {}): SilenceAgent {
  return {
    id: "ag_claude",
    name: "claude-host",
    state: "active",
    last_seen: at(5),
    hook_seen: null,
    watch_seen: null,
    last_sent: null,
    ...overrides,
  };
}

function memoryStorage(initial: Record<string, string> = {}) {
  const values = new Map(Object.entries(initial));
  return {
    getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => {
      values.set(key, value);
    },
    read: (key: string) => values.get(key) ?? null,
  };
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("silence setting", () => {
  it("stays off, at 30 minutes, until the reader opts in", () => {
    expect(defaultSilenceMinutes).toBe(30);
    const storage = memoryStorage();
    expect(silenceEnabled(storage)).toBe(false);
    expect(silenceMinutes(storage)).toBe(30);
    expect(silenceMinutes(memoryStorage({ [silenceMinutesKey]: "nope" }))).toBe(30);
    expect(silenceMinutes(memoryStorage({ [silenceMinutesKey]: "0" }))).toBe(30);
    expect(silenceMinutes(memoryStorage({ [silenceMinutesKey]: "15.5" }))).toBe(30);
    setSilenceEnabled(true, storage);
    expect(storage.read(silencePreferenceKey)).toBe("on");
    expect(silenceEnabled(storage)).toBe(true);
    setSilenceMinutes(15, storage);
    expect(storage.read(silenceMinutesKey)).toBe("15");
    expect(silenceMinutes(storage)).toBe(15);
    setSilenceMinutes(0, storage);
    setSilenceMinutes(1.5, storage);
    expect(storage.read(silenceMinutesKey)).toBe("15");
    setSilenceEnabled(false, storage);
    expect(silenceEnabled(storage)).toBe(false);
  });

  it("treats blocked or missing storage as off and 30 minutes", () => {
    const storage = {
      getItem: () => {
        throw new Error("storage disabled");
      },
      setItem: () => {
        throw new Error("storage disabled");
      },
    };
    expect(silenceEnabled(storage)).toBe(false);
    expect(silenceMinutes(storage)).toBe(30);
    expect(() => setSilenceEnabled(true, storage)).not.toThrow();
    expect(() => setSilenceMinutes(10, storage)).not.toThrow();
    vi.stubGlobal("localStorage", undefined);
    expect(silenceEnabled()).toBe(false);
    expect(silenceMinutes()).toBe(30);
    expect(() => setSilenceEnabled(true)).not.toThrow();
    expect(() => setSilenceMinutes(10)).not.toThrow();
  });
});

describe("who has been quiet", () => {
  it("uses the newest of the four hub signals and ignores anything else on the agent", () => {
    const row = {
      ...agent({ last_seen: at(90), hook_seen: at(40), watch_seen: at(10), last_sent: at(70) }),
      body: at(1),
    };
    expect(activityMs(row)).toBe(now - 10 * minute);
    expect(activityMs(agent({ last_seen: null, hook_seen: "", watch_seen: "not-a-time", last_sent: at(12) }))).toBe(now - 12 * minute);
    expect(activityMs({ id: "ag_x", name: "x", state: "active", last_seen: at(3) })).toBe(now - 3 * minute);
    expect(activityMs(agent({ last_seen: null, hook_seen: null, watch_seen: null, last_sent: null }))).toBeNull();
  });

  it("lists only an active agent whose newest signal is at least the threshold old", () => {
    const quiet = agent({ id: "ag_quiet", name: "quiet-host", label: "Zebra", tone: "bell", last_seen: at(30), hook_seen: at(90), last_sent: at(80) });
    const justInside = agent({ id: "ag_recent", name: "recent-host", last_seen: at(90), hook_seen: new Date(now - 30 * minute + 1).toISOString() });
    const seen = agent({ id: "ag_seen", name: "seen-host", last_seen: at(5), hook_seen: at(90), last_sent: at(90) });
    const wrote = agent({ id: "ag_wrote", name: "wrote-host", last_seen: at(90), last_sent: at(1) });
    const watched = agent({ id: "ag_watch", name: "watch-host", last_seen: at(90), watch_seen: at(1) });
    const ended = agent({ id: "ag_ended", name: "ended-host", state: "ended", last_seen: at(400) });
    const offline = agent({ id: "ag_off", name: "offline-host", state: "offline", last_seen: at(400) });
    const lost = agent({ id: "ag_lost", name: "lost-host", state: "lost", last_seen: at(400) });
    const unmeasured = agent({ id: "ag_none", name: "unmeasured-host", last_seen: null });
    const found = quietAgents([quiet, justInside, seen, wrote, watched, ended, offline, lost, unmeasured], now, 30);
    expect(found.map((item) => item.id)).toEqual(["ag_quiet"]);
    expect(found[0]).toMatchObject({ name: "quiet-host", label: "Zebra", tone: "bell", quietMinutes: 30, activityMs: now - 30 * minute });
  });

  it("counts a signal that is exactly the threshold, and whole minutes after that", () => {
    const exact = agent({ last_seen: new Date(now - 30 * minute).toISOString() });
    expect(quietAgents([exact], now, 30)).toMatchObject([{ quietMinutes: 30 }]);
    const later = agent({ last_seen: new Date(now - 31 * minute - 59_000).toISOString() });
    expect(quietAgents([later], now, 30)[0]?.quietMinutes).toBe(31);
    expect(quietAgents([exact], now, 31)).toEqual([]);
  });
});
