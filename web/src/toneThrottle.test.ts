import { describe, expect, it } from "vitest";

import {
  emptyToneThrottle,
  planTones,
  toneGlobalGapMs,
  toneSenderGapMs,
  type ToneThrottleState,
} from "./toneThrottle";

describe("tone spacing", () => {
  it("uses a five second sender gap and a 400ms gap between any tones", () => {
    expect(toneSenderGapMs).toBe(5_000);
    expect(toneGlobalGapMs).toBe(400);
  });

  it("leaves the previous state untouched and drops nothing from an empty batch", () => {
    const start = emptyToneThrottle();
    const planned = planTones(start, [], 1_000);
    expect(planned.planned).toEqual([]);
    expect(planned.state).toEqual({ lastGlobal: null, lastBySender: {} });
    planned.state.lastBySender.a = 1;
    expect(start).toEqual({ lastGlobal: null, lastBySender: {} });
  });

  it("spaces different senders by the global gap and keeps that plan off the input", () => {
    const start = emptyToneThrottle();
    const planned = planTones(start, [
      { sender: "ag_a", tone: "bell" },
      { sender: "ag_b", tone: "knock" },
      { sender: "ag_c", tone: "click" },
    ], 1_000);
    expect(planned.planned).toEqual([
      { sender: "ag_a", tone: "bell", at: 1_000 },
      { sender: "ag_b", tone: "knock", at: 1_000 + toneGlobalGapMs },
      { sender: "ag_c", tone: "click", at: 1_000 + 2 * toneGlobalGapMs },
    ]);
    expect(start.lastGlobal).toBeNull();
    expect(start.lastBySender).toEqual({});
  });

  it("drops a sender already heard inside the sender gap without delaying the next sender", () => {
    const heard: ToneThrottleState = {
      lastGlobal: 0,
      lastBySender: { ag_a: 0 },
    };
    const now = toneSenderGapMs - 1;
    const planned = planTones(heard, [
      { sender: "ag_a", tone: "bell" },
      { sender: "ag_a", tone: "sparkle" },
      { sender: "ag_b", tone: "knock" },
    ], now);
    expect(planned.planned).toEqual([
      { sender: "ag_b", tone: "knock", at: now },
    ]);
    expect(planned.state.lastGlobal).toBe(now);
    expect(planned.state.lastBySender.ag_a).toBe(0);
  });

  it("plays the same sender again once the sender gap has elapsed, and holds the global gap", () => {
    const heard: ToneThrottleState = {
      lastGlobal: 0,
      lastBySender: { ag_a: 0 },
    };
    const tooSoon = planTones(heard, [{ sender: "ag_a", tone: "bell" }], toneSenderGapMs - 1);
    expect(tooSoon.planned).toEqual([]);
    expect(tooSoon.state.lastGlobal).toBe(0);

    const allowed = planTones(heard, [{ sender: "ag_a", tone: "knock" }], toneSenderGapMs);
    expect(allowed.planned).toEqual([
      { sender: "ag_a", tone: "knock", at: toneSenderGapMs },
    ]);

    const held = planTones(heard, [{ sender: "ag_b", tone: "click" }], toneGlobalGapMs - 1);
    expect(held.planned).toEqual([
      { sender: "ag_b", tone: "click", at: toneGlobalGapMs },
    ]);
    const exact = planTones(heard, [{ sender: "ag_b", tone: "click" }], toneGlobalGapMs);
    expect(exact.planned).toEqual([
      { sender: "ag_b", tone: "click", at: toneGlobalGapMs },
    ]);
  });

  it("plays one tone per sender even when the batch takes longer than the sender gap", () => {
    const first = { sender: "ag_first", tone: "bell" };
    const distinct = Array.from({ length: Math.ceil(toneSenderGapMs / toneGlobalGapMs) }, (_, index) => ({
      sender: `ag_${index}`, tone: "click",
    }));
    const requests = [first, ...distinct, { ...first, tone: "sparkle" }];
    const planned = planTones(emptyToneThrottle(), requests, 0).planned;
    expect(planned.map(({ sender, tone }) => ({ sender, tone }))).toEqual([first, ...distinct]);
    expect(planned.at(-1)?.at).toBeGreaterThan(toneSenderGapMs);
  });
});
