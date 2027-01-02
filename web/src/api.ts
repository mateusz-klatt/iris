/** What the hub says about a request that it refused. */
export interface Refusal {
  code?: string;
  details?: { reason?: string; limit?: string; max?: number; earliest?: string; note_id?: string };
}

export class ApiError extends Error {
  /**
   * `field` is the part of the request the hub refused, when it names one. `refusal` is there only
   * for a request that asked for it.
   */
  constructor(readonly status: number, readonly field?: string, readonly refusal?: Refusal) {
    super(`Iris request failed with HTTP ${status}.`);
    this.name = "ApiError";
  }
}

export interface Repository {
  id: string;
  name: string;
  /** Full alias list on legacy or non-compact overviews; omitted when `?compact=1` is used (#778). */
  aliases?: string[];
  /** Count of repository aliases when `?compact=1` omits `aliases`. */
  alias_count?: number;
  /** First `remote:` (or else `local:`) alias with its prefix stripped, supplied in compact overview. */
  place?: string;
  /** `outside` is a host's context of sessions outside git, which names its host (ADR 034). */
  kind?: "repository" | "outside";
  host?: string;
  /** Current account capability, checked again by the store. */
  console_access?: "ro" | "rw";
  /**
   * claim.auto_scope for a project (ADR 037). Absent for a host's context of
   * sessions outside git, and for a hub that cannot report it.
   */
  claim_auto_scope?: string;
}

export interface Agent {
  id: string;
  name: string;
  client: string;
  host: string;
  repository_id: string;
  worktree: string;
  branch: string;
  state: string;
  last_seen: string | null;
  hook_seen?: string | null;
  watch_seen?: string | null;
  /** When this agent last sent a message. Absent when it has not or when loaded from `/v1/ui/agents`. */
  last_sent?: string | null;
  /** Unread delivery count from `/v1/ui/overview`; omitted by `/v1/ui/agents`. */
  unread?: number;
  /** Plain-text console label. Omitted when the agent has not set one. */
  label?: string;
  /** One of the console tone names. Omitted when the agent has not chosen one. */
  tone?: string;
}

export interface Claim {
  /** Omitted for console members, who cannot revoke claims. */
  fence?: number;
  repository_id: string;
  path: string;
  kind: string;
  holder: string;
  origin: string;
  expires_at: string | null;
  /** Canonical display path of the claim's own checkout. Empty means unknown. */
  worktree_path?: string;
  /** Branch observed for that checkout. Empty means unknown. */
  branch?: string;
  /** Holding Execution's host, shown when two claims share a display path. */
  host?: string;
  /** The holder's current console label. Omitted when empty or not visible. */
  holder_label?: string;
  /** `worktree` only for an opted-in automatic claim with a key. Otherwise `repository`. */
  effective_scope?: string;
}

/**
 * One new message the account can see. The hub never puts a subject or body
 * here. Label, tone and sender id are present only when the sender's repository
 * is visible to this account.
 */
export interface RecentMail {
  id: string;
  thread_id: string;
  sender: string;
  sender_id?: string;
  label?: string;
  tone?: string;
  /** Present when the message names the reader; read_at is null while it is unread. */
  to_you?: { read_at: string | null };
}

/**
 * The name of a thing that agents share in every project, such as a computer for heavy work (ADR 056).
 * It is free, or one session holds it until a time.
 */
export type Resource = { resource: string } & (
  | { fence?: undefined }
  | {
    fence: number;
    holder: string;
    /** The holder's current console label. Omitted when empty. */
    holder_label?: string;
    /** The holder's own project. */
    repository_id: string;
    host: string;
    expires_at: string;
    /** How many sessions wait for it. Omitted when none does. */
    waiting?: number;
  }
);

/** A console account that mail can name (ADR 046). */
export interface Person {
  id: string;
  username: string;
  display_name: string;
}

/** The newest unread message that names this account. */
export interface NewestToYou extends MessageAuthor {
  id: string;
  thread_id: string;
  repository_id: string;
  sender_account_id: string;
  sender_username: string;
}

/** The newest unread message sent to the shared address. Absent when there is none. */
export interface NewestMail {
  /** The message ID, which older hubs omit. */
  id?: string;
  thread_id: string;
  sender: string;
  /** Current console label. Omitted when empty or the envelope crosses repositories. */
  label?: string;
  /** Chosen tone. Omitted when empty or the envelope crosses repositories. */
  tone?: string;
}

export interface Overview {
  repositories: Repository[];
  agents: Agent[];
  /** Total visible non-human, non-retired agents when `?compact=1` is requested (#778). */
  agent_count?: number;
  /** Count of inactive zero-unread agents omitted from `agents` when `?compact=1` is requested. */
  hidden_agents?: number;
  claims: Claim[];
  /** Every known name, free or not. Absent for console members and on a hub up to v1.8.2. */
  resources?: Resource[];
  human_unread: number;
  /** Unread mail that names this account, apart from the shared address. Absent on a hub without it. */
  unread_to_you?: number;
  newest_to_you?: NewestToYou;
  newest_mail?: NewestMail;
  /** Newest visible messages, newest first. Absent on a hub that does not report them. */
  recent_mail?: RecentMail[];
  /**
   * How many messages have arrived that this account could see. What it rose by since the last overview
   * is how many of the first rows of `recent_mail` are new. Absent on a hub up to 1.1.
   */
  visible_mail?: number;
  /**
   * How many of the votes that this account may read are open. Absent on a hub up to 1.7.2, which has
   * neither the list of votes nor the filter for unread mail.
   */
  open_votes?: number;
}

export interface ThreadMatch extends MessageAuthor {
  message_id: string;
  sender: string;
  created_at: string;
  /** Plain, untrusted text excerpt from the best matching visible message. */
  snippet: string;
}

export interface ThreadSummary {
  id: string;
  subject: string;
  participants: string[];
  /** Current console labels for participants, keyed by the hub name in `participants`. */
  participant_labels?: Record<string, string>;
  count: number;
  last_at: string;
  unread: number;
  /** Who the thread's messages name. Only for a reader who could list them. */
  people?: Person[];
  /** How many of its messages name the reader. */
  to_you?: { count: number; unread: number };
  authors?: MessageAuthor[];
  /** The repository of its first message, if this account may read that one. */
  repository_id?: string;
  /** Who wrote the message that `last_at` dates. Absent on a hub up to 1.7.2. */
  last_message?: MessageAuthor & { sender: string; label?: string };
  match?: ThreadMatch;
}

export interface MessageAuthor {
  sender_account_id?: string;
  sender_username?: string;
  sender_display_name?: string;
  /** Frozen correspondence language of a person-written message. Absent when unset. */
  sender_correspondence_locale?: string;
  /** The assistant a person sent the message through, frozen when it was sent. */
  sender_connector?: string;
}

export interface ThreadsPage {
  threads: ThreadSummary[];
  /** Present when older threads follow: pass it as `before` for the next page. */
  next?: string;
}

export interface ThreadRecipient {
  name: string;
  /** Where mail to this agent goes. Absent for a person's mailbox and a retired one. */
  id?: string;
  state: string;
  /** Current console label. Omitted when empty or not visible to this account. */
  label?: string;
  /** Recipient holding the copy that stays when a mailbox handover settled this one. */
  duplicate_of?: string;
}

export interface ThreadMessage extends MessageAuthor {
  id: string;
  /** Parent message ID for a reply; empty or absent for a root message. */
  reply_to?: string;
  sender: string;
  /** Where a reply to the sender goes. Absent for a person's mailbox, a retired one and one not visible. */
  sender_id?: string;
  /** The sender agent's current console label. Omitted when empty or not visible. */
  sender_label?: string;
  /** The sender's repository. A thread can cross repositories (ADR 004). */
  repository_id?: string;
  recipients: ThreadRecipient[];
  /** Who the message names. Only for a reader who could list them. */
  people?: Person[];
  /** Present when the message names the reader; read_at is null while it is unread. */
  to_you?: { read_at: string | null };
  subject: string;
  body: string;
  created_at: string;
}

export interface ThreadDetail {
  id: string;
  /**
   * Visible message with the greatest Message rowid, in insertion order.
   * A hub from before this field omits it. The console then does not acknowledge.
   */
  high_water_message_id?: string;
  messages: ThreadMessage[];
  /** Present when the thread begins with a question that agents vote on. A hub without votes omits it. */
  vote?: ThreadVote;
}

/** A vote among agents (ADR 052). Options are numbered from 1. The hub counts and decides nothing. */
export interface ThreadVote {
  /** The message that asks the question. */
  vote_id: string;
  options: string[];
  closes_at: string;
  closed: boolean;
  voters: number;
  voted: number;
  /** The ballots for each option, in order. */
  counts: number[];
  /** The options with the most ballots, once the vote is closed. */
  leading?: number[];
  ballots: { voter: string; choice?: number }[];
  /** A voter is left out, because the reader can't read its repository. */
  partial?: boolean;
}

/** A vote in the list of votes, with what its thread would show around it. */
export interface ListedVote extends ThreadVote {
  thread_id: string;
  /** The question's subject, which can be empty. */
  subject: string;
  asked_at: string;
  /** Omitted when this account may not read the question's own repository. */
  repository_id?: string;
}

export interface VotesPage {
  votes: ListedVote[];
  /** Pass it as `before` for the next page. Empty on the last one. */
  next: string;
}

// slow: hooks run, but shell reconciliation often passes its budget, so changes go unclaimed.
export type DoctorStatus = "ok" | "not_configured" | "needs_human" | "silent" | "slow";

// The hub omits version, detail and last_hook_at when they are empty.
export interface DoctorClient {
  client: string;
  version?: string;
  status: DoctorStatus;
  detail?: string;
  last_hook_at?: string;
}

/**
 * One host's last doctor report (ADR 007). A doctor too old to name its host reports as "unknown".
 * Windows and WSL on one computer can share a host name, and then it has a report for each.
 */
export interface DoctorReport {
  host: string;
  /** The system that the report is about. Absent from a doctor up to v1.8.2. */
  platform?: "darwin" | "linux" | "windows";
  checked_at: string | null;
  /** When the hub last heard from any session on this host, live or ended. Absent without one, and from a hub up to v1.7.2. */
  last_seen?: string;
  clients: DoctorClient[];
}

/** A host with sessions, live or ended, whose doctor never reported. */
export type UnreportedHost = Pick<DoctorReport, "host" | "last_seen">;

/** Every host's last report, and apart from them the hosts that never sent one. */
export interface DoctorReports {
  hosts: DoctorReport[];
  /** Absent from a hub up to v1.7.2. */
  unreported?: UnreportedHost[];
}

export interface OutgoingMessage {
  key: string;
  to: string[];
  subject: string;
  body: string;
  reply_to: string;
  /** The repository the operator writes from; the message belongs to it (ADR 004). */
  repository_id?: string;
}

/** A message that names people, alone or beside agents. The repository is explicit. */
export interface OutgoingMail {
  key: string;
  repository_id: string;
  agents: string[];
  people: string[];
  subject: string;
  body: string;
  reply_to: string;
}

export interface ThreadQuery {
  repository_id?: string;
  agent?: string;
  q?: string;
  sort?: "newest" | "relevance";
  /** 1 keeps only the threads that hold mail to the reader. */
  to_you?: 1;
  /** 1 keeps only the threads with something unread. */
  unread?: 1;
  before?: string;
  limit?: number;
}

/** One recipient of the human's message whose delivery is in trouble. */
export interface DeliveryRecipient {
  name: string;
  /** The delivery's state: pending or inflight. An acked one is never listed. */
  state: string;
  /** unreachable: no active session. waiting: unacked message older than wait_s. */
  reason: "unreachable" | "waiting";
  /** The recipient's latest session state: active, lost, ended or none. */
  execution: string;
}

export interface DeliveryProblem extends MessageAuthor {
  id: string;
  thread_id: string;
  subject: string;
  created_at: string;
  recipients: DeliveryRecipient[];
}

/** The human's messages in delivery trouble, and the thresholds the hub judged them by. */
export interface DeliveryProblems {
  messages: DeliveryProblem[];
  /** More qualifying messages exist beyond the newest messages returned. */
  more: boolean;
  window_s: number;
  wait_s: number;
}

export interface WatchFrame {
  cursor: number;
  kind: string;
}

export type WatchStatus = "connecting" | "live" | "reconnecting" | "unauthorized";

// CSRF is a synchronizer token held only for the current page, never a credential in storage.
let consoleCsrf = "";
export function setConsoleCsrf(token: string): void {
  consoleCsrf = token;
}

function requireConsoleSession(token: string): void {
  if (token !== consoleCsrf) {
    const failure = new Error("Iris session changed");
    failure.name = "AbortError";
    throw failure;
  }
}

async function refusalOf(response: Response): Promise<Refusal | undefined> {
  try {
    return (await response.json() as { error?: Refusal }).error;
  } catch {
    return undefined;
  }
}

async function request(
  path: string,
  init: RequestInit = {},
  explained = false,
): Promise<Response> {
  const requestCsrf = consoleCsrf;
  const response = await fetch(new URL(path, window.location.origin), {
    ...init,
    cache: "no-store",
    credentials: "same-origin",
    headers: {
      Accept: "application/json",
      ...(requestCsrf !== "" ? { "X-Iris-CSRF": requestCsrf } : {}),
      ...init.headers,
    },
  });
  if (!response.ok) {
    if (response.status === 401 && requestCsrf !== "" && requestCsrf === consoleCsrf) {
      window.dispatchEvent(new Event("iris:unauthorized"));
    }
    throw new ApiError(response.status, undefined, explained ? await refusalOf(response) : undefined);
  }
  requireConsoleSession(requestCsrf);
  return response;
}

async function getJson<T>(path: string, signal?: AbortSignal): Promise<T> {
  const token = consoleCsrf;
  const response = await request(path, { method: "GET", signal });
  const value = await response.json() as T;
  requireConsoleSession(token);
  return value;
}

async function postJson(path: string, body: unknown, signal?: AbortSignal): Promise<void> {
  await request(path, {
    method: "POST",
    signal,
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

/**
 * Posts and returns the hub's answer: for reads of what may not be in an address, and for changes
 * that answer. An error says why the hub refused.
 */
export async function readByPost<T>(path: string, body: unknown, signal?: AbortSignal): Promise<T> {
  const token = consoleCsrf;
  const response = await request(path, {
    method: "POST",
    signal,
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  }, true);
  const value = await response.json() as T;
  requireConsoleSession(token);
  return value;
}

export interface OverviewOptions {
  compact?: boolean;
  signal?: AbortSignal;
}

export interface AgentQuery {
  /** Only these agents: up to 100 IDs with commas between them. A hub up to 1.8.1 ignores it. */
  id?: string;
  repository_id?: string;
  name?: string;
  name_prefix?: string;
  state?: "live" | "inactive" | "lost" | "ended" | "offline";
  before?: string;
  limit?: number;
}

export interface AgentsPage {
  as_of: string;
  agents: Agent[];
  /** Present when another page follows: pass as `before` to fetch the next page. */
  next?: string;
}

export function getOverview(options?: OverviewOptions): Promise<Overview> {
  const path = options?.compact ? "/v1/ui/overview?compact=1" : "/v1/ui/overview";
  return getJson(path, options?.signal);
}

export function listAgents(query: AgentQuery = {}, signal?: AbortSignal): Promise<AgentsPage> {
  return getJson(`/v1/ui/agents${querySuffix(query)}`, signal);
}

export async function getRepositoryAliases(repositoryId: string, signal?: AbortSignal): Promise<string[]> {
  const result = await getJson<{ repository_id: string; aliases: string[] }>(
    `/v1/ui/repositories/${encodeURIComponent(repositoryId)}/aliases`,
    signal,
  );
  return result.aliases;
}

export async function getDoctor(signal?: AbortSignal): Promise<DoctorReports | null> {
  try {
    return await getJson<DoctorReports>("/v1/ui/doctor", signal);
  } catch (error) {
    if (error instanceof ApiError && error.status === 404) {
      return null;
    }
    throw error;
  }
}

function querySuffix(query: object): string {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(query)) {
    if (value !== undefined && value !== "") {
      params.set(key, String(value));
    }
  }
  return params.size === 0 ? "" : `?${params.toString()}`;
}

export function listThreads(query: ThreadQuery, signal?: AbortSignal): Promise<ThreadsPage> {
  return getJson(`/v1/ui/threads${querySuffix(query)}`, signal);
}

/** The votes among agents that this account may read: the open ones first, then the newest first. */
export function listVotes(query: { before?: string }, signal?: AbortSignal): Promise<VotesPage> {
  return getJson(`/v1/ui/votes${querySuffix(query)}`, signal);
}

/** The human's mail in delivery trouble, sent from repositoryId's view or anywhere on the hub. */
export function getDeliveryProblems(repositoryId = "", signal?: AbortSignal): Promise<DeliveryProblems> {
  const suffix = repositoryId === "" ? "" : `?repository_id=${encodeURIComponent(repositoryId)}`;
  return getJson(`/v1/ui/deliveries${suffix}`, signal);
}

/** A thread as seen from repositoryId, or from the whole hub when it is empty. */
export function getThread(id: string, repositoryId = "", signal?: AbortSignal): Promise<ThreadDetail> {
  const suffix = repositoryId === "" ? "" : `?repository_id=${encodeURIComponent(repositoryId)}`;
  return getJson(`/v1/ui/threads/${encodeURIComponent(id)}${suffix}`, signal);
}

/**
 * Acknowledges operator mail among the messages shown, through lastMessageId, the snapshot's
 * insertion-order high water, and returns how many deliveries it marked. A hub from before
 * message_ids ignores them and marks everything up to that message.
 * The id is a path segment. v0.1.13 only acknowledges `POST .../read` and ignores a body watermark,
 * so that hub rejects this route. An empty id is not sent.
 */
export async function readThread(id: string, repositoryId: string, lastMessageId: string, messageIds: string[]): Promise<number> {
  if (lastMessageId === "") {
    throw new ApiError(400);
  }
  return readShown(
    `/v1/ui/threads/${encodeURIComponent(id)}/read/${encodeURIComponent(lastMessageId)}`,
    { repository_id: repositoryId, last_message_id: lastMessageId },
    messageIds,
  );
}

/** Marks read the reader's own mail among the messages shown, and returns how many it marked. */
export async function readToYou(id: string, repositoryId: string, messageIds: string[]): Promise<number> {
  return readShown(`/v1/ui/threads/${encodeURIComponent(id)}/read-to-you`, { repository_id: repositoryId }, messageIds);
}

// The most messages one read request may name.
const readMessages = 100;

async function readShown(path: string, body: Record<string, string>, messageIds: string[]): Promise<number> {
  const token = consoleCsrf;
  let read = 0;
  for (let start = 0; start < messageIds.length; start += readMessages) {
    const response = await request(path, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ ...body, message_ids: messageIds.slice(start, start + readMessages) }),
    });
    read += ((await response.json()) as { read: number }).read;
    requireConsoleSession(token);
  }
  return read;
}

/** Everyone who can be named on mail from a repository, by username. */
export async function listPeople(repositoryId: string, signal?: AbortSignal): Promise<Person[]> {
  const people: Person[] = [];
  let before: string | undefined;
  do {
    const query = new URLSearchParams({ repository_id: repositoryId, limit: "100", ...(before === undefined ? {} : { before }) });
    const page = await getJson<{ people: Person[]; next?: string }>(`/v1/ui/people?${query.toString()}`, signal);
    people.push(...page.people);
    before = page.next;
  } while (before !== undefined);
  return people;
}

export function sendMail(mail: OutgoingMail): Promise<void> {
  return postJson("/v1/ui/mail", mail);
}

export function sendMessage(message: OutgoingMessage, signal?: AbortSignal): Promise<void> {
  return postJson("/v1/ui/messages", message, signal);
}

export function setAgentPresence(agentId: string, label: string, tone: string, signal?: AbortSignal): Promise<void> {
  return postJson(`/v1/ui/agents/${encodeURIComponent(agentId)}/presence`, { label, tone }, signal);
}

export function revokeClaim(fence: number, signal?: AbortSignal): Promise<void> {
  return postJson(`/v1/ui/claims/${fence}/revoke`, {}, signal);
}

/** Removes the name of a shared resource. The hub answers `conflict` while a session holds it. */
export function removeResource(resource: string, signal?: AbortSignal): Promise<void> {
  return postJson("/v1/ui/resources/remove", { resource }, signal);
}

// A socket that closes is opened again after a delay that starts at a second and doubles up to
// thirty, and a socket that opens resets it. Each delay is half its step plus a random share of
// the other half, so consoles that lost the hub together do not return together.
const firstWatchDelay = 1000;
const lastWatchDelay = 30_000;

export interface WatchOptions {
  /**
   * Asks over HTTP whether the session still holds. A browser never sees why a WebSocket
   * handshake failed, so a 401 there looks like any other closed socket.
   */
  check?: () => Promise<unknown>;
  random?: () => number;
}

function defaultWatchCheck(): Promise<Overview> {
  return getOverview({ compact: true });
}

export function watchUi(
  onFrame: (frame: WatchFrame) => void,
  onStatus?: (status: WatchStatus) => void,
  { check = defaultWatchCheck, random = Math.random }: WatchOptions = {},
): () => void {
  let closed = false;
  let socket: WebSocket | null = null;
  let timer = 0;
  let failures = 0;
  let waitVisible = false;

  const revalidate = () => {
    if (document.visibilityState === "hidden") {
      waitVisible = true;
      return;
    }
    // Every close revalidates authority before reconnecting. The browser cannot
    // distinguish refusal from a network failure by the socket alone.
    check().then(
      () => {
        if (!closed) {
          retry();
        }
      },
      (error: unknown) => {
        if (closed) {
          return;
        }
        if (error instanceof ApiError && error.status === 401) {
          closed = true;
          document.removeEventListener("visibilitychange", onVisibilityChange);
          onStatus?.("unauthorized");
          return;
        }
        retry();
      },
    );
  };

  const retry = () => {
    const step = Math.min(lastWatchDelay, firstWatchDelay * 2 ** failures);
    failures++;
    timer = window.setTimeout(() => {
      timer = 0;
      if (document.visibilityState === "hidden") {
        waitVisible = true;
        return;
      }
      open(true);
    }, step / 2 + random() * (step / 2));
  };

  const onVisibilityChange = () => {
    if (waitVisible) {
      waitVisible = false;
      revalidate();
    }
  };

  const open = (reconnect: boolean) => {
    onStatus?.(reconnect ? "reconnecting" : "connecting");
    // Only the page's own scheme and host: its path and query take no part in the address.
    const scheme = window.location.protocol === "https:" ? "wss" : "ws";
    socket = new WebSocket(`${scheme}://${window.location.host}/v1/ui/watch`);
    socket.onopen = () => {
      failures = 0;
      onStatus?.("live");
    };
    socket.onmessage = (event) => {
      if (typeof event.data !== "string") {
        return;
      }
      try {
        const frame = JSON.parse(event.data) as WatchFrame;
        if (typeof frame.kind === "string") {
          onFrame(frame);
        }
      } catch {
        // A frame that is not JSON carries nothing the UI can refresh from.
      }
    };
    socket.onclose = () => {
      if (closed) {
        return;
      }
      revalidate();
    };
  };

  document.addEventListener("visibilitychange", onVisibilityChange);
  // Initial watch opens even in a background tab so live updates are ready on switch, while
  // reconnect /session checks and backoff retries wait until the tab is visible.
  open(false);
  return () => {
    closed = true;
    window.clearTimeout(timer);
    document.removeEventListener("visibilitychange", onVisibilityChange);
    socket?.close();
  };
}
