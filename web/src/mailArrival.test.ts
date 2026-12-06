import { describe, expect, it } from "vitest";

import type { Agent } from "./api";
import i18n from "./i18n";
import { mailArrivalMessage, mailArrivalSender, mailArrivalTone } from "./mailArrival";
import { toneNameForAgent } from "./notificationSound";
import { sessionOverview } from "./test/server";

const agent: Agent = { ...sessionOverview.agents[0]!, tone: "bell" };

describe("mail arrival", () => {
  it("names the sender in plain text and falls back when the hub omitted the mail", () => {
    expect(mailArrivalSender(undefined)).toBe("");
    expect(mailArrivalSender({ thread_id: "ms_root", sender: "claude-host" })).toBe("claude-host");
    expect(mailArrivalSender({ thread_id: "ms_root", sender: "claude-host", label: "**Zebra**" })).toBe("claude-host · **Zebra**");
    expect(mailArrivalMessage("", 1, i18n.t.bind(i18n))).toBe("New mail arrived");
    expect(mailArrivalMessage("", 3, i18n.t.bind(i18n))).toBe("3 new messages");
    expect(mailArrivalMessage("claude-host · Zebra", 1, i18n.t.bind(i18n))).toBe("claude-host · Zebra wrote");
    expect(mailArrivalMessage("claude-host · Zebra", 3, i18n.t.bind(i18n))).toBe("claude-host · Zebra wrote, 3 new");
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
