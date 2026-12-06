import { describe, expect, it } from "vitest";

import { visibleAgentLabel } from "./agentLabel";

describe("visibleAgentLabel", () => {
  it("keeps plain-text agent labels, omits empty values, and never attaches a label to human", () => {
    expect(visibleAgentLabel("claude-host")).toBeUndefined();
    expect(visibleAgentLabel("claude-host", "")).toBeUndefined();
    expect(visibleAgentLabel("claude-host", "**Zebra**")).toBe("**Zebra**");
    expect(visibleAgentLabel("human", "Grace Hopper")).toBeUndefined();
  });
});
