export type ConsoleView = "messages" | "fleet" | "claims" | "votes" | "handoffs" | "diagnostics" | "compose" | "account" | "access";
export type MailScope = "mine" | "all";
export type SearchSort = "newest" | "relevance";

export interface MessageTarget {
  threadId: string;
  messageId?: string;
}

export interface MailFilters {
  repositoryId?: string;
  agent?: string;
  q?: string;
  sort?: "relevance";
  /** Only mail that names the reader. */
  toYou?: boolean;
  /** Only conversations with something unread. */
  unread?: boolean;
  includeInactive?: boolean;
}

/** The repository whose handoffs are shown, and the open one. An address never has a task's name. */
export interface HandoffTarget {
  repositoryId?: string;
  noteId?: string;
}

export interface ConsoleRoute {
  view: ConsoleView;
  mailScope: MailScope;
  messageTarget?: MessageTarget;
  filters?: MailFilters;
  handoff?: HandoffTarget;
}

export interface RoutePermissions {
  member: boolean;
  isOperator: boolean;
  canSend: boolean | null;
  /** Whether the account has the page of handoffs. */
  notes: boolean;
}

const routes = new Map<string, ConsoleRoute>([
  ["messages", { view: "messages", mailScope: "mine" }],
  ["activity", { view: "messages", mailScope: "all" }],
  ["fleet", { view: "fleet", mailScope: "mine" }],
  ["claims", { view: "claims", mailScope: "mine" }],
  ["votes", { view: "votes", mailScope: "mine" }],
  ["handoffs", { view: "handoffs", mailScope: "mine" }],
  ["diagnostics", { view: "diagnostics", mailScope: "mine" }],
  ["compose", { view: "compose", mailScope: "mine" }],
  ["account", { view: "account", mailScope: "mine" }],
  ["access", { view: "access", mailScope: "mine" }],
]);

export const fallbackRoute: ConsoleRoute = { view: "messages", mailScope: "mine" };

function serializeMailFilters(mailScope: MailScope, filters?: MailFilters): string {
  if (filters === undefined) {
    return "";
  }
  const params = new URLSearchParams();
  if (filters.repositoryId !== undefined && filters.repositoryId !== "") {
    params.set("repository_id", filters.repositoryId);
  }
  if (mailScope === "all" && filters.agent !== undefined && filters.agent !== "") {
    params.set("agent", filters.agent);
  }
  if (filters.q !== undefined && filters.q.trim() !== "") {
    params.set("q", filters.q);
    if (filters.sort === "relevance") {
      params.set("sort", "relevance");
    }
  }
  if (mailScope === "mine" && filters.toYou === true) {
    params.set("to_you", "1");
  }
  if (filters.unread === true) {
    params.set("unread", "1");
  }
  if (mailScope === "all" && filters.includeInactive === true) {
    params.set("inactive", "1");
  }
  return params.size === 0 ? "" : `?${params.toString()}`;
}

export function routeToHash(view: ConsoleView, mailScope: MailScope, filters?: MailFilters): string {
  const base = view === "messages" && mailScope === "all" ? "#/activity" : `#/${view}`;
  return view === "messages" ? `${base}${serializeMailFilters(mailScope, filters)}` : base;
}

export function messageTargetToHash(
  { threadId, messageId }: MessageTarget,
  mailScope: MailScope = "mine",
  filters?: MailFilters,
): string {
  const base = mailScope === "all" ? "#/activity" : "#/messages";
  const threadHash = `${base}/thread/${encodeURIComponent(threadId)}`;
  const targetHash = messageId === undefined ? threadHash : `${threadHash}/message/${encodeURIComponent(messageId)}`;
  return `${targetHash}${serializeMailFilters(mailScope, filters)}`;
}

export function handoffToHash({ repositoryId, noteId }: HandoffTarget): string {
  const params = new URLSearchParams({
    ...(repositoryId === undefined ? {} : { repository_id: repositoryId }),
    ...(noteId === undefined ? {} : { note_id: noteId }),
  });
  return params.size === 0 ? "#/handoffs" : `#/handoffs?${params.toString()}`;
}

export function canonicalRouteHash(route: ConsoleRoute): string {
  if (route.handoff !== undefined) {
    return handoffToHash(route.handoff);
  }
  if (route.messageTarget !== undefined) {
    return messageTargetToHash(route.messageTarget, route.mailScope, route.filters);
  }
  return routeToHash(route.view, route.mailScope, route.filters);
}

const messageRoute = /^(messages|activity)\/thread\/([^/]+)(?:\/message\/([^/]+))?$/;
const messageIdFormat = /^ms_[A-Za-z0-9_-]+$/;
const repositoryIdFormat = /^[A-Za-z0-9_-]+$/;
const noteIdFormat = /^nt_[A-Za-z0-9_-]+$/;
// Reject control characters in agent names copied from URLs.
// eslint-disable-next-line no-control-regex
const controlChars = /[\u0000-\u001F\u007F]/;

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

function parseMailFilters(queryPart: string, mailScope: MailScope, member: boolean): MailFilters | undefined {
  const params = new URLSearchParams(queryPart);
  const filters: MailFilters = {};
  const repositoryId = params.get("repository_id");
  if (repositoryId !== null && repositoryIdFormat.test(repositoryId)) {
    filters.repositoryId = repositoryId;
  }
  const q = params.get("q");
  if (q !== null && q.trim() !== "" && !q.includes("\u0000")) {
    filters.q = q;
    if (params.get("sort") === "relevance") {
      filters.sort = "relevance";
    }
  }
  if (mailScope === "mine" && params.get("to_you") === "1") {
    filters.toYou = true;
  }
  if (params.get("unread") === "1") {
    filters.unread = true;
  }
  if (mailScope === "all" && !member) {
    const agent = params.get("agent");
    if (agent !== null && agent.length > 0 && !controlChars.test(agent)) {
      filters.agent = agent;
    }
    if (params.get("inactive") === "1") {
      filters.includeInactive = true;
    }
  }
  return Object.keys(filters).length > 0 ? filters : undefined;
}

// The hub looks a handoff up inside its repository, so a note without one is dropped.
function parseHandoffTarget(queryPart: string): HandoffTarget {
  const params = new URLSearchParams(queryPart);
  const repositoryId = params.get("repository_id");
  if (repositoryId === null || !repositoryIdFormat.test(repositoryId)) {
    return {};
  }
  const noteId = params.get("note_id");
  return noteId !== null && noteIdFormat.test(noteId) ? { repositoryId, noteId } : { repositoryId };
}

function isRouteAuthorized(route: ConsoleRoute, permissions: RoutePermissions): boolean {
  switch (route.view) {
    case "diagnostics":
      return !permissions.member;
    case "access":
      return permissions.isOperator;
    case "compose":
      return permissions.canSend === true;
    case "handoffs":
      return permissions.notes;
    case "messages":
      return route.mailScope === "mine" || !permissions.member;
    default:
      return true;
  }
}

// The hub redirects with unpadded base64url JSON and a SHA-256 MAC (ADR 045).
// Allow at least a payload byte and the MAC, up to the hub's 32 KiB limit.
const connectHash = /^#\/connect\?request=([A-Za-z0-9_-]{44,32768})$/;

export function connectRequestFromHash(hash: string): string | null {
  return connectHash.exec(hash)?.[1] ?? null;
}

export type HashResolution =
  | { kind: "none" }
  | { kind: "pending"; route: ConsoleRoute }
  | { kind: "allowed"; route: ConsoleRoute }
  | { kind: "fallback"; route: ConsoleRoute };

export function resolveConsoleHash(hash: string, permissions: RoutePermissions): HashResolution {
  const rawKey = hash.replace(/^#\/?/, "");
  if (rawKey === "") {
    return { kind: "none" };
  }
  const queryIndex = rawKey.indexOf("?");
  const key = queryIndex === -1 ? rawKey : rawKey.slice(0, queryIndex);
  const queryPart = queryIndex === -1 ? "" : rawKey.slice(queryIndex + 1);
  const parsed = routes.get(key) ?? parseMessageRoute(key);
  if (parsed === undefined) {
    return { kind: "fallback", route: fallbackRoute };
  }
  if (parsed.view === "compose" && permissions.canSend === null) {
    return { kind: "pending", route: parsed };
  }
  if (!isRouteAuthorized(parsed, permissions)) {
    return { kind: "fallback", route: fallbackRoute };
  }
  if (parsed.view === "handoffs") {
    return { kind: "allowed", route: { ...parsed, handoff: parseHandoffTarget(queryPart) } };
  }
  const filters = parsed.view === "messages" && queryPart !== ""
    ? parseMailFilters(queryPart, parsed.mailScope, permissions.member)
    : undefined;
  const route: ConsoleRoute = filters === undefined ? parsed : { ...parsed, filters };
  return { kind: "allowed", route };
}
