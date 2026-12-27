import { Fragment, useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { useTranslation } from "react-i18next";
import type { TFunction } from "i18next";

import {
  ApiError,
  getDoctor,
  getOverview,
  getThread,
  readThread,
  readToYou,
  listThreads,
  revokeClaim,
  sendMail,
  sendMessage,
  watchUi,
  type Agent,
  type DoctorClient,
  type DoctorReport,
  type DoctorReports,
  type DoctorStatus,
  type OutgoingMail,
  type OutgoingMessage,
  type Overview,
  type Person,
  type ThreadDetail,
  type ThreadMessage,
  type ThreadSummary,
  type WatchFrame,
  type WatchStatus,
} from "./api";
import { DeliveryProblems } from "./DeliveryProblems";
import { ClaimScopeLine, ClaimsPanel } from "./ClaimsPanel";
import { DraftBody, DraftReview } from "./DraftReview";
import { InactiveAgentsControls } from "./InactiveAgentsControls";
import { PeoplePicker } from "./PeoplePicker";
import { personName, unreadToYou, usePeople } from "./people";
import { RecipientPicker } from "./RecipientPicker";
import { RepositoryDetails } from "./RepositoryDetails";
import { useInactiveAgents } from "./useInactiveAgents";
import { useReview } from "./review";
import { formatWhen, loadLocale, type SupportedLocale } from "./i18n";
import {
  canonicalRouteHash,
  connectRequestFromHash,
  messageTargetToHash,
  resolveConsoleHash,
  routeToHash,
  type ConsoleRoute,
  type ConsoleView,
  type MailFilters,
  type MailScope,
  type MessageTarget,
  type SearchSort,
} from "./consoleRoute";
import LocalePicker from "./LocalePicker";
import { MessageBody } from "./MessageBody";
import {
  cycleSoundMode,
  playNotificationTone,
  setSoundMode,
  soundMode,
  type SoundMode,
} from "./notificationSound";
import {
  activityMs,
  defaultSilenceMinutes,
  quietAgents,
  setSilenceMinutes,
  silenceMinutes,
  type QuietAgent,
} from "./silenceAlert";
import { clearUiLocale, isSupportedLocale } from "./preferences";
import { clearAccountSession, ConsoleClosedError, getSession, logout, updateProfile, type AccountSession } from "./accountApi";
import Login from "./Login";
import Connect from "./Connect";
import Account from "./Account";
import AccessPanel from "./access";
import { AgentPresenceForm } from "./AgentPresenceForm";
import { AgentName, MailArrival } from "./AgentName";
import {
  announces,
  hearMail,
  mailArrivalTone,
  newUnread,
  nextAlerts,
  recentMailTone,
  toneSenderKey,
  type HeardMail,
  type MailAlerts,
  type NewUnread,
} from "./mailArrival";
import { emptyToneThrottle, planTones } from "./toneThrottle";
import { recordChoice, recordName } from "./recordName";
import { Isolated, SharedAuthor } from "./SharedAuthor";
import { consoleLabel, replySubject } from "./consoleText";
import { VoteResult } from "./VoteResult";
import "./app.css";
import "./console.css";

// Each visit gets its own generation, shared by all of its refresh requests.
type ThreadOpening = { id: string; generation: number; link?: MessageTarget; restored?: boolean };

interface MailboxPage<Item> {
  items: Item[];
  next?: string;
}

interface MailboxList extends MailboxPage<ThreadSummary> {
  filters: string;
}

function openingKey(opening: ThreadOpening): string {
  return `${opening.id}:${opening.generation}`;
}

// The hub limits a message by its UTF-8 bytes, not by characters: a draft of 16 KiB of
// characters outside ASCII can be several times that (gap review A11).
const maximumBodyBytes = 16 * 1024;
const maximumSubjectBytes = 1024;
const maximumRecipients = 100;
const encoder = new TextEncoder();

function byteLength(text: string): number {
  return encoder.encode(text).length;
}

// SubjectSize says a subject is too long, which is otherwise only a disabled Send button.
function SubjectSize({ subject }: { subject: string }) {
  const { t } = useTranslation();
  const size = byteLength(subject);
  return size > maximumSubjectBytes ? <p role="alert">{t("markdown.byteCount", { count: size, maximum: maximumSubjectBytes })}</p> : null;
}

// RecipientCount turns into an alert past the limit; the disabled Review button points at it.
// The alert role is already assertive, so it carries no aria-live of its own.
function RecipientCount({ id, count }: { id: string; count: number }) {
  const { t } = useTranslation();
  const over = count > maximumRecipients;
  return <p id={id} className={over ? "recipient-count-over" : undefined} role={over ? "alert" : undefined} aria-live={over ? undefined : "polite"} aria-atomic="true">
    {t("compose.selectedCount", { count, maximum: maximumRecipients })}
  </p>;
}

// sendable is whether the hub can take the draft as it is.
function sendable(draft: Draft, recipients: readonly string[]): boolean {
  const body = byteLength(draft.body);
  const count = recipients.length + draft.people.length;
  return count > 0 && count <= maximumRecipients
    && draft.subject.length > 0 && body > 0 && body <= maximumBodyBytes && byteLength(draft.subject) <= maximumSubjectBytes;
}

// A draft carries the retry key of its send. The key is made with the draft and kept until the
// send succeeds, so retrying after an ambiguous failure cannot send twice (gap review A9). An
// edit is a different send, so it gets a new key: the hub refuses a key reused for other content.
interface Draft {
  to: string;
  /** The account IDs of the people it names (ADR 046). */
  people: string[];
  subject: string;
  body: string;
  replyTo: string;
  key: string;
  /**
   * The repository a new message is sent from, fixed when it is first written, so that reading
   * mail elsewhere meanwhile does not move it. A reply is sent from the view it is written in.
   */
  origin?: string;
  /**
   * What the key was first sent with. A retry sends it again unchanged, whatever a refresh or a
   * merge would now infer. Choosing another repository is an edit, and so another send; a reply
   * draft belongs to one view.
   */
  sent?: SendRequest;
  /** When this key was first sent, in milliseconds. The hub's one-copy promise runs from then. */
  firstTried?: number;
  /**
   * Whether the console made this reply draft and the operator has not touched it, so a refresh
   * may replace it. An edit makes it the operator's, and a live refresh never discards it (A14).
   */
  offered?: boolean;
}

type SendRequest = { route: "mail"; mail: OutgoingMail } | { route: "messages"; message: OutgoingMessage };

// sendingFrom is the repository a draft goes from: once its key has been sent, what it was sent
// with, since a retry sends that again; until then, the repository it would go from now.
function sendingFrom(draft: Draft, now: string): string {
  if (draft.sent === undefined) {
    return now;
  }
  return draft.sent.route === "mail" ? draft.sent.mail.repository_id : draft.sent.message.repository_id ?? "";
}

function newDraft(fields: Partial<Draft> = {}): Draft {
  return { to: "", people: [], subject: "", body: "", replyTo: "", ...fields, key: humanKey() };
}

// The console bounds an uncertain retry more tightly than the hub's retained key.
const accountRetryWindow = 10 * 60 * 1000;

// operatorName is the sender name the hub gives the console's own messages.
const operatorName = "human";
const noAgents: Agent[] = [];

// replyDraft starts a reply to a thread. It answers the other party: the latest sender who is not
// the operator, or, in a thread only the operator has written to, whom they wrote to. Answering
// the latest sender would address a follow-up after the operator's own message back to them.
function replyDraft(messages: ThreadMessage[], t: TFunction): Draft | null {
  const last = messages.at(-1);
  if (last === undefined) {
    return null;
  }
  const other = [...messages].reverse().find((message) => message.sender !== operatorName);
  const to =
    other?.sender ??
    last.recipients
      .map((recipient) => recipient.name)
      .filter((name) => name !== operatorName)
      .join(", ");
  return newDraft({
    to,
    subject: replySubject(last.subject, t, Boolean(last.reply_to), maximumSubjectBytes),
    replyTo: last.id,
    offered: true,
  });
}

// suggestedPeople is who a reply to a message names until the person decides: its author, or, for
// their own message, whom it named. Only those who can still be named (ADR 046).
function suggestedPeople(parent: ThreadMessage, me: string, people: Person[]): string[] {
  const named = parent.sender_account_id === me ? (parent.people ?? []).map((person) => person.id) : [parent.sender_account_id];
  return people.map((person) => person.id).filter((id) => id !== me && named.includes(id));
}

function resolveReplySuggestion(messages: ThreadMessage[], member: boolean, agents: Agent[], me: string, people: Person[], t: TFunction): Draft | null {
  const draft = replyDraft(messages, t);
  if (draft === null) {
    return null;
  }
  const parent = messages.at(-1)!;
  // A reply to a person's message that reached no agent suggests none: bringing one in would start
  // another thread. Whom it named may no longer be shown, so that cannot decide.
  const onlyPeople = parent.sender_account_id !== undefined && parent.recipients.length === 0;
  const suggestion = { ...draft, ...(onlyPeople ? { to: "" } : {}), people: suggestedPeople(parent, me, people) };
  if (!member) {
    return suggestion;
  }
  return {
    ...suggestion,
    to: recipientsOf(suggestion.to)
      .map((name) => {
        const matches = agents.filter((agent) => agent.name === name);
        return matches.length === 1 ? matches[0]!.id : name;
      })
      .join(", "),
  };
}

// unreadDeliveriesToOperator counts a message's deliveries to the operator not yet acknowledged.
function unreadDeliveriesToOperator(message: ThreadMessage): number {
  return message.recipients.filter((recipient) => recipient.name === operatorName && recipient.state !== "acked" && recipient.state !== "handled").length;
}

function unreadCountForOperator(detail: ThreadDetail): number {
  return detail.messages.reduce((sum, message) => sum + unreadDeliveriesToOperator(message), 0);
}

// unreadForOperator is the messages of a shown thread that hold mail to the operator not yet acknowledged.
function unreadForOperator(detail: ThreadDetail): string[] {
  return detail.messages.filter((message) => unreadDeliveriesToOperator(message) > 0).map((message) => message.id);
}

function edited(draft: Draft, change: Partial<Draft>): Draft {
  return { ...draft, ...change, key: humanKey(), firstTried: undefined, sent: undefined, offered: false };
}

// threadFilters names the filters a thread list was opened under.
function threadFilters(repositoryId: string, agent: string, query: string, sort: SearchSort, toYou: boolean): string {
  return JSON.stringify([repositoryId, agent, query, sort, toYou]);
}

function scrollIntoViewIfSupported(element: HTMLElement | null) {
  if (element !== null && typeof element.scrollIntoView === "function") {
    element.scrollIntoView({ block: "center" });
  }
}

function isAbort(error: unknown): boolean {
  return error instanceof Error && error.name === "AbortError";
}

function repositoryName(overview: Overview, id: string, t: TFunction): string {
  const repository = overview.repositories.find((item) => item.id === id);
  return repository === undefined ? id : recordName(repository, t);
}

function statusKey(status: DoctorStatus): `operator.${"statusOk" | "statusNotConfigured" | "statusNeedsHuman" | "statusSilent" | "statusSlow"}` {
  switch (status) {
    case "ok":
      return "operator.statusOk";
    case "not_configured":
      return "operator.statusNotConfigured";
    case "needs_human":
      return "operator.statusNeedsHuman";
    case "silent":
      return "operator.statusSilent";
    case "slow":
      return "operator.statusSlow";
  }
}

// doctorStatusKey separates a recent fail-open warning from a genuinely silent client so an
// active host with a past 24 h timeout does not read as "no response" (docs/api.md).
function doctorStatusKey(client: DoctorClient): ReturnType<typeof statusKey> | "operator.statusHookFailedOpen" {
  if (client.status === "silent" && client.detail?.startsWith("hook failed open")) {
    return "operator.statusHookFailedOpen";
  }
  return statusKey(client.status);
}

function recipientsOf(value: string): string[] {
  return value
    .split(",")
    .map((item) => item.trim())
    .filter((item) => item.length > 0);
}

function humanKey(): string {
  return `human:${crypto.randomUUID()}`;
}

// hostDoctorOf is what the session's own host last reported for its client (ADR 007), together
// with the report's checked_at timestamp so the fleet table can show age and staleness rather
// than presenting a host doctor snapshot as current session liveness.
function hostDoctorOf(doctor: DoctorReports | null, agent: Agent): { report: DoctorReport; client: DoctorClient } | undefined {
  const report = doctor?.hosts.find((item) => item.host === agent.host);
  const client = report?.clients.find((item) => item.client === agent.client);
  return report !== undefined && client !== undefined ? { report, client } : undefined;
}

// staleAfter is how old a report may be before it says little about the client now (ADR 007).
const staleAfter = 24 * 60 * 60 * 1000;

function isReportStale(report: DoctorReport): boolean {
  // An age that cannot be read is no fresher than an old one.
  return report.checked_at === null || !(Date.now() - Date.parse(report.checked_at) <= staleAfter);
}

function SessionActivity({ agent, quietMinutes }: { agent: Agent; quietMinutes?: number }) {
  const { t, i18n } = useTranslation();
  const parts: string[] = [];
  if (agent.last_seen) {
    parts.push(t("operator.seenAt", { date: formatWhen(agent.last_seen, i18n.language) }));
  }
  if (agent.hook_seen) {
    parts.push(t("operator.hookSeenAt", { date: formatWhen(agent.hook_seen, i18n.language) }));
  }
  if (agent.watch_seen) {
    parts.push(t("operator.watchSeenAt", { date: formatWhen(agent.watch_seen, i18n.language) }));
  }
  const noSignal = agent.state === "active" && activityMs(agent) === null;
  if (quietMinutes === undefined && !noSignal && parts.length === 0) {
    return <>{t("operator.noActivity")}</>;
  }
  return (
    <div className="session-activity">
      {quietMinutes !== undefined ? <span className="quiet-for">{t("silence.quietFor", { minutes: quietMinutes })}</span> : null}
      {noSignal ? <span>{t("silence.noSignal")}</span> : null}
      {parts.length > 0 ? <span>{parts.join(" · ")}</span> : null}
    </div>
  );
}

function HostDoctorCell({ entry }: { entry: { report: DoctorReport; client: DoctorClient } | undefined }) {
  const { t, i18n } = useTranslation();
  if (entry === undefined) {
    return <td data-health="none">{t("operator.noHostReport")}</td>;
  }
  const { report, client } = entry;
  const stale = isReportStale(report);
  const checked = report.checked_at ? formatWhen(report.checked_at, i18n.language) : "";
  return (
    <td
      className="host-doctor-cell"
      data-health={client.status}
      data-stale={stale ? "yes" : "no"}
      title={client.detail || undefined}
    >
      <span>{t(doctorStatusKey(client))}</span>
      {checked ? <small>{t("operator.checkedAt", { date: checked })}</small> : null}
      {stale ? <small className="stale-note">{t("operator.doctorStaleShort")}</small> : null}
    </td>
  );
}

function HostReport({ report }: { report: DoctorReport }) {
  const { t, i18n } = useTranslation();
  const stale = isReportStale(report);
  return (
    <section className="host-report" data-host={report.host} data-stale={stale ? "yes" : "no"} aria-label={report.host === "unknown" ? t("operator.doctorUnknownHost") : report.host}>
      <h2>{report.host === "unknown" ? t("operator.doctorUnknownHost") : report.host}</h2>
      {report.checked_at !== null ? <p>{t("operator.checkedAt", { date: formatWhen(report.checked_at, i18n.language) })}</p> : null}
      {stale ? <p className="stale-note">{t("operator.doctorStale")}</p> : null}
      <ul className="message-list">
        {report.clients.map((client) => (
          <li key={client.client}>
            <article className="message-row" data-client={client.client} data-status={client.status}>
              <div>
                <strong>{client.client}</strong>
                <small>
                  {t("operator.version")}: {client.version ? client.version : t("operator.none")}
                </small>
              </div>
              <span className="status">{t(doctorStatusKey(client))}</span>
              <p>
                {client.status === "silent" || client.status === "slow" ? <span>{t("operator.cause")}: </span> : null}
                {client.detail}
              </p>
            </article>
          </li>
        ))}
      </ul>
    </section>
  );
}

// The shortest pause after a refresh before a watch frame can cause the next one. A frame that
// finds no refresh running and an elapsed gap starts one at once; frames during a run or
// inside the gap coalesce into a single follow-up when the window ends.
// 10 s coalesces frames arriving every few seconds in an active fleet (such as claim touches
// and expiries every ~4-5 s) to at most one full reload per 10 s while keeping an operator's
// view reasonably fresh; explicit actions (send, read, revoke, retry) reload immediately.
const frameRefreshGap = 10_000;

// After a slow refresh the pause is longer: four times what the refresh took, if that is more than
// the gap. An open tab by itself then keeps the hub busy for at most a fifth of the time, and a
// hub that is behind can catch up. The limit of two minutes bounds how old the view can get, and
// only a refresh of more than half a minute reaches it.
const restPerRefresh = 4;
const longestRest = 120_000;

// Bounded fallback interval when no watch frames arrive on a visible tab. After a slow refresh
// the fallback waits for the longer pause too.
// 30 s matches watchUi's maximum reconnect backoff (lastWatchDelay) and bounds staleness
// across quiet hubs or stalled sockets without multiplying idle traffic across shared tabs.
const fallbackRefreshInterval = 30_000;

export function App({ connect = watchUi, refreshGap = frameRefreshGap }: { connect?: typeof watchUi; refreshGap?: number } = {}) {
  const { t } = useTranslation();
  const [authentication, setAuthentication] = useState<"loading" | "closed" | "login" | "error">("loading");
  const [session, setSession] = useState<AccountSession | null>(null);
  const [attempt, setAttempt] = useState(0);
  const [passwordChanged, setPasswordChanged] = useState(false);
  // What people can add to the hub, as the session that ended had said. An older hub does not say.
  const [canAdd, setCanAdd] = useState({ assistants: false, computers: false });
  // A connector consent link is read once. The page keeps the request in memory and removes
  // it from the address bar, so it is not in history or a copied link (ADR 045).
  const [connectRequest, setConnectRequest] = useState(() => connectRequestFromHash(window.location.hash));
  useEffect(() => {
    if (connectRequest !== null) window.history.replaceState(null, "", `${window.location.pathname}${window.location.search}`);
  }, [connectRequest]);
  const sessionGeneration = useRef(0);
  const signedOut = useCallback((changed = false, assistants = false, computers = false) => {
    sessionGeneration.current++;
    clearAccountSession();
    setPasswordChanged(changed);
    setCanAdd({ assistants, computers });
    clearUiLocale();
    delete document.body.dataset.humanUnread;
    window.history.replaceState(null, "", `${window.location.pathname}${window.location.search}`);
    void loadLocale("en");
    setSession(null);
    setAuthentication("login");
  }, []);
  useEffect(() => {
    const controller = new AbortController();
    void getSession(controller.signal).then(setSession).catch((error: unknown) => {
      if (controller.signal.aborted || isAbort(error)) return;
      if (error instanceof ConsoleClosedError) { clearAccountSession(); setAuthentication("closed"); }
      else if (error instanceof ApiError && error.status === 401) { clearAccountSession(); setAuthentication("login"); }
      else setAuthentication("error");
    });
    return () => controller.abort();
  }, [attempt, signedOut]);
  useEffect(() => {
    // Session-bound HTTP failures unmount the console here before a view's
    // asynchronous rejection handler can expose stale data or an error panel.
    const expired = () => signedOut();
    window.addEventListener("iris:unauthorized", expired);
    return () => window.removeEventListener("iris:unauthorized", expired);
  }, [signedOut]);
  useEffect(() => () => clearAccountSession(), []);
  const currentGeneration = sessionGeneration.current;
  const updateSession = useCallback((next: AccountSession) => {
    if (currentGeneration === sessionGeneration.current) {
      // A matching generation still has the mounted Console's account.
      setSession((current) => current!.account.id === next.account.id ? next : current);
    }
  }, [currentGeneration]);
  const assistants = session?.connector_self_register;
  const computers = session?.host_self_register;
  const endSession = useCallback((changed?: boolean, kept?: { assistants?: boolean; computers?: boolean }) => {
    if (currentGeneration === sessionGeneration.current) {
      signedOut(changed, Boolean(assistants || kept?.assistants), Boolean(computers || kept?.computers));
    }
  }, [assistants, computers, currentGeneration, signedOut]);
  if (session !== null && connectRequest !== null) {
    return <Connect request={connectRequest} session={session} onDone={() => setConnectRequest(null)} />;
  }
  if (session !== null) {
    return <Console key={session.account.id} connect={connect} refreshGap={refreshGap} session={session} onSession={updateSession} onSignedOut={endSession} />;
  }
  if (authentication === "login") return <main>{passwordChanged ? <div className="iris-login-notice readonly-notice" role="status">
    <p>{t("account.passSaved")}</p>
    {/* The change ends every connection, but the assistants stay (ADR 050), also one that someone else added. */}
    {canAdd.assistants ? <p>{t("ownAssistants.passChanged", { account: t("accountUi.account") })}</p> : null}
    {/* So do the computers (ADR 051). */}
    {canAdd.computers ? <p>{t("ownHosts.passChanged", { account: t("accountUi.account") })}</p> : null}
  </div> : null}<Login onLogin={setSession} /></main>;
  return <main className="content"><p role={authentication === "loading" ? "status" : "alert"}>{t(authentication === "error" ? "accountUi.sessionError" : authentication === "closed" ? "accountUi.consoleClosed" : "accountUi.sessionLoading")}</p>
    {authentication !== "loading" ? <button type="button" onClick={() => { setAuthentication("loading"); setAttempt((value) => value + 1); }}>{t("accountUi.retry")}</button> : null}</main>;
}

function showReplySubject(message: ThreadMessage, index: number, rootSubject: string | undefined): boolean {
  if (index === 0 || message.subject === "") return false;
  if (message.body.trim() === "") return true;
  return message.subject !== rootSubject && message.subject !== `Re: ${rootSubject}`;
}

function Console({ connect, refreshGap, session, onSession, onSignedOut }: { connect: typeof watchUi; refreshGap: number; session: AccountSession; onSession: (session: AccountSession) => void; onSignedOut: (passwordChanged?: boolean, kept?: { assistants?: boolean; computers?: boolean }) => void }) {
  const { t, i18n } = useTranslation();
  // Language changes affect notices and reply suggestions, not in-flight mailbox or
  // detail requests. Read the latest translator without restarting those requests.
  const translationRef = useRef(t);
  translationRef.current = t;
  // Reconnects validate the mounted account, auth version and token. Profile
  // changes do not replace that authentication or require a new watch connection.
  const watchSession = useRef(session);
  const me = session.account.id;
  const member = session.account.role === "member";
  const isOperator = session.account.role === "operator";
  const [locale, setLocale] = useState<SupportedLocale>("en");
  const quietSettingsId = useId();
  const quietSettingsButton = useRef<HTMLButtonElement>(null);
  const [inboxSound, setInboxSound] = useState<SoundMode>("off");
  const [silenceMinutesValue, setSilenceMinutesValue] = useState(defaultSilenceMinutes);
  const [silenceMinutesDraft, setSilenceMinutesDraft] = useState(String(defaultSilenceMinutes));
  const [quietOnly, setQuietOnly] = useState(false);
  const [quietSettingsOpen, setQuietSettingsOpen] = useState(false);
  const [fleetAnnouncement, setFleetAnnouncement] = useState("");
  const inboxSoundRef = useRef<SoundMode>("off");
  inboxSoundRef.current = inboxSound;
  /** What every-message sound took into account last. Null before its baseline. */
  const heardMail = useRef<HeardMail | null>(null);
  /** What the alerts took into account last. Null before the first overview. */
  const alertedMail = useRef<HeardMail | null>(null);
  const soundBaselineFrom = useRef(0);
  const toneState = useRef(emptyToneThrottle());
  const toneTimers = useRef(new Set<number>());
  const [phase, setPhase] = useState<"loading" | "ready" | "error">("loading");
  // The overview on screen and the order it was asked for in. They are one state, so an effect never
  // pairs an overview with the order of a newer one that has landed but is not rendered yet.
  const [shown, setShown] = useState<{ overview: Overview; order: number } | null>(null);
  const overview = shown?.overview ?? null;
  const [mailAlerts, setMailAlerts] = useState<MailAlerts>({ shared: null, personal: null });
  const previousMailAlerts = useRef(mailAlerts);
  const { shared: arrival, personal: toYouArrival } = mailAlerts;
  // A member's reading does not mark shared mail on the hub, so the page remembers what it showed.
  const openedByMember = useRef(new Set<string | undefined>());
  // With an older hub, the first overview request that can show mail a mail_to_you frame announced. The
  // unread number cannot say that mail arrived: regaining access to a repository raises it too.
  const toYouFrom = useRef<number | null>(null);
  const [doctor, setDoctor] = useState<DoctorReports | null>(null);
  const [revision, setRevision] = useState(0);
  const [threadRevision, setThreadRevision] = useState(0);
  const onUnauthorized = useCallback(() => onSignedOut(), [onSignedOut]);
  const [stream, setStream] = useState<WatchStatus>("connecting");
  const [initialRoute] = useState(() =>
    resolveConsoleHash(window.location.hash, { member, isOperator, canSend: member ? null : true }),
  );
  const initialFilters = initialRoute.kind === "allowed" ? initialRoute.route.filters : undefined;
  const [repositoryId, setRepositoryId] = useState(initialFilters?.repositoryId ?? "");
  const [agent, setAgent] = useState(initialFilters?.agent ?? "");
  const [view, setView] = useState<ConsoleView | null>(
    initialRoute.kind === "none" ? null : initialRoute.route.view,
  );
  const [mailScope, setMailScope] = useState<MailScope>(
    initialRoute.kind === "none" ? "mine" : initialRoute.route.mailScope,
  );
  const [toYou, setToYou] = useState(initialFilters?.toYou ?? false);
  const latchedViewRef = useRef<ConsoleView>("messages");
  const [showInactive, setShowInactive] = useState(initialFilters?.includeInactive ?? false);
  const [agentSearch, setAgentSearch] = useState("");
  const [composeInactive, setComposeInactive] = useState(false);
  const [composeSearch, setComposeSearch] = useState("");
  const [replyInactive, setReplyInactive] = useState(false);
  const [replySearch, setReplySearch] = useState("");
  const [threadLoadError, setThreadLoadError] = useState(false);
  const [readReloadKey, setReadReloadKey] = useState<string | null>(null);
  const [markingRead, setMarkingRead] = useState(false);
  const [acknowledgedRead, setAcknowledgedRead] = useState<{ key: string; messageIds: Set<string> } | null>(null);
  const openingGeneration = useRef(0);
  const readerTitle = useRef<HTMLHeadingElement>(null);
  const listTitle = useRef<HTMLHeadingElement>(null);
  const mainContent = useRef<HTMLElement>(null);
  const mailboxList = useRef<HTMLDivElement>(null);
  const noticeId = useId();
  const linkedMessage = useRef<HTMLElement>(null);
  const focusedReader = useRef<{ opening: ThreadOpening; element: HTMLElement | null } | null>(null);
  const returnToList = useRef(false);
  const [listFocusVersion, setListFocusVersion] = useState(0);
  const lastThreadButton = useRef<{ threadId: string; button: HTMLButtonElement } | null>(null);
  const activeView = view ?? "messages";
  const overviewAgents = useMemo(() => overview?.agents ?? [], [overview]);
  const quietById = useMemo(() => {
    const found = new Map<string, QuietAgent>();
    if (overview === null) {
      return found;
    }
    for (const agent of quietAgents(overview.agents, Date.now(), silenceMinutesValue)) {
      found.set(agent.id, agent);
    }
    return found;
  }, [overview, silenceMinutesValue]);
  const postReadRefresh = useRef<(() => void) | null>(null);
  // The latest load of the thread list. It never rejects.
  const mailboxLoad = useRef<Promise<void>>(Promise.resolve());
  const repositoryIdRef = useRef(repositoryId);
  repositoryIdRef.current = repositoryId;
  const totalAgents = overview === null ? 0 : (overview.agent_count ?? overview.agents.length);
  const waiting = phase === "ready" && totalAgents === 0;
  // Mail between people has no agent among its participants, not even the shared human address.
  const participant = toYou ? "" : mailScope === "mine" && !member ? "human" : agent;
  const [query, setQuery] = useState(initialFilters?.q ?? "");
  const [searchDraft, setSearchDraft] = useState(initialFilters?.q ?? "");
  const [searchSort, setSearchSort] = useState<SearchSort>(initialFilters?.sort ?? "newest");
  const isSearch = query.trim() !== "";
  const effectiveSort: SearchSort = isSearch ? searchSort : "newest";
  const filters = threadFilters(repositoryId, participant, query, effectiveSort, toYou);
  const [loadedMailbox, setMailbox] = useState<MailboxList | null>(null);
  // Wait until the current filters have an answer, so neither the empty state nor another view's
  // threads flash before the first response arrives.
  const mailbox = loadedMailbox?.filters === filters ? loadedMailbox : null;
  // Keep the number of opened pages for the current search or thread filters.
  const [openedPages, setOpenedPages] = useState({ filters: "", pages: 1 });
  const [threadsErrorFilters, setThreadsErrorFilters] = useState<string | null>(null);
  const threadsError = threadsErrorFilters === filters;
  const loadingMailbox = mailbox === null && !threadsError;
  const [openedThread, setOpenedThread] = useState<ThreadOpening | null>(() => {
    const link = initialRoute.kind === "allowed" ? initialRoute.route.messageTarget : undefined;
    return link === undefined ? null : { id: link.threadId, generation: 0, link, restored: true };
  });
  const openedThreadRef = useRef<ThreadOpening | null>(null);
  openedThreadRef.current = openedThread;
  const selectedId = openedThread?.id ?? null;
  const showReadReload = openedThread !== null && readReloadKey === openingKey(openedThread);
  const activeOpening = useRef(openedThread);
  const readRequestedFor = useRef<ThreadOpening | null>(null);
  const renderedThread = useRef<{ opening: ThreadOpening; repositoryId: string; detail: ThreadDetail } | null>(null);
  const [loadedThread, setLoadedThread] = useState<{ opening: ThreadOpening; detail: ThreadDetail } | null>(null);
  const loadedThreadRef = useRef(loadedThread);
  loadedThreadRef.current = loadedThread;
  const thread = loadedThread?.detail ?? null;
  const [compose, setCompose] = useState<Draft>(newDraft);
  // A conversation can be read through different repository views. Keep each view's
  // draft and retry identity together while the operator moves between conversations.
  const [replies, setReplies] = useState<Record<string, Draft>>({});
  const [emptyReply] = useState<Draft>(newDraft);
  const replyScope = JSON.stringify([repositoryId, selectedId]);
  const reply = replies[replyScope] ?? emptyReply;
  const setReply = (draft: Draft) => setReplies((current) => ({ ...current, [replyScope]: draft }));
  const composeReview = useReview(compose.key);
  const replyReview = useReview(reply.key);
  // One send at a time: a second submit while one is pending would be a second send. The ref
  // stops one that comes before React re-renders; the state disables the buttons.
  const inFlight = useRef(false);
  // Counts full reloads and individual overview fetches, so only the newest overview lands.
  const overviewRequest = useRef(0);
  const overviewOrder = useRef(0);
  const appliedOverview = useRef(0);
  const [sending, setSending] = useState(false);
  const [notice, setNotice] = useState("");
  const [formError, setFormError] = useState("");
  const [revoking, setRevoking] = useState<number | null>(null);
  const [signingOut, setSigningOut] = useState(false);
  const [localeSaving, setLocaleSaving] = useState(false);
  const writableRepositories = useMemo(
    () => overview?.repositories.filter((repository) => repository.console_access === "rw") ?? [],
    [overview],
  );
  const mayWriteIn = (id: string) => !member || writableRepositories.some((repository) => repository.id === id);
  // A member may look at every repository, or at one where they only read. A new message then starts in
  // the first one where they write.
  const composeRepository = compose.origin ?? (mayWriteIn(repositoryId) ? repositoryId : writableRepositories[0]?.id ?? "");
  const composeCanSend = mayWriteIn(composeRepository);
  const editCompose = (change: Partial<Draft>) => setCompose(edited(compose, { origin: composeRepository, ...change }));
  const canCompose: boolean | null = !member ? true : overview === null ? null : writableRepositories.length > 0;
  const outsideScopes = Object.fromEntries((overview?.repositories ?? []).filter((repository) => repository.kind === "outside").map((repository) => [repository.id, recordName(repository, t)]));
  // Absent on a hub that knows no mail to people, such as one rolled back under an open tab.
  const hubNamesPeople = overview?.unread_to_you !== undefined;
  // A reply from the view of every repository is sent from its parent's if it names people or a member
  // writes it. The hub needs a repository for both.
  const replyRepository = repositoryId !== "" ? repositoryId : thread?.messages.find((message) => message.id === reply.replyTo)?.repository_id ?? "";
  const canReply = mayWriteIn(replyRepository);
  const replyVisible = !member || thread?.messages.some((message) => message.id === reply.replyTo) === true;
  const replyFormVisible = thread !== null && thread.messages.length > 0 && canReply && replyVisible;
  const replyPickerVisible = member && replyFormVisible;
  useEffect(() => {
    setReplyInactive(false);
    setReplySearch("");
  }, [replyScope]);
  const activeInactiveEnabled = activeView === "fleet"
    ? showInactive
    : activeView === "compose"
      ? composeInactive
      : activeView === "messages" && ((mailScope === "all" && showInactive) || (replyPickerVisible && replyInactive));
  const inactivePrefix = activeView === "fleet"
    ? agentSearch
    : activeView === "compose"
      ? composeSearch
      : replyPickerVisible && replyInactive ? replySearch : "";
  const inactive = useInactiveAgents(
    activeInactiveEnabled,
    (overview?.hidden_agents ?? 0) > 0,
    inactivePrefix,
  );
  const sessions = useMemo(() => {
    if (inactive.agents.length === 0) {
      return overviewAgents;
    }
    const seen = new Set(overviewAgents.map((item) => item.id));
    return [...overviewAgents, ...inactive.agents.filter((item) => !seen.has(item.id))];
  }, [inactive.agents, overviewAgents]);
  const replyAgents = member ? sessions : noAgents;
  const replyAgentsRef = useRef(replyAgents);
  replyAgentsRef.current = replyAgents;
  const recipientAgents = member ? sessions.filter((agent) => writableRepositories.some((repository) => repository.id === agent.repository_id)) : sessions;
  const composeRecipients = recipientsOf(compose.to);
  const replyRecipients = recipientsOf(reply.to);
  // A review shows an agent chosen by its ID with its name.
  const namedRecipients = (ids: readonly string[]) => ids.map((id) => {
    const agent = sessions.find((entry) => entry.id === id);
    return agent ? `${agent.name} (${id})` : id;
  });
  const validRecipients = (ids: readonly string[]) => ids.every((id) => (!member && id === "human") || recipientAgents.some((agent) => agent.id === id));
  const peopleRepository = !hubNamesPeople ? "" : activeView === "compose" ? composeCanSend ? composeRepository : ""
    : canReply && activeView === "messages" && thread !== null ? replyRepository : "";
  const { people, failed: peopleFailed } = usePeople(peopleRepository, threadRevision);
  // An address for mail to you on a hub without it opens the ordinary mailbox.
  useEffect(() => {
    if (toYou && overview !== null && !hubNamesPeople) {
      setToYou(false);
    }
  }, [hubNamesPeople, overview, toYou]);
  const peopleRef = useRef(people);
  peopleRef.current = people;
  const nameable = (ids: readonly string[]) => ids.every((id) => people?.some((person) => person.id === id));
  const peopleNamed = (ids: readonly string[]) => (people ?? []).filter((person) => ids.includes(person.id));
  const composeFrom = sendingFrom(compose, composeRepository);
  const replyOrigin = member || reply.people.length > 0 ? replyRepository : repositoryId;
  const replyFrom = sendingFrom(reply, replyOrigin);
  const composeSendable = composeCanSend && sendable(compose, composeRecipients) && validRecipients(composeRecipients) && nameable(compose.people);
  // Keep the draft while a reopen loads, but require fresh detail to review or send it.
  const replySendable = loadedThread?.opening === openedThread && sendable(reply, replyRecipients)
    && (!member || validRecipients(replyRecipients)) && nameable(reply.people);
  const permissions = overview?.repositories.map((repository) => `${repository.id}:${repository.console_access}`).join(",");
  const previousPermissions = useRef<string | undefined>(undefined);
  useEffect(() => {
    if (member && previousPermissions.current !== undefined && permissions !== previousPermissions.current) {
      setCompose((draft) => edited(draft, {}));
      setReplies((drafts) => Object.fromEntries(Object.entries(drafts).map(([scope, draft]) => [scope, edited(draft, {})])));
      setNotice(t("accountUi.permissionChanged"));
    }
    previousPermissions.current = permissions;
  }, [member, permissions, t]);

  const clearToneTimers = useCallback(() => {
    for (const id of toneTimers.current) {
      window.clearTimeout(id);
    }
    toneTimers.current.clear();
  }, []);

  const scheduleTones = useCallback((requests: { sender: string; tone: string }[]) => {
    const now = Date.now();
    const planned = planTones(toneState.current, requests, now);
    toneState.current = planned.state;
    for (const tone of planned.planned) {
      const delay = tone.at - now;
      const play = () => {
        try {
          playNotificationTone(tone.tone);
        } catch {
          // A missing audio device never blocks the refresh.
        }
      };
      if (delay === 0) {
        play();
      } else {
        const id = window.setTimeout(() => {
          toneTimers.current.delete(id);
          play();
        }, delay);
        toneTimers.current.add(id);
      }
    }
  }, []);

  useEffect(() => {
    try {
      setInboxSound(soundMode());
      setSilenceMinutesValue(silenceMinutes());
      const saved = isSupportedLocale(session.account.ui_locale) ? session.account.ui_locale : "en";
      void loadLocale(saved).then(() => setLocale(saved));
    } catch {
      setInboxSound("off");
    }
  }, [session]);

  useEffect(() => {
    setSilenceMinutesDraft(String(silenceMinutesValue));
  }, [silenceMinutesValue]);

  useEffect(() => () => {
    clearToneTimers();
  }, [clearToneTimers]);

  useEffect(() => {
    if (shown === null) {
      return;
    }
    const { overview, order } = shown;
    const announced = toYouFrom.current !== null && order >= toYouFrom.current;
    if (announced) {
      toYouFrom.current = null;
    }
    const [heard, news] = hearMail(alertedMail.current, overview);
    alertedMail.current = heard;
    const previousUnread = Number(document.body.dataset.humanUnread ?? "-1");
    const rise = previousUnread >= 0 ? overview.human_unread - previousUnread : 0;
    document.body.dataset.humanUnread = String(overview.human_unread);
    const { newest_mail: newestMail, newest_to_you: newestToYou } = overview;
    // Without the hub's count, a frame says that mail to the reader came, and a higher unread number
    // that shared mail did.
    const unread: NewUnread = news === null
      ? { shared: rise > 0 ? "new" : "old", toYou: announced && newestToYou !== undefined ? "new" : "old", count: rise, clears: false }
      : newUnread({ ...news, seen: [...news.seen, ...openedByMember.current] }, overview, member);
    const previous = previousMailAlerts.current;
    const alerts = nextAlerts(previous, overview, unread);
    if (alerts.shared !== previous.shared || alerts.personal !== previous.personal) {
      previousMailAlerts.current = alerts;
      setMailAlerts(alerts);
    }

    // Every-message sound needs the hub's count of visible mail. A hub without it can still
    // sound for addressed mail after the baseline.
    const mode = inboxSoundRef.current;
    const addressTones = mode === "mine" || (mode === "all" && heardMail.current !== null && overview.visible_mail === undefined);
    if (addressTones && announces(unread.toYou) && newestToYou!.id !== previous.shared?.id) {
      scheduleTones([{ sender: unread.toYou === "new" ? newestToYou!.sender_account_id : "", tone: "chime" }]);
    }
    // A shared alert can count several messages, but it supplies only one message for sound.
    // The personal alert can already have supplied that message, in this overview or an earlier one.
    if (announces(unread.shared) && (newestMail?.id === undefined || newestMail.id !== alerts.personal?.id)) {
      const named = unread.shared === "new" ? newestMail : undefined;
      const tone = mailArrivalTone(named, overview.agents, overview.recent_mail);
      if (mode === "off") {
        try {
          playNotificationTone(tone);
        } catch {
          // A missing audio device never blocks the refresh.
        }
      } else if (addressTones) {
        const account = newestToYou?.id === newestMail?.id ? newestToYou?.sender_account_id : undefined;
        scheduleTones([{ sender: account ?? named?.sender ?? "", tone }]);
      }
    }
  }, [member, shown, scheduleTones]);

  useEffect(() => {
    if (shown === null || shown.order < soundBaselineFrom.current) {
      return;
    }
    const { overview } = shown;
    // The first overview is the baseline. So is the first one with a count after one without, which
    // only an older hub sends.
    const [heard, news] = hearMail(heardMail.current, overview);
    heardMail.current = heard;
    if (news === null || inboxSoundRef.current !== "all") {
      return;
    }
    scheduleTones([...news.fresh].reverse().map((item) => ({
      sender: toneSenderKey(item),
      tone: recentMailTone(item, overview.agents),
    })));
  }, [shown, scheduleTones]);

  const flushRead = useCallback((deferReload = false) => {
    const rendered = renderedThread.current;
    if (rendered === null || document.visibilityState === "hidden" || readRequestedFor.current !== rendered.opening) {
      return null;
    }
    const highWater = rendered.detail.high_water_message_id ?? "";
    if (highWater === "") {
      return null;
    }
    // Only a committed, visible snapshot consumes this opening's authorization.
    // Refresh responses received while hidden may replace it before the tab resumes.
    readRequestedFor.current = null;
    if (member) {
      rendered.detail.messages.forEach(({ id }) => openedByMember.current.add(id));
      const { shared: alert, personal } = previousMailAlerts.current;
      // One for several messages stays: the page can't tell where the others are.
      if (alert?.count === 1 && openedByMember.current.has(alert.id)) {
        previousMailAlerts.current = { shared: null, personal };
        setMailAlerts(previousMailAlerts.current);
      }
    }
    const shared = member ? [] : unreadForOperator(rendered.detail);
    const named = unreadToYou(rendered.detail, rendered.repositoryId);
    if (shared.length === 0 && named.length === 0) {
      return null;
    }
    // A response belongs to the opening that sent it. A later opening, including another
    // visit to the same thread, keeps its own reload hint.
    const applyRead = (refused: boolean) => {
      const current = openedThreadRef.current;
      const currentKey = current === null ? "" : openingKey(current);
      if (currentKey !== openingKey(rendered.opening)) {
        return;
      }
      setReadReloadKey(refused ? currentKey : null);
    };
    const reading = shared.length === 0 ? Promise.resolve(0) : readThread(rendered.opening.id, rendered.repositoryId, highWater, shared)
      .then((read) => {
        applyRead(false);
        return read;
      })
      .catch((error: unknown) => {
        // 400 is this hub refusing a watermark. 404 is a v0.1.13 hub, which has no path-watermark route.
        if (error instanceof ApiError && (error.status === 400 || error.status === 404)) {
          applyRead(true);
        }
        return 0;
      });
    // Mail that names this person is marked apart from the shared mail.
    const readingToYou = named.length === 0 ? 0 : readToYou(rendered.opening.id, rendered.repositoryId, named).catch(() => 0);
    return Promise.all([reading, readingToYou]).then(([read, readNamed]) => {
      if (!deferReload && read + readNamed > 0) {
        postReadRefresh.current?.();
      }
    });
  }, [member]);

  const cancelThreadRead = useCallback(() => {
    // A rendered, visible read still counts when its detail closes. Hidden and unrendered
    // openings have no visible snapshot to acknowledge and are only cancelled.
    void flushRead(true);
    readRequestedFor.current = null;
  }, [flushRead]);

  const requestListFocus = () => {
    returnToList.current = true;
    setListFocusVersion((version) => version + 1);
  };
  const resetThread = () => {
    replyReview.stop();
    composeReview.stop();
    cancelThreadRead();
    if (activeOpening.current !== null && activeView === "messages") {
      requestListFocus();
    } else {
      returnToList.current = false;
    }
    activeOpening.current = null;
    setOpenedThread(null);
    setLoadedThread(null);
    setThreadLoadError(false);
  };
  const restoreLinkedThread = (link: MessageTarget | undefined, repository: string) => {
    if (link === undefined) {
      if (activeOpening.current !== null) {
        resetThread();
      }
      return;
    }
    const current = activeOpening.current?.link;
    if (current?.threadId === link.threadId && current.messageId === link.messageId && repositoryIdRef.current === repository) {
      return;
    }
    resetThread();
    returnToList.current = false;
    if (lastThreadButton.current?.threadId !== link.threadId) {
      lastThreadButton.current = null;
    }
    repositoryIdRef.current = repository;
    setRepositoryId(repository);
    const opening = { id: link.threadId, generation: ++openingGeneration.current, link, restored: true };
    activeOpening.current = opening;
    setOpenedThread(opening);
  };
  const mailFiltersFor = (overrides: {
    mailScope?: MailScope;
    repositoryId?: string;
    agent?: string;
    q?: string;
    sort?: SearchSort;
    includeInactive?: boolean;
    toYou?: boolean;
  } = {}): MailFilters => {
    const scope = overrides.mailScope ?? mailScope;
    const nextRepo = overrides.repositoryId ?? repositoryId;
    const nextAgent = scope === "all" && !member ? (overrides.agent ?? agent) : "";
    const nextQ = overrides.q ?? query;
    const nextSort = overrides.sort ?? searchSort;
    const nextInactive = scope === "all" && !member ? (overrides.includeInactive ?? showInactive) : false;
    const next: MailFilters = {};
    if (nextRepo !== "") {
      next.repositoryId = nextRepo;
    }
    if (nextAgent !== "") {
      next.agent = nextAgent;
    }
    if (nextQ.trim() !== "") {
      next.q = nextQ;
      if (nextSort === "relevance") {
        next.sort = "relevance";
      }
    }
    if (nextInactive) {
      next.includeInactive = true;
    }
    if (overrides.toYou ?? toYou) {
      next.toYou = true;
    }
    return next;
  };
  const mailFiltersRef = useRef(mailFiltersFor);
  mailFiltersRef.current = mailFiltersFor;
  const fallbackUnavailableThread = () => {
    activeOpening.current = null;
    lastThreadButton.current = null;
    requestListFocus();
    setOpenedThread(null);
    setLoadedThread(null);
    setThreadLoadError(false);
    setNotice(t("operator.linkUnavailable"));
    window.history.replaceState(null, "", routeToHash("messages", mailScope, mailFiltersFor()));
  };
  const fallbackUnavailableRef = useRef(fallbackUnavailableThread);
  fallbackUnavailableRef.current = fallbackUnavailableThread;
  const transientState = {
    activeView,
    mailScope,
    canCompose,
    restoreLinkedThread,
    leave: () => {
      replyReview.stop();
      composeReview.stop();
      cancelThreadRead();
    },
  };
  const transientStateRef = useRef(transientState);
  transientStateRef.current = transientState;

  useEffect(() => {
    if (view === null) {
      return;
    }
    if (activeView === "compose") {
      if (canCompose === null) {
        return;
      }
      if (!canCompose) {
        transientStateRef.current.leave();
        setView("messages");
        setMailScope("mine");
        window.history.replaceState(null, "", routeToHash("messages", "mine", mailFiltersRef.current({ mailScope: "mine" })));
        return;
      }
      // A member's draft from a repository they can no longer write to moves, as a new send.
      if (member && compose.origin !== undefined && !writableRepositories.some((repository) => repository.id === compose.origin)) {
        setCompose((draft) => edited(draft, { origin: writableRepositories[0]!.id }));
      }
    }
    const current = resolveConsoleHash(window.location.hash, { member, isOperator, canSend: canCompose });
    const desired = canonicalRouteHash({
      view,
      mailScope,
      ...(activeView === "messages" && openedThread !== null
        ? { messageTarget: openedThread.link ?? { threadId: openedThread.id } }
        : {}),
      ...(activeView === "messages" ? { filters: mailFiltersRef.current() } : {}),
    });
    if (current.kind !== "allowed" || window.location.hash !== desired) {
      window.history.replaceState(null, "", desired);
    }
  }, [activeView, agent, canCompose, isOperator, mailScope, member, compose.origin, openedThread, query, repositoryId, searchSort, showInactive, toYou, view, writableRepositories]);

  useEffect(() => {
    const onLocationChange = () => {
      const { activeView: currentView, mailScope: currentScope, canCompose: currentCanCompose, leave, restoreLinkedThread } = transientStateRef.current;
      const resolved = resolveConsoleHash(window.location.hash, {
        member,
        isOperator,
        canSend: currentCanCompose,
      });
      const target: ConsoleRoute = resolved.kind === "none"
        ? { view: latchedViewRef.current, mailScope: "mine" }
        : resolved.route;
      if (target.view !== currentView || target.mailScope !== currentScope) {
        leave();
      }
      setView(target.view);
      setMailScope(target.mailScope);
      if (target.view === "messages") {
        const nextFilters = target.filters ?? {};
        const nextRepo = nextFilters.repositoryId ?? "";
        const nextAgent = nextFilters.agent ?? "";
        const nextQuery = nextFilters.q ?? "";
        const nextSort = nextFilters.sort ?? "newest";
        const nextInactive = nextFilters.includeInactive ?? false;
        setRepositoryId(nextRepo);
        setAgent(nextAgent);
        setQuery(nextQuery);
        setSearchDraft(nextQuery);
        setSearchSort(nextSort);
        setShowInactive(nextInactive);
        setToYou(nextFilters.toYou ?? false);
        restoreLinkedThread(target.messageTarget, nextRepo);
      }
      const desired = canonicalRouteHash(target);
      if (resolved.kind === "none" || resolved.kind === "fallback" || window.location.hash !== desired) {
        window.history.replaceState(null, "", desired);
      }
    };
    window.addEventListener("popstate", onLocationChange);
    window.addEventListener("hashchange", onLocationChange);
    return () => {
      window.removeEventListener("popstate", onLocationChange);
      window.removeEventListener("hashchange", onLocationChange);
    };
  }, [isOperator, member]);

  // Reloads the overview on the watch's current connection. What the operator does reloads it
  // this way: reconnecting instead would make every action open a new socket and refresh again.
  const reload = useCallback(async () => {
    const current = ++overviewRequest.current;
    const order = ++overviewOrder.current;
    try {
      const [nextOverview, nextDoctor] = await Promise.all([getOverview({ compact: true }), member ? Promise.resolve(null) : getDoctor()]);
      if (current !== overviewRequest.current) {
        return;
      }
      const latched: ConsoleView = (nextOverview.agent_count ?? nextOverview.agents.length) === 0 && !member ? "diagnostics" : "messages";
      latchedViewRef.current = latched;
      setView((current) => current ?? latched);
      if (order > appliedOverview.current) {
        appliedOverview.current = order;
        setShown({ overview: nextOverview, order });
      }
      setDoctor(nextDoctor);
      setPhase("ready");
    } catch (error) {
      if (current !== overviewRequest.current || isAbort(error)) {
        return;
      }
      renderedThread.current = null;
      setPhase("error");
    }
  }, [member]);

  // A mail frame refetches the overview only. It does not cancel a full
  // reload, and a failure leaves the console where it is.
  const reloadOverview = useCallback(async () => {
    const order = ++overviewOrder.current;
    try {
      const nextOverview = await getOverview({ compact: true });
      if (order !== overviewOrder.current) {
        return;
      }
      appliedOverview.current = order;
      setShown({ overview: nextOverview, order });
    } catch {
      // The ping is a hint. The next changed frame still reloads the console.
    }
  }, []);

  useLayoutEffect(() => {
    // Publish the reader only after React commits its DOM. Promise callbacks may
    // enqueue several snapshots together; none can acknowledge an unrendered one.
    renderedThread.current = phase === "ready" && activeView === "messages" && loadedThread !== null && loadedThread.opening === openedThread
      ? { ...loadedThread, repositoryId }
      : null;
    void flushRead();
  }, [activeView, flushRead, loadedThread, openedThread, phase, repositoryId]);

  useEffect(() => () => {
    // Unmount ends the console session (sign-out or 401); cancel without flushing
    // so a deferred read is never sent after logout revokes the session.
    readRequestedFor.current = null;
  }, []);

  // revision changes only to retry after an error, which reconnects too.
  useEffect(() => {
    const requests = overviewRequest;
    const orders = overviewOrder;
    let closed = false;
    let running = false;
    let pending = false;
    // A resume owns its read and the refresh that follows it. Another show while
    // either is in flight must not start a second read or a second refresh.
    let resuming = false;
    let resumeRefresh = false;
    let resumeReadPending = false;
    // When the last refresh ended, whatever started it, and the longer pause if it was slow.
    let ended = 0;
    let rest = 0;
    // When the last refresh ended that a frame or the fallback started. Only such a one opens the gap.
    let lastScheduledEnded = 0;
    let cooldownTimer: ReturnType<typeof setTimeout> | undefined;
    let fallbackTimer: ReturnType<typeof setTimeout> | undefined;
    let hidden = document.visibilityState === "hidden";

    const clearFallback = () => {
      clearTimeout(fallbackTimer);
      fallbackTimer = undefined;
    };

    const scheduleFallback = () => {
      clearFallback();
      fallbackTimer = setTimeout(() => {
        fallbackTimer = undefined;
        runRefresh(true, true);
      }, Math.max(fallbackRefreshInterval, rest));
    };

    const earliestRefresh = (gapFrom: number) => Math.max(gapFrom + refreshGap, ended + rest);

    const scheduleCooldown = () => {
      if (cooldownTimer !== undefined) {
        return;
      }
      const gapFrom = lastScheduledEnded !== 0 ? lastScheduledEnded : ended;
      cooldownTimer = setTimeout(() => {
        cooldownTimer = undefined;
        pending = false;
        runRefresh(true, true);
      }, Math.max(0, earliestRefresh(gapFrom) - Date.now()));
    };

    // One refresh at a time. The first load is one too, so a frame during it waits for it.
    // Watch frames and fallback ticks share the cooldown window so a frame at or during a
    // fallback load cannot queue against an expired timestamp and start a second round at once.
    const runRefresh = (bumpThreads: boolean, startsCooldown: boolean) => {
      clearFallback();
      clearTimeout(cooldownTimer);
      cooldownTimer = undefined;
      running = true;
      const started = Date.now();
      if (bumpThreads) {
        setThreadRevision((value) => value + 1);
      }
      // The thread list loads beside the overview, one opened page after another, and can take longer.
      void reload().then(() => mailboxLoad.current).finally(() => {
        const ownedResume = resumeRefresh;
        running = false;
        ended = Date.now();
        const wanted = restPerRefresh * (ended - started);
        rest = wanted > frameRefreshGap ? Math.min(wanted, longestRest) : 0;
        if (startsCooldown) {
          lastScheduledEnded = ended;
        }
        if (ownedResume) {
          resumeRefresh = false;
          resuming = false;
        }
        if (closed || hidden) {
          return;
        }
        if (ownedResume && resumeReadPending) {
          resumeReadPending = false;
          void flushRead(true);
        }
        if (pending) {
          scheduleCooldown();
          return;
        }
        scheduleFallback();
      });
    };

    postReadRefresh.current = () => {
      if (hidden) {
        return;
      }
      if (running) {
        pending = true;
        return;
      }
      runRefresh(false, false);
    };

    const resumeAfterVisibility = () => {
      pending = false;
      if (running) {
        pending = true;
        // The refresh already running is this resume's one refresh. Keep ownership until
        // it settles so a read deferred by a bounce retains its flush.
        resumeRefresh = true;
        return;
      }
      resumeRefresh = true;
      runRefresh(true, false);
    };

    const onVisibilityChange = () => {
      if (document.visibilityState === "hidden") {
        hidden = true;
        clearFallback();
        clearTimeout(cooldownTimer);
        cooldownTimer = undefined;
        return;
      }
      // Already visible, so this event is not a resume and must not flush a read.
      if (!hidden) {
        return;
      }
      // Record the show before the in-flight check. The resume already underway must see
      // the tab as visible when its read settles, and must not start a second read or refresh.
      hidden = false;
      if (resuming) {
        // A read deferred by this bounce belongs to the resume already in flight. Flush it
        // when that resume settles instead of starting another read or refresh here.
        resumeReadPending = true;
        return;
      }
      resuming = true;
      resumeReadPending = false;
      // Flush a deferred read before the one resume refresh. A positive acknowledgement
      // shares that refresh. If the tab is hidden again when the read settles, skip it.
      const pendingFlush = flushRead(true);
      const continueResume = () => {
        if (closed || hidden) {
          resuming = false;
          return;
        }
        resumeAfterVisibility();
      };
      if (pendingFlush !== null) {
        void pendingFlush.finally(continueResume);
        return;
      }
      continueResume();
    };

    document.addEventListener("visibilitychange", onVisibilityChange);
    // Initial overview/doctor load stays active even if the tab opens in the background so first
    // paint and initial view latch succeed; follow-up polling and fallback remain paused until visible.
    runRefresh(false, false);
    // person_mail and mail_to_you refetch immediately, including while hidden. A visible_mail
    // frame in that same burst must not start a second overview. visible_mail
    // itself refetches only while every-message sound is on. It does not start
    // the refresh gap, and it waits when a refresh is already inside that gap
    // or the tab is hidden.
    let mailOverviewAt = 0;
    const stop = connect((frame: WatchFrame) => {
      if (frame.kind === "mail_to_you") {
        toYouFrom.current = orders.current + 1;
      }
      if (frame.kind === "person_mail" || frame.kind === "mail_to_you") {
        mailOverviewAt = Date.now();
        void reloadOverview();
        return;
      }
      if (frame.kind === "visible_mail") {
        if (inboxSoundRef.current !== "all") {
          return;
        }
        if (hidden || running) {
          pending = true;
          return;
        }
        if (mailOverviewAt !== 0 && Date.now() - mailOverviewAt < refreshGap) {
          return;
        }
        if (cooldownTimer !== undefined || Date.now() < earliestRefresh(lastScheduledEnded)) {
          pending = true;
          scheduleCooldown();
          return;
        }
        // The hub sends changed immediately after this frame. That frame
        // refreshes the thread list and the fleet. Starting the gap here
        // would postpone it by the refresh interval. This refetch is only
        // so every-message sound can hear the new mail.
        void reloadOverview();
        return;
      }
      // A kind this script does not know is ignored. An empty kind is one of those.
      if (frame.kind !== "changed") {
        return;
      }
      if (hidden || running) {
        pending = true;
        return;
      }
      if (cooldownTimer !== undefined || Date.now() < earliestRefresh(lastScheduledEnded)) {
        pending = true;
        scheduleCooldown();
        return;
      }
      runRefresh(true, true);
    }, (status) => {
      // A refused session ends the watch; the operator is shown how to sign in again.
      if (status === "unauthorized") {
        onUnauthorized();
        return;
      }
      setStream(status);
    }, { check: () => getSession(undefined, watchSession.current) });
    return () => {
      // A load still in flight lands on a closed view, so it is dropped.
      requests.current++;
      orders.current++;
      closed = true;
      postReadRefresh.current = null;
      clearFallback();
      clearTimeout(cooldownTimer);
      document.removeEventListener("visibilitychange", onVisibilityChange);
      stop();
    };
  }, [connect, flushRead, reload, reloadOverview, refreshGap, revision, onUnauthorized]);

  useEffect(() => {
    if (phase !== "ready") {
      return;
    }
    let ignore = false;
    // Every refresh walks all the pages the operator has opened, from the newest. Reloading the
    // first page alone would let a new thread push one off it into a gap that no page shows,
    // and holding the old cursors would keep stale ones (gap review A15).
    const loadMailbox = async (): Promise<MailboxList | null> => {
      const pages = openedPages.filters === filters ? openedPages.pages : 1;
      const items: ThreadSummary[] = [];
      const seen = new Set<string>();
      let before: string | undefined;
      const sort = effectiveSort === "relevance" ? "relevance" : undefined;
      for (let page = 0; page < pages; page++) {
        // Background startup may finish page 0; defer further paginated requests until visible.
        if (page > 0 && document.visibilityState === "hidden") {
          return null;
        }
        const next = await listThreads({ repository_id: repositoryId, agent: participant, q: query, sort, to_you: toYou ? 1 : undefined, before, limit: 50 });
        for (const item of next.threads) {
          if (!seen.has(item.id)) {
            items.push(item);
            seen.add(item.id);
          }
        }
        before = next.next;
        if (before === undefined || ignore) {
          break;
        }
      }
      return { items, next: before, filters };
    };
    mailboxLoad.current = loadMailbox()
      .then((result) => {
        if (!ignore && result !== null) {
          if (effectiveSort === "relevance" && result.items.length > 0 && !result.items.some((item) => item.match !== undefined)) {
            setSearchSort("newest");
            setNotice(translationRef.current("operator.sortRelevanceUnavailable"));
            setMailbox({ ...result, filters: threadFilters(repositoryId, participant, query, "newest", toYou) });
            setThreadsErrorFilters(null);
            return;
          }
          setMailbox(result);
          setThreadsErrorFilters(null);
        }
      })
      .catch((error: unknown) => {
        if (ignore || isAbort(error)) {
          return;
        }
        if (error instanceof ApiError && (error.status === 403 || error.status === 404)) {
          setMailbox(null);
        }
        setThreadsErrorFilters(filters);
      });
    return () => {
      ignore = true;
    };
  }, [effectiveSort, filters, participant, openedPages, phase, query, repositoryId, threadRevision, toYou]);

  const applyReplySuggestion = useCallback((messages: ThreadMessage[], scope: string, agents: Agent[]) => {
    const fresh = resolveReplySuggestion(messages, member, agents, me, peopleRef.current ?? [], translationRef.current);
    if (fresh !== null) {
      setReplies((current) => current[scope]?.offered === false ? current : { ...current, [scope]: fresh });
    }
  }, [me, member]);

  useEffect(() => {
    if (phase !== "ready" || activeView !== "messages" || openedThread === null) {
      return;
    }
    const { id } = openedThread;
    let ignore = false;
    const request = getThread(id, repositoryId);
    void request
      .then((detail) => {
        if (activeOpening.current !== openedThread) {
          return;
        }
        const highWater = detail.high_water_message_id ?? "";
        const acceptsRead = readRequestedFor.current === openedThread && highWater !== "";
        // A superseded request may still supply an authorized opening's detail.
        // Once a snapshot is shown visibly, superseded responses cannot replace it.
        if (ignore && !acceptsRead) {
          return;
        }
        const messageId = openedThread.link?.messageId;
        if (messageId !== undefined && !detail.messages.some((message) => message.id === messageId)) {
          fallbackUnavailableRef.current();
          return;
        }
        setLoadedThread({ opening: openedThread, detail });
        setThreadLoadError(false);
        // A passive refresh cannot authorize another read or clear this opening's
        // reload hint. An old hub omits the snapshot watermark; never acknowledge it.
        if (!openedThread.restored && !member && unreadForOperator(detail).length > 0 && highWater === "") {
          setReadReloadKey(openingKey(openedThread));
        }
        // Refresh an untouched suggestion together with loaded detail, retaining edited drafts (A14).
        applyReplySuggestion(detail.messages, JSON.stringify([repositoryId, id]), replyAgentsRef.current);
      })
      .catch((error: unknown) => {
        if (!ignore && activeOpening.current === openedThread && !isAbort(error)) {
          if (error instanceof ApiError && error.status === 404) {
            fallbackUnavailableRef.current();
          } else {
            setThreadLoadError(true);
          }
        }
      });
    return () => {
      ignore = true;
    };
  }, [activeView, applyReplySuggestion, phase, repositoryId, openedThread, threadRevision, member]);

  useEffect(() => {
    // Re-resolve an untouched suggestion whenever a member's active-agent directory or the people
    // who can be named change, without re-fetching detail or overwriting an edited draft.
    if ((member || people !== null) && loadedThreadRef.current !== null) {
      applyReplySuggestion(
        loadedThreadRef.current.detail.messages,
        JSON.stringify([repositoryIdRef.current, loadedThreadRef.current.opening.id]),
        replyAgents,
      );
    }
  }, [applyReplySuggestion, member, people, replyAgents]);

  useLayoutEffect(() => {
    if (activeView !== "messages") {
      returnToList.current = false;
      return;
    }
    if (phase !== "ready" || openedThread !== null || !returnToList.current) {
      return;
    }
    const active = document.activeElement;
    if (
      active !== null &&
      active.isConnected &&
      active !== document.body &&
      active !== mainContent.current &&
      !mailboxList.current!.contains(active)
    ) {
      returnToList.current = false;
      return;
    }
    // On phones the list is hidden while reading. Restore focus only after React
    // has made it visible again, otherwise the browser drops the focus request.
    returnToList.current = false;
    const trigger = lastThreadButton.current?.button;
    (trigger?.isConnected ? trigger : listTitle.current)?.focus();
  }, [activeView, listFocusVersion, openedThread, phase]);

  useLayoutEffect(() => {
    if (activeView === "messages" && openedThread !== null && openedThread.link === undefined) {
      readerTitle.current?.focus();
    }
  }, [activeView, openedThread]);

  useLayoutEffect(() => {
    if (activeView !== "messages") {
      focusedReader.current = null;
    } else if (openedThread?.link !== undefined && (loadedThread?.opening === openedThread || threadLoadError)) {
      const element = linkedMessage.current ?? readerTitle.current;
      if (focusedReader.current?.opening !== openedThread || focusedReader.current.element !== element) {
        focusedReader.current = { opening: openedThread, element };
        scrollIntoViewIfSupported(linkedMessage.current);
        element?.focus();
      }
    }
  }, [activeView, loadedThread, openedThread, threadLoadError]);

  const chooseLocale = (next: SupportedLocale) => {
    setLocaleSaving(true);
    setFormError("");
    void updateProfile(session.account, session.account.display_name, next, session.account.correspondence_locale).catch(async (error: unknown) => {
      if (!(error instanceof ApiError) || error.status !== 409) throw error;
      // Without the current profile every other try would meet the same conflict.
      const latest = await getSession(undefined, session);
      setFormError(t("account.displayNameConflict"));
      return latest.account;
    }).then((account) => onSession({ ...session, account })).catch((error: unknown) => {
      if (error instanceof ApiError && error.status === 401) onSignedOut();
      else setFormError(t("localeStatus.saveError"));
    }).finally(() => setLocaleSaving(false));
  };

  const signOut = async () => {
    setSigningOut(true);
    try {
      await logout();
      onSignedOut();
    } catch (error) {
      if (error instanceof ApiError && error.status === 401) onSignedOut();
      else setFormError(t("accountUi.signOutError"));
    } finally {
      setSigningOut(false);
    }
  };

  const closeQuietSettingsOnEscape = (event: KeyboardEvent) => {
    if (event.key !== "Escape" || !quietSettingsOpen) return;
    event.preventDefault();
    setQuietSettingsOpen(false);
    quietSettingsButton.current?.focus();
  };
  const commitSilenceMinutes = () => {
    const next = Number(silenceMinutesDraft);
    if (!Number.isInteger(next) || next < 1) {
      setSilenceMinutesDraft(String(silenceMinutesValue));
      return;
    }
    setSilenceMinutesValue(next);
    try {
      setSilenceMinutes(next);
    } catch {
      // The number stays on screen even when storage rejects it.
    }
  };

  const toggleSound = () => {
    const previous = inboxSoundRef.current;
    const next = cycleSoundMode(previous);
    // Off is only reached by leaving every-message sound, so that is the
    // step that can still have a tone waiting.
    if (previous === "all") {
      clearToneTimers();
    }
    // Only an overview requested after the switch can establish its baseline.
    if (next === "all") {
      heardMail.current = null;
      soundBaselineFrom.current = overviewOrder.current + 1;
      void reloadOverview();
    }
    setInboxSound(next);
    try {
      setSoundMode(next);
      // The click that leaves silence is the gesture that unlocks audio.
      if (previous === "off") {
        playNotificationTone();
      }
    } catch {
      // Storage or audio can be blocked; the button still reflects the choice.
    }
  };

  const submit = async (start: Draft, from: string, keep: (draft: Draft) => void, clear: (sent: Draft) => void) => {
    if (inFlight.current) {
      return;
    }
    // A retry sends what the key was first sent with, repository included (ADR 004), since the
    // hub refuses a key reused for anything else.
    const expired = start.firstTried !== undefined && Date.now() - start.firstTried >= accountRetryWindow;
    if (expired) {
      keep(edited(start, {}));
      setFormError(t("accountUi.retryExpired"));
      return;
    }
    const key = start.key;
    const content = { key, subject: start.subject, body: start.body, reply_to: start.replyTo };
    // People go through a route of their own, so a hub that cannot name them refuses the whole
    // message rather than sending it to the agents alone.
    const request: SendRequest = start.sent !== undefined ? start.sent : start.people.length > 0
      ? { route: "mail", mail: { ...content, repository_id: from, agents: recipientsOf(start.to), people: start.people } }
      : { route: "messages", message: { ...content, to: recipientsOf(start.to), ...(from === "" ? {} : { repository_id: from }) } };
    const draft = { ...start, sent: request, firstTried: start.firstTried ?? Date.now() };
    keep(draft);
    inFlight.current = true;
    setSending(true);
    setFormError("");
    setNotice("");
    try {
      await (request.route === "mail" ? sendMail(request.mail) : sendMessage(request.message));
      clear(draft);
      setNotice(t("operator.sent"));
      setThreadRevision((value) => value + 1);
      void reload();
    } catch (error) {
      if (error instanceof ApiError && error.status === 401) {
        onUnauthorized();
        return;
      }
      // A network failure or a 5xx may have come after the hub stored the message. The draft keeps
      // its key. The console offers a bounded retry; after its window, the draft
      // requires another review with a fresh key. A 4xx is a refusal.
      const ambiguous = !(error instanceof ApiError) || error.status >= 500;
      const uncertain = ambiguous && Date.now() - draft.firstTried < accountRetryWindow;
      setFormError(t(uncertain ? "accountUi.sendUncertain" : "operator.loadError"));
    } finally {
      inFlight.current = false;
      setSending(false);
    }
  };

  const onRevoke = async (fence: number) => {
    setRevoking(fence);
    setFormError("");
    try {
      await revokeClaim(fence);
      void reload();
    } catch (error) {
      if (error instanceof ApiError && error.status === 401) {
        onUnauthorized();
        return;
      }
      setFormError(t("operator.loadError"));
    } finally {
      setRevoking(null);
    }
  };

  const activeAgents = sessions.filter((item) => item.state === "active");
  const activeRepositoryIds = new Set(activeAgents.map((item) => item.repository_id));
  // A host's context of sessions outside git is no project; its agents and mail stay (ADR 034).
  const projects = overview?.repositories.filter((repository) => repository.kind !== "outside") ?? [];
  const visibleProjects = showInactive ? projects : projects.filter((repository) => activeRepositoryIds.has(repository.id));
  const projectNameCounts = new Map<string, number>();
  for (const { name } of projects) {
    projectNameCounts.set(name, (projectNameCounts.get(name) ?? 0) + 1);
  }
  const listedAgents = (search: string, onlyQuiet: boolean) => sessions.filter((item) => {
    if (!(showInactive || item.state === "active")) {
      return false;
    }
    if (onlyQuiet && !quietById.has(item.id)) {
      return false;
    }
    const needle = search.toLowerCase().trim();
    if (needle === "") {
      return true;
    }
    return `${item.name} ${item.host} ${item.client} ${item.branch} ${repositoryName(overview!, item.repository_id, t)}`.toLowerCase().includes(needle);
  });
  const visibleAgents = listedAgents(agentSearch, quietOnly);
  const mailAgentOptions = sessions.filter((item) => showInactive || item.state === "active" || item.name === agent);
  const inactiveControlsProps = {
    inactiveLoading: inactive.loading,
    inactiveError: inactive.error,
    hasMoreInactive: inactive.hasMore,
    onLoadMoreInactive: inactive.loadMore,
    onRetryInactive: inactive.retry,
  };
  const clearThread = (overrides?: Parameters<typeof mailFiltersFor>[0]) => {
    resetThread();
    window.history.replaceState(null, "", routeToHash("messages", mailScope, mailFiltersFor(overrides)));
  };
  const backToThreads = () => {
    resetThread();
    window.history.pushState(null, "", routeToHash("messages", mailScope, mailFiltersFor()));
  };
  const chooseView = (next: ConsoleView) => {
    if (next !== activeView) {
      replyReview.stop();
      composeReview.stop();
      cancelThreadRead();
    }
    setView(next);
    const targetHash = routeToHash(next, mailScope);
    if (window.location.hash !== targetHash) {
      window.history.pushState(null, "", targetHash);
    }
  };
  const openListedThread = (id: string, trigger: HTMLButtonElement, link?: MessageTarget, nextRepositoryId = repositoryId) => {
    returnToList.current = false;
    lastThreadButton.current = { threadId: id, button: trigger };
    setView("messages");
    setNotice("");
    const targetHash = messageTargetToHash(link ?? { threadId: id }, mailScope, mailFiltersFor({ repositoryId: nextRepositoryId }));
    if (window.location.hash !== targetHash) {
      window.history.pushState(null, "", targetHash);
    }
    cancelThreadRead();
    // Each click requests fresh detail, even when the selected ID stays the same.
    const opened: ThreadOpening = link === undefined
      ? { id, generation: ++openingGeneration.current }
      : { id, generation: ++openingGeneration.current, link };
    activeOpening.current = opened;
    readRequestedFor.current = opened;
    setOpenedThread(opened);
    if (id === selectedId && openedThread?.link?.messageId === link?.messageId) {
      if (link !== undefined) {
        const element = linkedMessage.current ?? readerTitle.current;
        focusedReader.current = { opening: opened, element };
        scrollIntoViewIfSupported(linkedMessage.current);
        element?.focus();
      } else {
        readerTitle.current?.focus();
      }
      return;
    }
    // Review is an explicit step in this visit to the draft. Restoring its text must
    // not reopen the send control and pull focus away from the conversation heading.
    replyReview.stop();
    setLoadedThread(null);
    setThreadLoadError(false);
  };
  const openThread = (id: string, trigger: HTMLButtonElement) => openListedThread(id, trigger);
  const openArrivalThread = (id: string, trigger: HTMLButtonElement, repository = "") => {
    repositoryIdRef.current = repository;
    setRepositoryId(repository);
    openListedThread(id, trigger, undefined, repository);
  };
  const openSearchTarget = (target: MessageTarget, trigger: HTMLButtonElement) => openListedThread(target.threadId, trigger, target);
  const openMailbox = (scope: "mine" | "all", onlyToYou = false) => {
    setView("messages");
    setMailScope(scope);
    setToYou(onlyToYou);
    resetThread();
    const targetHash = routeToHash("messages", scope, mailFiltersFor({ mailScope: scope, toYou: onlyToYou }));
    if (window.location.hash !== targetHash) {
      window.history.pushState(null, "", targetHash);
    }
  };
  const markThreadRead = async () => {
    const currentOpening = openedThread!;
    const currentThread = thread!;
    const key = openingKey(currentOpening);
    const highWater = currentThread.high_water_message_id ?? "";
    // Shared mail is acknowledged with the snapshot's watermark. Mail to the reader needs none.
    const shared = unreadCount > 0 && !alreadyAcknowledged;
    if (shared && highWater === "") {
      setReadReloadKey(key);
      if (unreadNamed.length === 0) {
        return;
      }
    }
    setMarkingRead(true);
    setFormError("");
    // The two reads are independent: one that fails does not keep the other from being marked.
    // Both start now, under this session, so that neither can go out under the next one.
    const sharedRead = shared && highWater !== "" ? readThread(currentOpening.id, repositoryId, highWater, unreadShared) : null;
    const namedRead = unreadNamed.length > 0 ? readToYou(currentOpening.id, repositoryId, unreadNamed) : Promise.resolve(0);
    const [sharedResult, namedResult] = await Promise.allSettled([sharedRead ?? Promise.resolve(0), namedRead]);
    // A session that ended meanwhile owns nothing here any more: no refresh, no message.
    if ([sharedResult, namedResult].some((result) => result.status === "rejected" && isAbort(result.reason))) {
      return;
    }
    let read = 0;
    let failed = false;
    if (sharedRead !== null) {
      if (sharedResult.status === "fulfilled") {
        read += sharedResult.value;
        setReadReloadKey(null);
        setAcknowledgedRead({ key, messageIds: new Set(unreadShared) });
      } else if (sharedResult.reason instanceof ApiError && (sharedResult.reason.status === 400 || sharedResult.reason.status === 404)) {
        setReadReloadKey(key);
      } else {
        failed = true;
      }
    }
    if (namedResult.status === "fulfilled") {
      read += namedResult.value;
    } else {
      failed = true;
    }
    if (failed) {
      setFormError(t("operator.loadError"));
    }
    if (read > 0) {
      setThreadRevision((value) => value + 1);
      postReadRefresh.current?.();
    }
    setMarkingRead(false);
  };
  const copyMessageLink = async (target: MessageTarget) => {
    const url = new URL(window.location.pathname, window.location.origin);
    url.hash = messageTargetToHash(target);
    try {
      await navigator.clipboard.writeText(url.href);
      setNotice(t("operator.linkCopied"));
    } catch {
      setNotice(t("operator.linkCopyFailed"));
    }
  };
  const unreadCount = thread === null || member ? 0 : unreadCountForOperator(thread);
  const unreadShared = thread === null || member ? [] : unreadForOperator(thread);
  const unreadNamed = thread === null ? [] : unreadToYou(thread, repositoryId);
  // A read covers the messages it named. Mail a merge adds to the thread has the same watermark.
  const alreadyAcknowledged = openedThread !== null
    && acknowledgedRead?.key === openingKey(openedThread)
    && unreadShared.every((id) => acknowledgedRead.messageIds.has(id));
  const showMarkAsRead = openedThread?.restored === true && ((unreadCount > 0 && !alreadyAcknowledged) || unreadNamed.length > 0);
  const readerStatus = threadLoadError ? t("operator.loadError") : t("message.loading");
  const title = activeView === "messages" ? t(toYou ? "people.mail" : mailScope === "mine" ? "console.myMessages" : "console.allActivity")
    : activeView === "fleet" ? t("console.fleet")
    : activeView === "claims" ? t("console.reservations")
    : activeView === "diagnostics" ? t("console.diagnostics") : activeView === "account" ? t("accountUi.account") : activeView === "access" ? t("access.title") : t("operator.compose");

  return (
    <div className="app-shell operator-console">
      <a className="skip-link" href="#content" onClick={(event) => { event.preventDefault(); document.getElementById("content")!.focus(); }}>
        {t("skipToContent")}
      </a>
      <header className="topbar">
        <a className="brand" href="#/messages" onClick={(event) => { event.preventDefault(); openMailbox("mine"); }}>
          <span className="brand-mark" aria-hidden="true">
            <img src="/iris-rainbow.svg" alt="" className="brand-logo" width="34" height="34" />
          </span>
          <span>
            <strong>{t("appName")}</strong>
          </span>
        </a>
        <div className="topbar-controls">
          <p className={stream === "live" ? "stream-status stream-live" : "stream-status stream-reconnecting"}>
            {t(stream === "live" ? "stream.live" : stream === "reconnecting" ? "stream.reconnecting" : "stream.connecting")}
          </p>
          <LocalePicker disabled={localeSaving} locale={locale} onSelect={chooseLocale} />
          <button type="button" className="account-identity logout-button" onClick={() => chooseView("account")}>{session.account.display_name || session.account.username}</button>
          <button type="button" className="logout-button" disabled={signingOut} onClick={() => void signOut()}>{t(signingOut ? "accountUi.signingOut" : "accountUi.signOut")}</button>
          <button
            type="button"
            className="sound-toggle"
            data-on={inboxSound === "off" ? "no" : "yes"}
            data-mode={inboxSound}
            aria-pressed={inboxSound !== "off"}
            aria-label={t(inboxSound === "off" ? "notificationSoundOff" : inboxSound === "mine" ? "notificationSoundMine" : "notificationSoundAll")}
            onClick={toggleSound}
          >
            {inboxSound === "all" ? "♪♪" : inboxSound === "mine" ? "♪" : "♩"}
          </button>
        </div>
      </header>
      <div className="console-workspace">
        {phase === "ready" && overview !== null ? (
          <aside className="console-sidebar">
            {canCompose ? <button type="button" className="primary-button compose-action" onClick={() => chooseView("compose")}>+ {t("operator.compose")}</button> : null}
            <nav className="console-nav" aria-label={t("navigation")}>
              <button type="button" className="console-nav-item" aria-current={activeView === "messages" && mailScope === "mine" && !toYou ? "page" : undefined} onClick={() => openMailbox("mine")}>
                {t(member ? "accountUi.messages" : "console.myMessages")}<span className="nav-count">{overview.human_unread}</span>
              </button>
              {hubNamesPeople ? <button type="button" className="console-nav-item" aria-current={activeView === "messages" && toYou ? "page" : undefined} onClick={() => openMailbox("mine", true)}>{t("people.mail")}<span className="nav-count">{overview.unread_to_you}</span></button> : null}
              {!member ? <button type="button" className="console-nav-item" aria-current={activeView === "messages" && mailScope === "all" ? "page" : undefined} onClick={() => openMailbox("all")}>{t("console.allActivity")}</button> : null}
              <button type="button" className="console-nav-item" aria-current={activeView === "fleet" ? "page" : undefined} onClick={() => chooseView("fleet")}>{t("console.fleet")}<span className="nav-count">{activeAgents.length}</span></button>
              <button type="button" className="console-nav-item" aria-current={activeView === "claims" ? "page" : undefined} onClick={() => chooseView("claims")}>{t("operator.claims")}<span className="nav-count">{overview.claims.length}</span></button>
              {!member ? <button type="button" className="console-nav-item" aria-current={activeView === "diagnostics" ? "page" : undefined} onClick={() => chooseView("diagnostics")}>{t("console.diagnostics")}</button> : null}
              <button type="button" className="console-nav-item" aria-current={activeView === "account" ? "page" : undefined} onClick={() => chooseView("account")}>{t("accountUi.account")}</button>
              {session.account.role === "operator" ? <button type="button" className="console-nav-item" aria-current={activeView === "access" ? "page" : undefined} onClick={() => chooseView("access")}>{t("access.title")}</button> : null}
            </nav>
          </aside>
        ) : null}
      <main id="content" ref={mainContent} tabIndex={-1} className="content console-content" data-view={activeView}>
        {arrival === null && toYouArrival === null ? null : (
          <div className="mail-arrival" role="status" aria-live="polite">
            {toYouArrival === null ? null : <>
              <p>{t("people.toYou")}: <MailArrival sender={toYouArrival.person} count={1} author={toYouArrival.connector
                ? <SharedAuthor person={toYouArrival.person} sender={toYouArrival.connector} locale={undefined} />
                : <bdi>{toYouArrival.person}</bdi>} /></p>
              {toYouArrival.threadId ? <button type="button" className="secondary-button" onClick={(event) => openArrivalThread(toYouArrival.threadId!, event.currentTarget, toYouArrival.repositoryId)}>{t("arrival.open")}</button> : null}
            </>}
            {arrival === null ? null : <p><MailArrival sender={arrival.sender} label={arrival.label} count={arrival.count} /></p>}
            {arrival?.threadId ? <button type="button" className="secondary-button" onClick={(event) => openArrivalThread(arrival.threadId!, event.currentTarget)}>{t("arrival.open")}</button> : null}
          </div>
        )}
        {phase === "loading" ? <p className="state-panel">{t("inbox.loading")}</p> : null}
        {phase === "error" ? (
          <div className="state-panel state-error" role="alert">
            <p>{t("operator.loadError")}</p>
            <button type="button" className="primary-button" onClick={() => setRevision((value) => value + 1)}>
              {t("operator.retry")}
            </button>
          </div>
        ) : null}
        {phase === "ready" && overview !== null ? (
          <>
            {activeView !== "account" && activeView !== "access" ? <header className="console-heading">
              <div><p className="console-kicker">{t("appName")}</p><h1>{member && activeView === "messages" && !toYou ? t("accountUi.messages") : title}</h1>
                <p>{activeView === "messages" ? t(toYou ? "people.notPrivate" : "accountUi.sharedMail") : activeView === "fleet" ? t("console.fleetHint") : activeView === "compose" ? t("console.composeHint") : null}</p>
              </div>
              {activeView === "fleet" ? (
                <>
                  <button
                    ref={quietSettingsButton}
                    type="button"
                    className="quiet-settings-trigger"
                    aria-expanded={quietSettingsOpen}
                    aria-controls={quietSettingsId}
                    onClick={() => setQuietSettingsOpen((open) => !open)}
                    onKeyDown={closeQuietSettingsOnEscape}
                  >
                    {t("silence.settings")}
                  </button>
                  {quietSettingsOpen ? (
                    <div id={quietSettingsId} className="quiet-settings-panel">
                      <label className="quiet-after">
                        {t("silence.after")}
                        <input
                          type="number"
                          min={1}
                          step={1}
                          value={silenceMinutesDraft}
                          aria-label={t("silence.minutes")}
                          onChange={(event) => setSilenceMinutesDraft(event.target.value)}
                          onBlur={commitSilenceMinutes}
                          onKeyDown={(event) => {
                            if (event.key === "Enter") {
                              event.preventDefault();
                              commitSilenceMinutes();
                            }
                            closeQuietSettingsOnEscape(event);
                          }}
                        />
                        <span aria-hidden="true">{t("silence.unit")}</span>
                      </label>
                      <h2>{t("silence.measures")}</h2>
                      <p>{t("silence.measuresBody")}</p>
                    </div>
                  ) : null}
                </>
              ) : null}
            </header> : null}
            <div className="console-notices">
              {member && overview.repositories.length === 0 ? <p role="status">{t("accountUi.noRepositories")}</p> : null}
              {notice.length > 0 ? <p id={noticeId} role="status">{notice}</p> : null}
              {formError.length > 0 ? <p role="alert">{formError}</p> : null}
            </div>
            <div hidden={activeView !== "messages"} className="console-view">
              <div className="console-stats">
                <button type="button" className="console-stat" onClick={() => openMailbox("mine")}><span>{t("console.unread")}</span><strong>{overview.human_unread}</strong></button>
                <button type="button" className="console-stat" onClick={() => chooseView("fleet")}><span>{t("console.active")}</span><strong>{activeAgents.length}</strong></button>
                <button type="button" className="console-stat" onClick={() => chooseView("claims")}><span>{t("console.reservations")}</span><strong>{overview.claims.length}</strong></button>
              </div>
              <DeliveryProblems repositoryId={repositoryId} revision={threadRevision} onOpenThread={openThread} />
              <section id="threads" aria-label={t("operator.threads")}>
                <form className="search-form mail-filters" onSubmit={(event) => {
                  event.preventDefault();
                  const nextSort = searchDraft.trim() === "" ? "newest" : searchSort;
                  if (nextSort !== searchSort) {
                    setSearchSort(nextSort);
                  }
                  setQuery(searchDraft);
                  clearThread({ q: searchDraft, sort: nextSort });
                }}>
                  <label>{t("operator.search")}<input id="iris-mail-search" name="q" type="search" value={searchDraft} onChange={(event) => setSearchDraft(event.target.value)} /></label>
                  <label>{t("operator.repository")}
                    <select id="iris-mail-repository" name="repository_id" value={repositoryId} onChange={(event) => { setRepositoryId(event.target.value); clearThread({ repositoryId: event.target.value }); }}>
                      <option value="">{t("operator.all")}</option>
                      {overview.repositories.map((repository) => <option key={repository.id} value={repository.id}>{recordChoice(repository, overview.repositories, t)}</option>)}
                    </select>
                  </label>
                  {isSearch ? <label>{t("operator.searchSort")}
                    <select id="iris-mail-sort" name="sort" value={searchSort} onChange={(event) => {
                      const nextSort = event.target.value as SearchSort;
                      setNotice("");
                      setSearchSort(nextSort);
                      clearThread({ sort: nextSort });
                    }}>
                      <option value="newest">{t("operator.sortNewest")}</option>
                      <option value="relevance">{t("operator.sortRelevance")}</option>
                    </select>
                  </label> : null}
                  {mailScope === "all" ? <label>{t("operator.agent")}
                    <select id="iris-mail-agent" name="agent" value={agent} onChange={(event) => { setAgent(event.target.value); clearThread({ agent: event.target.value }); }}>
                      <option value="">{t("operator.all")}</option>
                      {mailAgentOptions.map((item) => <option key={item.id} value={item.name}>{item.name}</option>)}
                      {agent !== "" && !mailAgentOptions.some((item) => item.name === agent) ? <option value={agent}>{agent}</option> : null}
                    </select>
                  </label> : null}
                  {mailScope === "all" ? <label><input id="iris-mail-show-inactive" name="mail_show_inactive" type="checkbox" checked={showInactive} onChange={(event) => setShowInactive(event.target.checked)} />{t("console.showInactive")}</label> : null}
                  {mailScope === "all" && showInactive ? (
                    <InactiveAgentsControls
                      loading={inactive.loading}
                      error={inactive.error}
                      hasMore={inactive.hasMore}
                      onLoadMore={inactive.loadMore}
                      onRetry={inactive.retry}
                    />
                  ) : null}
                  <button type="submit" className="primary-button">{t("search.submit")}</button>
                </form>
                <div className="mailbox-layout" data-reading={selectedId !== null ? "yes" : "no"}>
                  <div ref={mailboxList} className="mailbox-list">
                    <div className="panel-heading"><h2 ref={listTitle} tabIndex={-1} aria-describedby={notice.length > 0 ? noticeId : undefined}>{t(isSearch ? "operator.messageSearchResults" : "operator.threads")}</h2></div>
                    {threadsError ? <p role="alert">{t("operator.loadError")}</p> : null}
                    {loadingMailbox ? <p className="state-panel" role="status">{t("inbox.loading")}</p> : null}
                    {/* Search results, or their empty state, are announced once they arrive; the inbox is not. */}
                    <div className="thread-list" aria-busy={loadingMailbox} aria-live={isSearch ? "polite" : undefined}>
                      {mailbox === null ? null : (
                        <>
                          {mailbox.items.length === 0 ? <div className="thread-empty"><h3>{t(isSearch ? "operator.emptyMessageSearch" : mailScope === "mine" && !toYou && repositoryId === "" ? "console.emptyInbox" : "operator.emptyThreads")}</h3>{!isSearch && !toYou ? <p>{t("console.emptyHint")}</p> : null}</div> : (
                            <ul className="message-list">
                              {mailbox.items.map((item) => <li key={item.id}>
                                <button type="button" className="thread-row" aria-current={item.id === selectedId ? "true" : undefined} data-unread={item.unread > 0 || item.to_you?.unread ? "yes" : "no"} onClick={(event) => {
                                  if (!isSearch) {
                                    openThread(item.id, event.currentTarget);
                                  } else {
                                    openSearchTarget(item.match !== undefined ? { threadId: item.id, messageId: item.match.message_id } : { threadId: item.id }, event.currentTarget);
                                  }
                                }}>
                                  <span className="thread-row-top"><strong>{item.subject}</strong><time dateTime={item.last_at}>{formatWhen(item.last_at, i18n.language)}</time></span>
                                  <span className="thread-participants">{item.participants.map((name, index) => <Fragment key={name}>{index > 0 ? ", " : null}<AgentName name={name} label={item.participant_labels?.[name]} /></Fragment>)}{item.authors?.map((author) => <Fragment key={JSON.stringify([author.sender_account_id, author.sender_username, author.sender_display_name, author.sender_correspondence_locale ?? null])}>{" "}<span className="thread-author">· <bdi>{author.sender_display_name || author.sender_username}</bdi>{author.sender_correspondence_locale ? t("accountUi.correspondenceLabel", { locale: author.sender_correspondence_locale }) : ""}</span></Fragment>)}{item.people === undefined ? null : <span className="thread-people"> · {t("message.to")}: {item.people.map((person, index) => <Fragment key={person.id}>{index > 0 ? ", " : null}<bdi>{personName(person)}</bdi></Fragment>)}</span>}</span>
                                  {item.match !== undefined ? (
                                    <span className="thread-match">
                                      <span className="thread-match-meta">
                                        <span>{item.match.sender_account_id ? <SharedAuthor person={item.match.sender_display_name || item.match.sender_username} sender={item.match.sender_connector ?? item.match.sender} locale={item.match.sender_correspondence_locale} /> : <AgentName name={item.match.sender} label={item.participant_labels?.[item.match.sender]} />}</span>
                                        <time dateTime={item.match.created_at}>{formatWhen(item.match.created_at, i18n.language)}</time>
                                      </span>
                                      <span className="message-search-snippet" dir="auto">{item.match.snippet}</span>
                                    </span>
                                  ) : null}
                                  <span className="thread-row-bottom"><span>{t("inbox.count", { count: item.count })}</span>{item.to_you === undefined ? null : <span data-unread={item.to_you.unread > 0 ? "yes" : "no"}>{t("people.toYou")}: {t("operator.unread", { count: item.to_you.unread })}</span>}<span data-unread={item.unread > 0 ? "yes" : "no"}>{t("operator.unread", { count: item.unread })}</span></span>
                                  <span className="sr-only">{t("operator.openThread", { subject: item.subject })}</span>
                                </button>
                              </li>)}
                            </ul>
                          )}
                          {mailbox.next !== undefined ? <button type="button" className="back-link" onClick={() => {
                            setOpenedPages((opened) => ({ filters, pages: opened.filters === filters ? opened.pages + 1 : 2 }));
                          }}>{t(!isSearch ? "operator.olderThreads" : effectiveSort === "relevance" ? "operator.moreMessageResults" : "operator.olderMessageResults")}</button> : null}
                        </>
                      )}
                    </div>
                  </div>
                  {selectedId === null ? <div className="thread-empty"><h2>{t("console.selectThread")}</h2><p>{t("console.selectHint")}</p></div> : (
                    <article className="message-detail thread-reader" aria-labelledby="thread-title" aria-busy={thread === null && !threadLoadError}>
                      <button type="button" className="back-link reader-back" onClick={backToThreads}>{t("operator.back")}</button>
                      <header className="page-heading">
                        <h2 id="thread-title" tabIndex={-1} ref={readerTitle} aria-live="polite">{thread === null ? readerStatus : thread.messages[0]?.subject ?? thread.id}</h2>
                        {thread !== null ? (
                          <div className="thread-reader-actions">
                            {showMarkAsRead ? (
                              <>
                                {unreadCount > 0 && !alreadyAcknowledged ? <span className="thread-unread-state">{t("operator.unread", { count: unreadCount })}</span> : null}
                                {unreadNamed.length > 0 ? <span className="thread-unread-state">{t("people.toYou")}: {t("operator.unread", { count: unreadNamed.length })}</span> : null}
                                <button type="button" className="back-link" disabled={markingRead} onClick={() => void markThreadRead()}>
                                  {t(markingRead ? "operator.markingRead" : "operator.markAsRead")}
                                </button>
                              </>
                            ) : null}
                            <button type="button" className="back-link" onClick={() => void copyMessageLink({ threadId: thread.id })}>{t("operator.copyThreadLink")}</button>
                          </div>
                        ) : null}
                      </header>
                      {threadLoadError ? <div className="state-panel"><p role="alert">{readerStatus}</p><button type="button" onClick={() => { readerTitle.current?.focus(); setThreadLoadError(false); setThreadRevision((value) => value + 1); }}>{t("operator.retry")}</button></div> : null}
                      {showReadReload ? <p role="alert">{t("operator.readReload")}</p> : null}
                      {thread !== null ? <>
                  {thread.messages.map((message, index) => (
                    <article key={message.id} className="thread-message"
                      data-linked-message={openedThread?.link?.messageId === message.id ? "yes" : undefined}
                      tabIndex={-1}
                      ref={openedThread?.link?.messageId === message.id ? linkedMessage : undefined}
                    >
                      <header>
                        <strong id={`message-${message.id}-sender`}>{message.sender_account_id ? <SharedAuthor person={message.sender_display_name || message.sender_username} sender={message.sender_connector ?? message.sender} locale={message.sender_correspondence_locale} /> : <AgentName name={message.sender} label={message.sender_label} />}</strong>
                        {overview !== null && message.repository_id !== undefined && message.repository_id !== repositoryId ? (
                          <span className="message-repository">{repositoryName(overview, message.repository_id, t)}</span>
                        ) : null}
                        {message.recipients.length > 0 || message.people !== undefined ? <small>
                          {t("message.to")}: {message.recipients.map((recipient, index) => <Fragment key={recipient.name}>{index > 0 ? ", " : null}<AgentName name={recipient.name} label={recipient.label} /> ({recipient.duplicate_of ? <Isolated values={{ name: recipient.duplicate_of }} text={(slots) => t("operator.deliveryDuplicate", { state: consoleLabel("delivery", recipient.state, t), ...slots })} /> : consoleLabel("delivery", recipient.state, t)})</Fragment>)}{message.people?.map((person, index) => <Fragment key={person.id}>{index > 0 || message.recipients.length > 0 ? ", " : null}{person.id === me ? <Isolated values={{ name: personName(person) }} text={(slots) => t("people.you", slots)} /> : <bdi>{personName(person)}</bdi>}</Fragment>)}
                        </small> : null}
                        {message.to_you === undefined ? null : <span className="message-repository">{t("people.toYou")}</span>}
                        <time id={`message-${message.id}-time`} dateTime={message.created_at}>{formatWhen(message.created_at, i18n.language)}</time>
                        {/* Each copy button is named after its message's sender and time, not only "Copy message link". */}
                        <button type="button" className="back-link" id={`message-${message.id}-copy`}
                          aria-labelledby={`message-${message.id}-copy message-${message.id}-sender message-${message.id}-time`}
                          onClick={() => void copyMessageLink({ threadId: thread.id, messageId: message.id })}>{t("operator.copyMessageLink")}</button>
                      </header>
                      {showReplySubject(message, index, thread.messages[0]?.subject) ? (
                        <p className="thread-message-subject" dir="auto">{message.subject}</p>
                      ) : null}
                      {message.body !== "" ? <MessageBody body={message.body} /> : null}
                      {thread.vote?.vote_id === message.id ? <VoteResult vote={thread.vote} /> : null}
                    </article>
                  ))}
                  {replyFormVisible ? <form
                    className="search-form"
                    onSubmit={(event) => {
                      event.preventDefault();
                      if (replySendable) {
                        replyReview.start();
                      }
                    }}
                  >
                    <h3>{t("operator.reply")}</h3>
                    {member ? <RecipientPicker agents={recipientAgents} scopes={outsideScopes} selected={replyRecipients} allowHuman={false} describedBy="iris-reply-recipient-count" onChange={(ids) => setReply(edited(reply, { to: ids.join(", ") }))} showInactive={replyInactive} searchQuery={replySearch} onInactiveChange={setReplyInactive} onSearchChange={setReplySearch} {...inactiveControlsProps} /> : <label>
                      {t("operator.recipients")}
                      <input id="iris-reply-to" name="reply_to" aria-describedby="iris-reply-recipient-count" value={reply.to} onChange={(event) => setReply(edited(reply, { to: event.target.value }))} />
                    </label>}
                    {hubNamesPeople ? <PeoplePicker repositoryId={peopleRepository} people={people} failed={peopleFailed} me={me} selected={reply.people} describedBy="iris-reply-recipient-count" onChange={(ids) => setReply(edited(reply, { people: ids }))} /> : null}
                    <RecipientCount id="iris-reply-recipient-count" count={replyRecipients.length + reply.people.length} />
                    <label>
                      {t("operator.subject")}
                      <input id="iris-reply-subject" name="reply_subject" value={reply.subject} onChange={(event) => setReply(edited(reply, { subject: event.target.value }))} />
                    </label>
                    <SubjectSize subject={reply.subject} />
                    <DraftBody value={reply.body} onChange={(body) => setReply(edited(reply, { body }))} />
                    <p>{t("markdown.byteCount", { count: byteLength(reply.body), maximum: maximumBodyBytes })}</p>
                    <DraftReview
                      review={replyReview}
                      recipients={namedRecipients(replyRecipients)}
                      people={peopleNamed(reply.people)}
                      from={replyFrom === "" ? undefined : repositoryName(overview, replyFrom, t)}
                      subject={reply.subject}
                      body={reply.body}
                      sendable={replySendable}
                      blockedBy={replyRecipients.length + reply.people.length > maximumRecipients ? "iris-reply-recipient-count" : undefined}
                      sending={sending}
                      sendLabel={t("operator.reply")}
                      onSend={() =>
                        void submit(reply, replyOrigin, setReply, (sent) => {
                          // Only this send's unchanged draft is finished. A different thread,
                          // or words typed while sending, must survive its completion.
                          const cleared = { ...edited(sent, { body: "" }), offered: true };
                          setReplies((current) => Object.fromEntries(Object.entries(current).map(
                            ([scope, draft]) => [scope, draft.key === sent.key ? cleared : draft],
                          )));
                        })
                      }
                    />
                  </form> : null}
                      </> : null}
                    </article>
                  )}
                </div>
              </section>
            </div>
            {!member ? <div hidden={activeView !== "diagnostics"} className="console-view">
            <section id="overview" className="panel" aria-labelledby="clients-title">
              <div className="panel-heading">
                <h2 id="clients-title">{t("operator.doctorTitle")}</h2>
                <button type="button" className="primary-button" onClick={() => void reload()}>
                  {t("operator.doctorReload")}
                </button>
              </div>
              <p>{t("operator.doctorHint", { command: "iris doctor" })}</p>
              {doctor === null || doctor.hosts.length === 0 ? (
                <p className="state-panel">{t("operator.doctorMissing", { command: "iris doctor" })}</p>
              ) : (
                doctor.hosts.map((report) => <HostReport key={report.host} report={report} />)
              )}
              {waiting ? (
                <p className="state-panel" role="status">
                  {t("operator.waiting")}
                </p>
              ) : null}
            </section>
            </div> : null}
            <div hidden={activeView !== "fleet"} className="console-view">
            <div className="fleet-toolbar">
              <label><input id="iris-fleet-show-inactive" name="fleet_show_inactive" type="checkbox" aria-controls="iris-fleet-repositories iris-fleet-agents" checked={showInactive} onChange={(event) => setShowInactive(event.target.checked)} />{t("console.showInactive")}</label>
            </div>
            <div className="content-grid fleet-grid">
              <section id="iris-fleet-agents" aria-labelledby="iris-fleet-agents-title" className="panel">
                <div className="panel-heading">
                  <h2 id="iris-fleet-agents-title">{t("operator.agents")}</h2>
                </div>
                <div className="fleet-toolbar">
                  <label>{t("console.findAgent")}<input id="iris-fleet-search" name="fleet_search" type="search" value={agentSearch} onChange={(event) => {
                    const next = event.target.value;
                    setAgentSearch(next);
                    setFleetAnnouncement(t("silence.results", { count: listedAgents(next, quietOnly).length }));
                  }} /></label>
                  <button type="button" className="quiet-chip" aria-pressed={quietOnly} onClick={() => {
                    const next = !quietOnly;
                    setQuietOnly(next);
                    setFleetAnnouncement(t("silence.results", { count: listedAgents(agentSearch, next).length }));
                  }}>{t("silence.chip", { count: quietById.size })}</button>
                </div>
                {fleetAnnouncement === "" ? null : <p className="sr-only" role="status" aria-live="polite">{fleetAnnouncement}</p>}
                {visibleAgents.length === 0 ? <p>{t("console.noAgentMatch")}</p> : (
                  <table className="stack-table agents-table">
                    <caption className="sr-only">{t("operator.agents")}</caption>
                    <thead>
                      <tr>
                        <th scope="col">{t("operator.agent")}</th>
                        <th scope="col">{t("operator.detail")}</th>
                        <th scope="col">{t("operator.repository")}</th>
                        <th scope="col">{t("operator.sessionActivity")}</th>
                        {!member ? <th scope="col">{t("operator.hostDoctor")}</th> : null}
                      </tr>
                    </thead>
                    <tbody>
                      {visibleAgents.map((item: Agent) => {
                        const hostDoctor = hostDoctorOf(doctor, item);
                        return (
                          <tr key={item.id}>
                            <th scope="row"><AgentName name={item.name} label={item.label} /></th>
                            <td>
                              {item.host} · {item.client} · {consoleLabel("session", item.state, t)}<br />{item.branch}
                              {!member ? (
                                <details className="agent-presence-details">
                                  <summary aria-label={`${t("presence.label")}, ${t("presence.tone")}: ${item.name}`}>{t("presence.label")} · {t("presence.tone")}</summary>
                                  <AgentPresenceForm agent={item} onUnauthorized={onUnauthorized} onSaved={() => { void reload(); inactive.reload(); }} />
                                </details>
                              ) : null}
                            </td>
                            <td>{repositoryName(overview, item.repository_id, t)}</td>
                            <td><SessionActivity agent={item} quietMinutes={quietById.get(item.id)?.quietMinutes} /></td>
                            {!member ? <HostDoctorCell entry={hostDoctor} /> : null}
                          </tr>
                        );
                      })}
                    </tbody>
                  </table>
                )}
                {showInactive ? (
                  <InactiveAgentsControls
                    loading={inactive.loading}
                    error={inactive.error}
                    hasMore={inactive.hasMore}
                    onLoadMore={inactive.loadMore}
                    onRetry={inactive.retry}
                  />
                ) : null}
              </section>
              <section id="iris-fleet-repositories" aria-labelledby="iris-fleet-repositories-title" className="panel">
                <div className="panel-heading">
                  <h2 id="iris-fleet-repositories-title">{t("operator.repositories")}</h2>
                  <span>{visibleProjects.length} / {projects.length}</span>
                </div>
                {projects.length === 0 ? <p>{t("operator.none")}</p> : null}
                {visibleProjects.length > 0 ? (
                  <table className="stack-table">
                    <caption className="sr-only">{t("operator.repositories")}</caption>
                    <thead>
                      <tr>
                        <th scope="col">{t("operator.repository")}</th>
                        <th scope="col">{t("operator.detail")}</th>
                      </tr>
                    </thead>
                    <tbody>
                      {visibleProjects.map((repository) => (
                        <tr key={repository.id}>
                          <th scope="row">{repository.name}{projectNameCounts.get(repository.name) !== 1 ? <> · <code>{repository.id}</code></> : null}</th>
                          <td>
                            <ClaimScopeLine scope={repository.claim_auto_scope} />
                            <RepositoryDetails repository={repository} />
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                ) : null}
              </section>
            </div>
            </div>
            <div hidden={activeView !== "claims"} className="console-view">
              <ClaimsPanel
                claims={overview.claims}
                repositories={overview.repositories}
                revoking={revoking}
                onRevoke={(fence) => void onRevoke(fence)}
                canRevoke={!member}
              />

            </div>
            {canCompose ? <section id="compose" hidden={activeView !== "compose"} className="panel console-view" aria-labelledby="compose-title">
              <div className="panel-heading">
                <h2 id="compose-title">{t("operator.compose")}</h2>
              </div>
              <form
                className="search-form"
                onSubmit={(event) => {
                  event.preventDefault();
                  if (composeSendable) {
                    composeReview.start();
                  }
                }}
              >
                <label>{t("console.composeRepository")}
                  <select id="iris-compose-repository" name="compose_repository_id" value={composeRepository} onChange={(event) => editCompose({ origin: event.target.value })}>
                    {!member ? <option value="">{t("console.automaticRepository")}</option> : null}
                    {(member ? writableRepositories : overview.repositories).map((repository) => <option key={repository.id} value={repository.id}>{recordChoice(repository, overview.repositories, t)}</option>)}
                  </select>
                </label>
                <RecipientPicker agents={recipientAgents} scopes={outsideScopes} allowHuman={!member} selected={composeRecipients} describedBy="iris-compose-recipient-count" onChange={(ids) => editCompose({ to: ids.join(", ") })} showInactive={composeInactive} searchQuery={composeSearch} onInactiveChange={setComposeInactive} onSearchChange={setComposeSearch} {...inactiveControlsProps} />
                {hubNamesPeople ? <PeoplePicker repositoryId={composeRepository} people={people} failed={peopleFailed} me={me} selected={compose.people} describedBy="iris-compose-recipient-count" onChange={(ids) => editCompose({ people: ids })} /> : null}
                <RecipientCount id="iris-compose-recipient-count" count={composeRecipients.length + compose.people.length} />
                <label>
                  {t("operator.subject")}
                  <input id="iris-compose-subject" name="compose_subject" value={compose.subject} onChange={(event) => editCompose({ subject: event.target.value })} />
                </label>
                <SubjectSize subject={compose.subject} />
                <DraftBody value={compose.body} onChange={(body) => editCompose({ body })} />
                <p>{t("markdown.byteCount", { count: byteLength(compose.body), maximum: maximumBodyBytes })}</p>
                <DraftReview
                  review={composeReview}
                  recipients={namedRecipients(composeRecipients)}
                  people={peopleNamed(compose.people)}
                  from={composeFrom === "" ? t("console.automaticRepository") : repositoryName(overview, composeFrom, t)}
                  subject={compose.subject}
                  body={compose.body}
                  sendable={composeSendable}
                  blockedBy={composeRecipients.length + compose.people.length > maximumRecipients ? "iris-compose-recipient-count" : undefined}
                  sending={sending}
                  sendLabel={t("operator.send")}
                  onSend={() => void submit(compose, composeRepository, setCompose, (sent) => {
                    // A blank draft goes from the mailbox's repository until it is written.
                    const cleared = newDraft();
                    setCompose((current) => current.key === sent.key ? cleared : current);
                  })}
                />
              </form>
            </section> : null}
            {session.account.role === "operator" && activeView === "access" ? <AccessPanel session={session} repositories={overview.repositories} onSignedOut={onSignedOut} /> : null}
          </>
        ) : null}
        {/* This page needs nothing from the overview, so it stays when a refresh fails. A secret that the hub shows only once would be lost with it. */}
        {overview !== null && activeView === "account" ? <Account session={session} onSession={onSession} onSignedOut={onSignedOut} /> : null}
      </main>
      </div>
    </div>
  );
}
