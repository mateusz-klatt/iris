export type ConsoleView = "messages" | "fleet" | "claims" | "diagnostics" | "compose" | "account" | "access";
export type MailScope = "mine" | "all";

export interface MessageTarget {
  threadId: string;
  messageId?: string;
}

export interface ConsoleRoute {
  view: ConsoleView;
  mailScope: MailScope;
  messageTarget?: MessageTarget;
}

export interface RoutePermissions {
  member: boolean;
  isOperator: boolean;
  canSend: boolean | null;
}

const routes = new Map<string, ConsoleRoute>([
  ["messages", { view: "messages", mailScope: "mine" }],
  ["activity", { view: "messages", mailScope: "all" }],
  ["fleet", { view: "fleet", mailScope: "mine" }],
  ["claims", { view: "claims", mailScope: "mine" }],
  ["diagnostics", { view: "diagnostics", mailScope: "mine" }],
  ["compose", { view: "compose", mailScope: "mine" }],
  ["account", { view: "account", mailScope: "mine" }],
  ["access", { view: "access", mailScope: "mine" }],
]);

export const fallbackRoute: ConsoleRoute = { view: "messages", mailScope: "mine" };

export function routeToHash(view: ConsoleView, mailScope: MailScope): string {
  return view === "messages" && mailScope === "all" ? "#/activity" : `#/${view}`;
}

export function messageTargetToHash({ threadId, messageId }: MessageTarget, mailScope: MailScope = "mine"): string {
  const threadHash = `${routeToHash("messages", mailScope)}/thread/${encodeURIComponent(threadId)}`;
  return messageId === undefined ? threadHash : `${threadHash}/message/${encodeURIComponent(messageId)}`;
}

const messageRoute = /^(messages|activity)\/thread\/([^/]+)(?:\/message\/([^/]+))?$/;
const messageIdFormat = /^ms_[A-Za-z0-9_-]+$/;

function parseMessageRoute(path: string): ConsoleRoute | undefined {
  const [, section, threadSegment, messageSegment] = messageRoute.exec(path) ?? [];
  if (threadSegment === undefined) {
    return undefined;
  }
  try {
    const threadId = decodeURIComponent(threadSegment);
    const messageId = messageSegment === undefined ? undefined : decodeURIComponent(messageSegment);
    if (!messageIdFormat.test(threadId) || (messageId !== undefined && !messageIdFormat.test(messageId))) {
      return undefined;
    }
    return {
      view: "messages",
      mailScope: section === "activity" ? "all" : "mine",
      messageTarget: messageId === undefined ? { threadId } : { threadId, messageId },
    };
  } catch {
    return undefined;
  }
}

function isRouteAuthorized(route: ConsoleRoute, permissions: RoutePermissions): boolean {
  switch (route.view) {
    case "diagnostics":
      return !permissions.member;
    case "access":
      return permissions.isOperator;
    case "compose":
      return permissions.canSend === true;
    case "messages":
      return route.mailScope === "mine" || !permissions.member;
    default:
      return true;
  }
}

export type HashResolution =
  | { kind: "none" }
  | { kind: "pending"; route: ConsoleRoute }
  | { kind: "allowed"; route: ConsoleRoute }
  | { kind: "fallback"; route: ConsoleRoute };

export function resolveConsoleHash(hash: string, permissions: RoutePermissions): HashResolution {
  const key = hash.replace(/^#\/?/, "");
  if (key === "") {
    return { kind: "none" };
  }
  const route = routes.get(key) ?? parseMessageRoute(key);
  if (route === undefined) {
    return { kind: "fallback", route: fallbackRoute };
  }
  if (route.view === "compose" && permissions.canSend === null) {
    return { kind: "pending", route };
  }
  if (!isRouteAuthorized(route, permissions)) {
    return { kind: "fallback", route: fallbackRoute };
  }
  return { kind: "allowed", route };
}
