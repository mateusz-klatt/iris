import { describe, expect, it } from "vitest";

import type { Agent } from "./api";
import i18n, { loadLocale } from "./i18n";
import { mailArrivalParts, mailArrivalTone } from "./mailArrival";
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
  });
});
