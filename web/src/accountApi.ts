import { ApiError, setConsoleCsrf } from "./api";

export interface ConsoleAccount {
  id: string;
  username: string;
  role: string;
  disabled: boolean;
  display_name: string;
  ui_locale: string;
  correspondence_locale: string;
  edit_revision: number;
  auth_version?: number;
}

export interface AccountSession {
  account: ConsoleAccount;
  csrf: string;
  created_ms: number;
  expires_ms: number;
  /** Whether the hub serves remote MCP connectors (iris serve --connectors). Absent on older hubs. */
  connectors?: boolean;
  /** Whether people can add their own assistants (iris serve --connector-self-register). Absent on older hubs. */
  connector_self_register?: boolean;
  /** The server URL to enter in an assistant. Present when the hub serves connectors. */
  connector_mcp_url?: string;
  /** Whether people can add their own computers (iris serve --host-self-register). Absent on older hubs. */
  host_self_register?: boolean;
  /** Whether the hub serves handoffs and people's own notes (iris serve --notes). Absent on older hubs. */
  notes?: boolean;
}

export class ConsoleClosedError extends ApiError {
  constructor() {
    super(401);
    this.name = "ConsoleClosedError";
  }
}

export interface ConsoleGrant {
  repository_id: string;
  mode: "ro" | "rw";
}

export interface ConsoleAccessAccount extends ConsoleAccount {
  grants: ConsoleGrant[];
}

export interface ConsoleAccessEdit {
  edit_revision: number;
  role: string;
  disabled: boolean;
  grants: ConsoleGrant[];
}

let csrf = "";
let sessionGeneration = 0;

function requireSessionGeneration(generation: number): void {
  if (generation !== sessionGeneration) {
    const failure = new Error("Iris session changed");
    failure.name = "AbortError";
    throw failure;
  }
}

export function validNewPassword(password: string): boolean {
  return Array.from(password).length >= 15 && new TextEncoder().encode(password).byteLength <= 1024;
}

export function clearAccountSession(): void {
  sessionGeneration++;
  csrf = "";
  setConsoleCsrf("");
}

async function refusedField(response: Response): Promise<string | undefined> {
  try {
    const refusal = await response.json() as { error?: { details?: { field?: string } } };
    return refusal.error?.details?.field;
  } catch {
    return undefined;
  }
}

async function request(path: string, method: string, body?: unknown, token = csrf, signal?: AbortSignal): Promise<Response> {
  const response = await fetch(new URL(path, window.location.origin), {
    method,
    cache: "no-store",
    credentials: "same-origin",
    signal,
    headers: method === "GET"
      ? { Accept: "application/json", ...(token !== "" ? { "X-Iris-CSRF": token } : {}) }
      : { Accept: "application/json", "Content-Type": "application/json", "X-Iris-CSRF": token },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (response.status === 401 && response.headers.get("X-Iris-Console-Mode") === "closed") {
    throw new ConsoleClosedError();
  }
  if (!response.ok) {
    throw new ApiError(response.status, response.status === 400 ? await refusedField(response) : undefined);
  }
  return response;
}

export async function getSession(signal?: AbortSignal, expected?: AccountSession): Promise<AccountSession> {
  const generation = sessionGeneration;
  const session = await (await request("/v1/ui/session", "GET", undefined, expected?.csrf ?? "", signal)).json() as AccountSession;
  signal?.throwIfAborted();
  requireSessionGeneration(generation);
  if (expected !== undefined && (session.account.id !== expected.account.id || session.account.auth_version !== expected.account.auth_version || session.csrf !== expected.csrf)) {
    throw new ApiError(401);
  }
  csrf = session.csrf;
  setConsoleCsrf(csrf);
  return session;
}

export async function login(username: string, password: string): Promise<AccountSession> {
  const generation = sessionGeneration;
  // Each attempt consumes its own single-use browser challenge, including failures.
  const challenge = await (await request("/v1/ui/login", "GET")).json() as { csrf: string };
  requireSessionGeneration(generation);
  await request("/v1/ui/login", "POST", { username, password }, challenge.csrf);
  requireSessionGeneration(generation);
  return getSession();
}

export async function logout(): Promise<void> {
  const generation = sessionGeneration;
  await request("/v1/ui/logout", "POST", {});
  requireSessionGeneration(generation);
  clearAccountSession();
}

export async function updateProfile(account: ConsoleAccount, displayName: string, uiLocale: string, correspondenceLocale: string): Promise<ConsoleAccount> {
  const result = await (await request("/v1/ui/profile", "PATCH", {
    edit_revision: account.edit_revision,
    display_name: displayName,
    ui_locale: uiLocale,
    correspondence_locale: correspondenceLocale,
  })).json() as { account: ConsoleAccount };
  return result.account;
}

export async function changePassword(currentPassword: string, newPassword: string): Promise<void> {
  const generation = sessionGeneration;
  await request("/v1/ui/password", "POST", { current_password: currentPassword, new_password: newPassword });
  requireSessionGeneration(generation);
  clearAccountSession();
}

async function accessJson<T>(path: string, method: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const generation = sessionGeneration;
  const value = await (await request(path, method, body, csrf, signal)).json() as T;
  signal?.throwIfAborted();
  requireSessionGeneration(generation);
  return value;
}

export async function listAccounts(signal?: AbortSignal): Promise<ConsoleAccessAccount[]> {
  const result = await accessJson<{ accounts: ConsoleAccessAccount[] }>("/v1/ui/accounts", "GET", undefined, signal);
  return result.accounts;
}

/** A pending connector request, as the consent page shows it (ADR 045). */
export interface ConnectorConsent {
  client_name: string;
  scopes: string[];
  expires_ms: number;
  redirect_uri: string;
}

export function getConnectorRequest(request: string, signal?: AbortSignal): Promise<ConnectorConsent> {
  return accessJson<ConnectorConsent>("/v1/ui/connector/request", "POST", { request }, signal);
}

/** The person's optional permission ticks on the connector consent page (ADR 045, ADR 053, ADR 057). */
export interface ConnectorDecision {
  allowSend: boolean;
  allowPeople?: boolean;
  allowMarkRead?: boolean;
  allowOperate?: boolean;
  allowAccess?: boolean;
  allowHandoffsRead?: boolean;
  allowHandoffsUpdate?: boolean;
}

/** Records the person's answer and returns the assistant's callback URL to navigate to. */
export async function decideConnectorRequest(request: string, approve: boolean, decision: ConnectorDecision): Promise<string> {
  const body = approve
    ? {
        request,
        allow_send: decision.allowSend,
        // Hubs from before ADR 046, ADR 053 and ADR 057 refuse fields they do not know.
        ...(decision.allowPeople ? { allow_people: true } : {}),
        ...(decision.allowMarkRead ? { allow_mark_read: true } : {}),
        ...(decision.allowOperate ? { allow_operate: true } : {}),
        ...(decision.allowAccess ? { allow_access: true } : {}),
        ...(decision.allowHandoffsRead ? { allow_handoffs_read: true } : {}),
        ...(decision.allowHandoffsUpdate ? { allow_handoffs_update: true } : {}),
      }
    : { request };
  const result = await accessJson<{ redirect_to: string }>(`/v1/ui/connector/${approve ? "approve" : "deny"}`, "POST", body);
  return result.redirect_to;
}

/** One of the person's own connector approvals that can still act (docs/api.md). */
export interface ConnectedAssistant {
  id: string;
  client_id: string;
  client_name: string;
  scopes: string[];
  resource: string;
  created_ms: number;
}

export async function listAssistants(signal?: AbortSignal): Promise<ConnectedAssistant[]> {
  const result = await accessJson<{ grants: ConnectedAssistant[] }>("/v1/ui/connector/grants", "GET", undefined, signal);
  return result.grants;
}

export async function revokeAssistant(id: string): Promise<void> {
  await accessJson<Record<string, never>>("/v1/ui/connector/revoke", "POST", { id });
}

/** A connector client that the person added for one of their assistants (ADR 050). */
export interface OwnAssistant {
  client_id: string;
  name: string;
  auth_method: string;
  redirect_uris: string[];
  created_ms: number;
  /** How many of its connections can still act. */
  grants: number;
}

/** Lists what the person added, oldest first, even on a hub that takes no new ones. */
export async function listOwnAssistants(signal?: AbortSignal): Promise<OwnAssistant[]> {
  const result = await accessJson<{ clients: OwnAssistant[] }>("/v1/ui/connector/clients", "GET", undefined, signal);
  return result.clients;
}

export interface OwnAssistantInput {
  name: string;
  redirect_uri: string;
  auth_method: string;
  current_password: string;
}

/** Adds an assistant. No other answer of the hub ever holds its secret. */
export function addOwnAssistant(input: OwnAssistantInput): Promise<{ client: OwnAssistant; client_secret: string }> {
  return accessJson("/v1/ui/connector/clients", "POST", input);
}

/** Removes an assistant the person added, with its connections. */
export async function removeOwnAssistant(id: string): Promise<void> {
  await accessJson<Record<string, never>>("/v1/ui/connector/clients/remove", "POST", { id });
}

/** A computer that the person added (ADR 051). */
export interface OwnHost {
  /** The name of its token. */
  name: string;
  label: string;
  host_id: string;
  created_ms: number;
  last_used_ms: number | null;
}

/** A code that one computer can still use to be added. */
export interface OwnHostEnrollment {
  enrollment_id: string;
  /** The host ID that the computer gets. */
  host_id: string;
  label: string;
  expires_ms: number;
}

export interface OwnHosts {
  hosts: OwnHost[];
  enrollments: OwnHostEnrollment[];
}

/** A new code. No other answer of the hub ever holds it. */
export interface IssuedHostCode extends OwnHostEnrollment {
  code: string;
  /** The hub's public address. Absent on a hub that does not know it. */
  hub_url?: string;
}

/** Lists the person's computers and open codes, oldest first, even on a hub that takes no new ones. */
export function listOwnHosts(signal?: AbortSignal): Promise<OwnHosts> {
  return accessJson("/v1/ui/hosts", "GET", undefined, signal);
}

/** Makes a code with which one computer can be added. */
export function addOwnHost(input: { label: string; current_password: string }): Promise<IssuedHostCode> {
  return accessJson("/v1/ui/hosts/enroll", "POST", input);
}

/** Removes a computer by its token's name, or cancels a code that no computer has used. */
export async function removeOwnHost(target: { name: string } | { enrollment_id: string }): Promise<void> {
  await accessJson<Record<string, never>>("/v1/ui/hosts/revoke", "POST", target);
}

export async function updateAccess(accountID: string, edit: ConsoleAccessEdit): Promise<ConsoleAccessAccount> {
  const result = await accessJson<{ account: ConsoleAccessAccount }>(`/v1/ui/accounts/${encodeURIComponent(accountID)}/access`, "PUT", edit);
  return result.account;
}
