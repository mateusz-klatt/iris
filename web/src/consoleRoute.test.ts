import { describe, expect, it } from "vitest";

import { fallbackRoute, messageTargetToHash, resolveConsoleHash, routeToHash } from "./consoleRoute";

const operator = { member: false, isOperator: true, canSend: true };
const memberPending = { member: true, isOperator: false, canSend: null };
const memberReadOnly = { member: true, isOperator: false, canSend: false };
const memberWritable = { member: true, isOperator: false, canSend: true };
const nonOperatorMember = { member: false, isOperator: false, canSend: true };

describe("consoleRoute", () => {
  it("formats canonical hashes for every view and mail scope", () => {
    expect(routeToHash("messages", "mine")).toBe("#/messages");
    expect(routeToHash("messages", "all")).toBe("#/activity");
    expect(routeToHash("fleet", "mine")).toBe("#/fleet");
    expect(routeToHash("claims", "mine")).toBe("#/claims");
    expect(routeToHash("diagnostics", "mine")).toBe("#/diagnostics");
    expect(routeToHash("compose", "mine")).toBe("#/compose");
    expect(routeToHash("account", "mine")).toBe("#/account");
    expect(routeToHash("access", "mine")).toBe("#/access");
  });

  it("treats empty hashes as absent so the initial-view latch decides", () => {
    expect(resolveConsoleHash("", operator)).toEqual({ kind: "none" });
    expect(resolveConsoleHash("#", operator)).toEqual({ kind: "none" });
    expect(resolveConsoleHash("#/", operator)).toEqual({ kind: "none" });
  });

  it("allows every route for an operator and falls back for unknown hashes", () => {
    expect(resolveConsoleHash("#/messages", operator)).toEqual({ kind: "allowed", route: { view: "messages", mailScope: "mine" } });
    expect(resolveConsoleHash("#/activity", operator)).toEqual({ kind: "allowed", route: { view: "messages", mailScope: "all" } });
    expect(resolveConsoleHash("#fleet", operator)).toEqual({ kind: "allowed", route: { view: "fleet", mailScope: "mine" } });
    expect(resolveConsoleHash("#/claims", operator)).toEqual({ kind: "allowed", route: { view: "claims", mailScope: "mine" } });
    expect(resolveConsoleHash("#/diagnostics", operator)).toEqual({ kind: "allowed", route: { view: "diagnostics", mailScope: "mine" } });
    expect(resolveConsoleHash("#/compose", operator)).toEqual({ kind: "allowed", route: { view: "compose", mailScope: "mine" } });
    expect(resolveConsoleHash("#/account", operator)).toEqual({ kind: "allowed", route: { view: "account", mailScope: "mine" } });
    expect(resolveConsoleHash("#/access", operator)).toEqual({ kind: "allowed", route: { view: "access", mailScope: "mine" } });

    expect(resolveConsoleHash("#/unknown", operator)).toEqual({ kind: "fallback", route: fallbackRoute });
    expect(resolveConsoleHash("#content", operator)).toEqual({ kind: "fallback", route: fallbackRoute });
    expect(resolveConsoleHash("#/threads/ms_root", operator)).toEqual({ kind: "fallback", route: fallbackRoute });
    expect(resolveConsoleHash("#toString", operator)).toEqual({ kind: "fallback", route: fallbackRoute });
  });

  it("restricts diagnostics, access, all activity, and unavailable compose safely", () => {
    expect(resolveConsoleHash("#/compose", memberPending)).toEqual({ kind: "pending", route: { view: "compose", mailScope: "mine" } });
    expect(resolveConsoleHash("#/fleet", memberPending)).toEqual({ kind: "allowed", route: { view: "fleet", mailScope: "mine" } });
    expect(resolveConsoleHash("#/diagnostics", memberPending)).toEqual({ kind: "fallback", route: fallbackRoute });
    expect(resolveConsoleHash("#/diagnostics", memberReadOnly)).toEqual({ kind: "fallback", route: fallbackRoute });
    expect(resolveConsoleHash("#/access", memberReadOnly)).toEqual({ kind: "fallback", route: fallbackRoute });
    expect(resolveConsoleHash("#/activity", memberReadOnly)).toEqual({ kind: "fallback", route: fallbackRoute });
    expect(resolveConsoleHash("#/compose", memberReadOnly)).toEqual({ kind: "fallback", route: fallbackRoute });
    expect(resolveConsoleHash("#/compose", memberWritable)).toEqual({ kind: "allowed", route: { view: "compose", mailScope: "mine" } });
    expect(resolveConsoleHash("#/access", nonOperatorMember)).toEqual({ kind: "fallback", route: fallbackRoute });
    expect(resolveConsoleHash("#/fleet", memberReadOnly)).toEqual({ kind: "allowed", route: { view: "fleet", mailScope: "mine" } });
  });

  it("round-trips shared thread and message links for operators and members", () => {
    const thread = { threadId: "ms_root" };
    const message = { threadId: "ms_root", messageId: "ms_reply" };
    for (const [target, hash] of [
      [thread, "#/messages/thread/ms_root"],
      [message, "#/messages/thread/ms_root/message/ms_reply"],
    ] as const) {
      expect(messageTargetToHash(target)).toBe(hash);
      for (const permissions of [operator, memberPending, memberReadOnly, memberWritable]) {
        expect(resolveConsoleHash(hash, permissions)).toEqual({
          kind: "allowed",
          route: { view: "messages", mailScope: "mine", messageTarget: target },
        });
      }
    }
  });

  it("retains the operator's activity scope for its history links", () => {
    const thread = { threadId: "ms_root" };
    const target = { threadId: "ms_root", messageId: "ms_reply" };
    const threadHash = "#/activity/thread/ms_root";
    const hash = "#/activity/thread/ms_root/message/ms_reply";
    expect(messageTargetToHash(thread, "all")).toBe(threadHash);
    expect(messageTargetToHash(target, "all")).toBe(hash);
    expect(resolveConsoleHash(threadHash, operator)).toEqual({
      kind: "allowed",
      route: { view: "messages", mailScope: "all", messageTarget: thread },
    });
    expect(resolveConsoleHash(hash, operator)).toEqual({
      kind: "allowed",
      route: { view: "messages", mailScope: "all", messageTarget: target },
    });
    expect(resolveConsoleHash(hash, memberReadOnly)).toEqual({ kind: "fallback", route: fallbackRoute });
    expect(messageTargetToHash(target)).toBe("#/messages/thread/ms_root/message/ms_reply");
  });

  it("decodes escaped identifier characters once without changing their spelling", () => {
    const hash = "#/messages/thread/%6Ds%5F000a/message/ms_%41-2";
    const target = { threadId: "ms_000a", messageId: "ms_A-2" };
    expect(resolveConsoleHash(hash, operator)).toEqual({
      kind: "allowed",
      route: { view: "messages", mailScope: "mine", messageTarget: target },
    });
    expect(messageTargetToHash(target)).toBe("#/messages/thread/ms_000a/message/ms_A-2");
  });

  it.each([
    "#/messages/thread",
    "#/messages/thread/",
    "#/messages/thread/root",
    "#/messages/thread/ms_",
    "#/messages/thread/ms_root/",
    "#/messages/thread/ms_root/message",
    "#/messages/thread/ms_root/message/",
    "#/messages/thread/ms_root/message/ms_reply/extra",
    "#/messages/thread/ms_root/message/ms_reply?repository_id=rp_other",
    "#/messages/thread/ms_%2E%2E",
    "#/messages/thread/ms_root/message/ms_re%2Fply",
    "#/messages/thread/ms_root/message/ms_re%5Cply",
    "#/messages/thread/ms_root/message/ms_re%252Fply",
    "#/messages/thread/ms_root/message/ms_reply%0A",
    "#/messages/thread/ms_root/message/ms_reply%00",
    "#/messages/thread/ms_%FF",
    "#/messages/thread/ms_root/message/ms_reply%",
  ])("falls back safely from malformed target %s", (hash) => {
    expect(resolveConsoleHash(hash, operator)).toEqual({ kind: "fallback", route: fallbackRoute });
  });
});
