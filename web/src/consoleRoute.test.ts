import { describe, expect, it } from "vitest";

import { canonicalRouteHash, connectRequestFromHash, fallbackRoute, messageTargetToHash, resolveConsoleHash, routeToHash } from "./consoleRoute";

const operator = { member: false, isOperator: true, canSend: true, notes: true };
const memberPending = { member: true, isOperator: false, canSend: null, notes: true };
const memberReadOnly = { member: true, isOperator: false, canSend: false, notes: true };
const memberWritable = { member: true, isOperator: false, canSend: true, notes: false };
const nonOperatorMember = { member: false, isOperator: false, canSend: true, notes: false };

describe("consoleRoute", () => {
  it("formats canonical hashes for every view and mail scope", () => {
    expect(routeToHash("messages", "mine")).toBe("#/messages");
    expect(routeToHash("messages", "all")).toBe("#/activity");
    expect(routeToHash("fleet", "mine")).toBe("#/fleet");
    expect(routeToHash("claims", "mine")).toBe("#/claims");
    expect(routeToHash("votes", "mine")).toBe("#/votes");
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
    expect(resolveConsoleHash("#/votes", operator)).toEqual({ kind: "allowed", route: { view: "votes", mailScope: "mine" } });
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
    expect(resolveConsoleHash("#/votes", memberReadOnly)).toEqual({ kind: "allowed", route: { view: "votes", mailScope: "mine" } });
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

  it("serializes, parses, and canonicalizes mailbox filters while dropping forbidden member params", () => {
    const activityFilters = { repositoryId: "rp_iris", agent: "claude-host", q: "release check", sort: "relevance" as const, includeInactive: true };
    const activityHash = routeToHash("messages", "all", activityFilters);
    expect(activityHash).toBe("#/activity?repository_id=rp_iris&agent=claude-host&q=release+check&sort=relevance&inactive=1");
    expect(resolveConsoleHash(activityHash, operator)).toEqual({
      kind: "allowed",
      route: { view: "messages", mailScope: "all", filters: activityFilters },
    });

    const threadWithFilters = messageTargetToHash({ threadId: "ms_root", messageId: "ms_reply" }, "all", activityFilters);
    expect(threadWithFilters).toBe("#/activity/thread/ms_root/message/ms_reply?repository_id=rp_iris&agent=claude-host&q=release+check&sort=relevance&inactive=1");
    expect(canonicalRouteHash({ view: "messages", mailScope: "all", messageTarget: { threadId: "ms_root" }, filters: activityFilters }))
      .toBe("#/activity/thread/ms_root?repository_id=rp_iris&agent=claude-host&q=release+check&sort=relevance&inactive=1");

    // In My messages or for a member, agent and inactive are dropped while repository_id, q, and sort stay.
    expect(routeToHash("messages", "mine", activityFilters)).toBe("#/messages?repository_id=rp_iris&q=release+check&sort=relevance");
    expect(resolveConsoleHash("#/messages?repository_id=rp_iris&agent=claude-host&q=release&sort=newest&inactive=1&extra=ignored", memberReadOnly)).toEqual({
      kind: "allowed",
      route: { view: "messages", mailScope: "mine", filters: { repositoryId: "rp_iris", q: "release" } },
    });

    // Everyone can keep to what is unread, together with the other filters and with an open thread.
    const unread = { toYou: true, unread: true };
    expect(routeToHash("messages", "mine", unread)).toBe("#/messages?to_you=1&unread=1");
    expect(resolveConsoleHash("#/messages?to_you=1&unread=1", memberReadOnly)).toEqual({ kind: "allowed", route: { view: "messages", mailScope: "mine", filters: unread } });
    expect(messageTargetToHash({ threadId: "ms_root" }, "all", { unread: true })).toBe("#/activity/thread/ms_root?unread=1");
    expect(resolveConsoleHash("#/activity?unread=1", operator)).toEqual({ kind: "allowed", route: { view: "messages", mailScope: "all", filters: { unread: true } } });
    expect(resolveConsoleHash("#/activity?unread=yes", operator)).toEqual({ kind: "allowed", route: { view: "messages", mailScope: "all" } });

    // Orphan sort without q, invalid sort, invalid repository IDs, whitespace-only queries, NULs, and control-char agent names are dropped.
    expect(resolveConsoleHash("#/activity?repository_id=bad/id&agent=a%00b&q=%20%20&sort=relevance&inactive=0&unknown=1", operator)).toEqual({
      kind: "allowed",
      route: { view: "messages", mailScope: "all" },
    });
    expect(resolveConsoleHash("#/messages?sort=relevance", operator)).toEqual({
      kind: "allowed",
      route: { view: "messages", mailScope: "mine" },
    });
    expect(resolveConsoleHash("#/fleet?repository_id=rp_iris", operator)).toEqual({
      kind: "allowed",
      route: { view: "fleet", mailScope: "mine" },
    });
    expect(routeToHash("fleet", "mine", activityFilters)).toBe("#/fleet");
    expect(canonicalRouteHash({ view: "fleet", mailScope: "mine" })).toBe("#/fleet");
  });

  it("keeps the repository and the open handoff in the address, for everyone on a hub with handoffs", () => {
    for (const [handoff, hash] of [
      [{}, "#/handoffs"],
      [{ repositoryId: "rp_iris" }, "#/handoffs?repository_id=rp_iris"],
      [{ repositoryId: "rp_iris", noteId: "nt_1" }, "#/handoffs?repository_id=rp_iris&note_id=nt_1"],
    ] as const) {
      const route = { view: "handoffs", mailScope: "mine", handoff } as const;
      expect(canonicalRouteHash(route)).toBe(hash);
      expect(resolveConsoleHash(hash, operator)).toEqual({ kind: "allowed", route });
      expect(resolveConsoleHash(hash, memberReadOnly)).toEqual({ kind: "allowed", route });
      expect(resolveConsoleHash(hash, memberWritable)).toEqual({ kind: "fallback", route: fallbackRoute });
    }
  });

  it.each([
    ["#/handoffs?note_id=nt_1", {}],
    ["#/handoffs?repository_id=bad/id&note_id=nt_1", {}],
    ["#/handoffs?repository_id=rp_iris&note_id=issue-42", { repositoryId: "rp_iris" }],
    ["#/handoffs?repository_id=rp_iris&task=issue-42", { repositoryId: "rp_iris" }],
  ])("drops from %s what does not name a handoff", (hash, handoff) => {
    expect(resolveConsoleHash(hash, operator)).toEqual({ kind: "allowed", route: { view: "handoffs", mailScope: "mine", handoff } });
  });

  it("accepts bounded base64url signed requests in connect links", () => {
    const request = "Ab_-".repeat(116);
    const largest = "a".repeat(32_768);
    expect(connectRequestFromHash(`#/connect?request=${request}`)).toBe(request);
    expect(connectRequestFromHash(`#/connect?request=${largest}`)).toBe(largest);
    expect(connectRequestFromHash(`#/connect?request=${largest}a`)).toBeNull();
    for (const hash of ["", "#/connect", `#/connect?request=${request.slice(0, 43)}`,
      `#/connect?request=${request}&x=1`, `#/connect?request=${request.slice(1)}=`, `#/fleet?request=${request}`]) {
      expect(connectRequestFromHash(hash), hash).toBeNull();
    }
  });
});
