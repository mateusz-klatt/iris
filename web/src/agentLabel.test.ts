import { describe, expect, it } from "vitest";

import { withAgentLabel } from "./agentLabel";

describe("withAgentLabel", () => {
  it("keeps the hub name when there is no label and never treats the label as markup", () => {
    expect(withAgentLabel("claude-host")).toBe("claude-host");
    expect(withAgentLabel("claude-host", "")).toBe("claude-host");
    expect(withAgentLabel("claude-host", "**Zebra**")).toBe("claude-host · **Zebra**");
  });
});
