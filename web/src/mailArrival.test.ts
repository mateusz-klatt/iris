import { describe, expect, it } from "vitest";

import type { Agent } from "./api";
import i18n, { loadLocale } from "./i18n";
import { mailArrivalParts, mailArrivalTone, recentMailTone, toneSenderKey } from "./mailArrival";
import { toneNameForAgent } from "./notificationSound";
import { sessionOverview } from "./test/server";

const agent: Agent = { ...sessionOverview.agents[0]!, tone: "bell" };

describe("mail arrival", () => {
  it("splits around the sender slot in every word order and falls back when unnamed", async () => {
    expect(mailArrivalParts("", 1, i18n.t.bind(i18n))).toBe("New mail arrived");
    expect(mailArrivalParts("", 3, i18n.t.bind(i18n))).toBe("3 new messages");
    expect(mailArrivalParts("claude-host", 1, i18n.t.bind(i18n))).toEqual({ before: "", after: " wrote" });
    expect(mailArrivalParts("claude-host", 3, i18n.t.bind(i18n))).toEqual({ before: "", after: " wrote, 3 new" });
    await loadLocale("ga");
    try {
      expect(mailArrivalParts("claude-host", 1, i18n.t.bind(i18n))).toEqual({ before: "Scríobh ", after: "" });
    } finally {
      await loadLocale("en");
    }
  });

  it("plays a chosen tone, otherwise the agent's stable tone, otherwise chime", () => {
    const mail = { thread_id: "ms_root", sender: "claude-host" };
    expect(mailArrivalTone({ ...mail, tone: "click" }, [agent])).toBe("click");
    expect(mailArrivalTone({ ...mail, tone: "nope" }, [agent])).toBe("bell");
    expect(mailArrivalTone(mail, [agent])).toBe("bell");
    expect(mailArrivalTone(mail, [{ ...agent, tone: undefined }])).toBe(toneNameForAgent(agent.id));
    expect(mailArrivalTone({ ...mail, sender: "someone-else" }, [agent])).toBe("chime");
    expect(mailArrivalTone(undefined, [agent])).toBe("chime");
    expect(mailArrivalTone(
      { id: "ms_compact", thread_id: "ms_compact", sender: "codex-omitted" },
      [],
      [{ id: "ms_compact", thread_id: "ms_compact", sender: "codex-omitted", sender_id: "ag_omitted" }],
    )).toBe(toneNameForAgent("ag_omitted"));
    expect(mailArrivalTone(
      { id: "ms_cross", thread_id: "ms_cross", sender: "foreign-agent" },
      [],
      [{ id: "ms_cross", thread_id: "ms_cross", sender: "foreign-agent" }],
    )).toBe("chime");
    expect(mailArrivalTone(
      { id: "ms_other", thread_id: "ms_other", sender: "codex-omitted" },
      [],
      [{ id: "ms_different", thread_id: "ms_different", sender: "codex-omitted", sender_id: "ag_omitted" }],
    )).toBe("chime");
  });

  it("chooses a visible message's tone from the sender and ignores the body", () => {
    const knock = { ...agent, tone: "knock" as const };
    const chosen = { sender: "claude-host", tone: "bell", body: "knock" };
    const bodyOnly = { sender: "claude-host", body: "bell" };
    const invalid = { sender: "claude-host", tone: "nope", body: "sparkle" };
    const foreign = { sender: "foreign-agent", body: "bell" };
    expect(recentMailTone(chosen, [knock])).toBe("bell");
    expect(recentMailTone(bodyOnly, [knock])).toBe("knock");
    expect(recentMailTone(invalid, [knock])).toBe("knock");
    expect(recentMailTone(foreign, [knock])).toBe("chime");
    expect(recentMailTone({ sender: "claude-host (retired)", sender_id: "ag_claude" }, [knock])).toBe(toneNameForAgent("ag_claude"));
    expect(recentMailTone({ sender: "foreign-agent", sender_id: "ag_foreign" }, [knock])).toBe(toneNameForAgent("ag_foreign"));
    expect(recentMailTone({ sender: "human" }, [knock])).toBe("chime");
    expect(toneSenderKey({ sender: "claude-host", sender_id: "ag_claude" })).toBe("ag_claude");
    expect(toneSenderKey({ sender: "claude-host", sender_id: "" })).toBe("claude-host");
    expect(toneSenderKey({ sender: "human" })).toBe("human");
  });
});
