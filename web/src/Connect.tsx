import { useEffect, useId, useState } from "react";
import { useTranslation } from "react-i18next";

import { ApiError, getOverview, type Repository } from "./api";
import { decideConnectorRequest, getConnectorRequest, type AccountSession, type ConnectorConsent } from "./accountApi";
import { callbackHost } from "./callbackHost";
import { loadLocale } from "./i18n";
import { isSupportedLocale } from "./preferences";
import { recordName } from "./recordName";
import { Isolated } from "./SharedAuthor";
import { useScrollTabStop } from "./useScrollTabStop";
import "./account.css";

const scopeKeys: Record<string, string> = {
  "iris.read": "connect.scopeRead",
  offline_access: "connect.scopeOffline",
};

const checkboxScopes = new Set(["iris.send", "iris.people", "iris.handoffs.read", "iris.handoffs.update", "iris.mark_read", "iris.operate", "iris.access"]);

type Loaded =
  | { kind: "loading" }
  | { kind: "ready"; consent: ConnectorConsent; repositories: Repository[] }
  | { kind: "expired" }
  | { kind: "failed" }
  | { kind: "disabled" };

function failure(error: unknown): Loaded {
  return error instanceof ApiError && error.status === 404 ? { kind: "expired" } : { kind: "failed" };
}

/** A list longer than this starts closed, so Approve and Deny stay near. */
const openListLimit = 5;

/** Where a repository is, to tell it from others with its name. Hosts report it, so it proves nothing. */
function repositoryPlace(repository: Repository): string {
  if (repository.place !== undefined) return repository.place;
  for (const prefix of ["remote:", "local:"]) {
    const alias = repository.aliases?.find((item) => item.startsWith(prefix));
    if (alias !== undefined) return alias.slice(prefix.length);
  }
  return "";
}

/** A counted list that a person can open. `all` is every repository on the page, to find repeated names. */
function RepositoryList({ title, repositories, all }: { title: string; repositories: Repository[]; all: Repository[] }) {
  const { t } = useTranslation();
  const listId = useId();
  const { ref, tabStop } = useScrollTabStop<HTMLUListElement>();
  const [open, setOpen] = useState(repositories.length <= openListLimit);
  const label = `${title} (${repositories.length})`;
  if (repositories.length === 0) return <div className="iris-connect-repositories"><h2>{label}</h2></div>;
  return <div className="iris-connect-repositories">
    <h2><button type="button" aria-expanded={open} aria-controls={listId} onClick={() => setOpen(!open)}>{label}</button></h2>
    {/* The list scrolls within the page, so the keyboard must be able to reach it. */}
    <ul id={listId} ref={ref} hidden={!open} tabIndex={tabStop} aria-label={title}>{repositories.map((repository) => {
      const name = recordName(repository, t);
      const repeated = all.filter((other) => recordName(other, t) === name).length > 1;
      // The name and the place are untrusted text: bdi keeps their writing direction from reordering
      // what is around them. Names can look the same without being equal, so every row shows the
      // hub's own ID.
      return <li key={repository.id}>
        <bdi>{name}</bdi>{" "}
        <small><code>{repository.id.slice(0, 11)}</code>{repeated ? <> <bdi>{repositoryPlace(repository)}</bdi></> : null}</small>
      </li>;
    })}</ul>
  </div>;
}

/**
 * The consent page for a remote MCP connector (ADR 045). Approve and Deny are console API calls,
 * and the page then navigates to the callback URL the hub returns, so the console's CSP keeps
 * form-action 'none'. The hub, not this page, decides what the connector may do.
 */
export default function Connect({ request, session, onDone }: { request: string; session: AccountSession; onDone: () => void }) {
  const { t } = useTranslation();
  // A hub without --connectors refuses the consent API, so the page does not ask it.
  const enabled = session.connectors === true;
  const [loaded, setLoaded] = useState<Loaded>(enabled ? { kind: "loading" } : { kind: "disabled" });
  const [attempt, setAttempt] = useState(0);
  const [deciding, setDeciding] = useState(false);
  const [decisionFailed, setDecisionFailed] = useState(false);
  // People need sending, and handoff updates need reading. A change of the first box empties the second,
  // so a right that the person took back never returns without its own tick.
  const [allowSend, setAllowSend] = useState(false);
  const [allowPeople, setAllowPeople] = useState(false);
  const [allowHandoffsRead, setAllowHandoffsRead] = useState(false);
  const [allowHandoffsUpdate, setAllowHandoffsUpdate] = useState(false);
  const [allowMarkRead, setAllowMarkRead] = useState(false);
  const [allowOperate, setAllowOperate] = useState(false);
  const [allowAccess, setAllowAccess] = useState(false);
  const [badCallback, setBadCallback] = useState(false);
  const isOperator = session.account.role === "operator";

  useEffect(() => {
    void loadLocale(isSupportedLocale(session.account.ui_locale) ? session.account.ui_locale : "en");
  }, [session]);

  useEffect(() => {
    if (!enabled) return;
    const controller = new AbortController();
    Promise.all([getConnectorRequest(request, controller.signal), getOverview({ compact: true, signal: controller.signal })]).then(
      ([consent, overview]) => setLoaded({ kind: "ready", consent, repositories: overview.repositories }),
      (error: unknown) => {
        if (!controller.signal.aborted) setLoaded(failure(error));
      },
    );
    return () => controller.abort();
  }, [enabled, request, attempt]);

  const decide = async (approve: boolean, redirectURI: string) => {
    setDeciding(true);
    setDecisionFailed(false);
    try {
      const callback = await decideConnectorRequest(request, approve, {
        allowSend,
        allowPeople,
        allowHandoffsRead,
        allowHandoffsUpdate,
        allowMarkRead,
        allowOperate: isOperator && allowOperate,
        allowAccess: isOperator && allowAccess,
      });
      try {
        const target = new URL(callback);
        const registered = new URL(redirectURI);
        if (target.protocol === "https:" && target.origin === registered.origin && target.pathname === registered.pathname) {
          window.location.assign(target.href);
          return;
        }
      } catch {
        // The decision was recorded, but the callback URL could not be opened.
      }
      setBadCallback(true);
    } catch (error) {
      setDeciding(false);
      const next = failure(error);
      if (next.kind === "expired") setLoaded(next);
      else setDecisionFailed(true);
    }
  };

  /** Whether a box shown on the page is empty. */
  const unticked = (scopes: string[]) =>
    (scopes.includes("iris.send") && !allowSend) ||
    (scopes.includes("iris.people") && !allowPeople) ||
    (scopes.includes("iris.handoffs.read") && !allowHandoffsRead) ||
    (scopes.includes("iris.handoffs.update") && !allowHandoffsUpdate) ||
    (scopes.includes("iris.mark_read") && !allowMarkRead) ||
    (isOperator && scopes.includes("iris.operate") && !allowOperate) ||
    (isOperator && scopes.includes("iris.access") && !allowAccess);

  const { display_name: displayName, username } = session.account;
  const host = loaded.kind === "ready" ? callbackHost(loaded.consent.redirect_uri) : null;
  // The display name is isolated on its own too, so a direction control in it cannot move the username.
  const account = displayName ? <><bdi>{displayName}</bdi> ({username})</> : username;
  return <main className="content">
    <section className="iris-connect settings-card" aria-labelledby="iris-connect-heading">
      <h1 id="iris-connect-heading">{t("connect.title")}</h1>
      {loaded.kind === "loading" ? <p role="status">{t("connect.loading")}</p> : null}
      {loaded.kind === "expired" || loaded.kind === "failed" || loaded.kind === "disabled" ? <>
        <p role="alert">{t(`connect.${loaded.kind}`, { command: "iris serve --connectors" })}</p>
        <div className="iris-connect-actions">
          {loaded.kind === "failed" ? <button type="button" className="primary-button" onClick={() => { setLoaded({ kind: "loading" }); setAttempt((value) => value + 1); }}>{t("accountUi.retry")}</button> : null}
          <button type="button" className="secondary-button" onClick={onDone}>{t("connect.openConsole")}</button>
        </div>
      </> : null}
      {loaded.kind === "ready" ? <>
        <p className="iris-connect-who"><Isolated values={{ client: loaded.consent.client_name, account }} text={(slots) => t("connect.request", slots)} /></p>
        <p className="iris-connect-who">{t("connect.callback", { host: host ?? loaded.consent.redirect_uri })}</p>
        {/* Approving would use up the request, and the browser could not take the answer back. */}
        {host === null ? <p id="iris-connect-unusable" role="alert">{session.connector_self_register ? t("connect.unusableCallbackSelf", { account: t("accountUi.account") }) : t("connect.unusableCallback")}</p> : null}
        <h2>{t("connect.scopesTitle")}</h2>
        <ul>{loaded.consent.scopes.filter((scope) => !checkboxScopes.has(scope)).map((scope) => <li key={scope}>{scope in scopeKeys ? t(scopeKeys[scope]!) : scope}</li>)}</ul>
        {loaded.consent.scopes.includes("offline_access") ? null : <p>{t("connect.shortLived")}</p>}
        {/* Sending acts in the person's name, so it is their separate, unticked choice. */}
        {loaded.consent.scopes.includes("iris.send") ? <>
          <label className="iris-connect-send">
            <input type="checkbox" checked={allowSend} disabled={deciding} onChange={(event) => { setAllowSend(event.target.checked); setAllowPeople(false); }} /> <span>{t("connect.scopeSend")}</span>
          </label>
          <RepositoryList title={t("connect.sendRepositoriesTitle")} repositories={loaded.repositories.filter((repository) => repository.console_access === "rw")} all={loaded.repositories} />
        </> : null}
        {loaded.consent.scopes.includes("iris.people") ? <>
          <label className="iris-connect-send">
            <input type="checkbox" aria-describedby="iris-connect-people-note" checked={allowPeople} disabled={deciding || !allowSend} onChange={(event) => setAllowPeople(event.target.checked)} /> <span>{t("connect.scopePeople")}</span>
          </label>
          <p id="iris-connect-people-note">{t("connect.peopleNote")}</p>
        </> : null}
        {/* A grant outlives this page, so the notes say that it covers later repositories too. */}
        {loaded.consent.scopes.includes("iris.handoffs.read") ? <>
          <label className="iris-connect-send">
            <input type="checkbox" aria-describedby="iris-connect-handoffs-read-note" checked={allowHandoffsRead} disabled={deciding} onChange={(event) => { setAllowHandoffsRead(event.target.checked); setAllowHandoffsUpdate(false); }} /> <span>{t("connect.scopeHandoffsRead")}</span>
          </label>
          <p id="iris-connect-handoffs-read-note">{t("connect.handoffsReadNote")}</p>
        </> : null}
        {loaded.consent.scopes.includes("iris.handoffs.update") ? <>
          <label className="iris-connect-send">
            <input type="checkbox" aria-describedby="iris-connect-handoffs-update-note" checked={allowHandoffsUpdate} disabled={deciding || !allowHandoffsRead} onChange={(event) => setAllowHandoffsUpdate(event.target.checked)} /> <span>{t("connect.scopeHandoffsUpdate")}</span>
          </label>
          <p id="iris-connect-handoffs-update-note">{t("connect.handoffsUpdateNote")}</p>
        </> : null}
        {loaded.consent.scopes.includes("iris.mark_read") ? <>
          <label className="iris-connect-send">
            <input type="checkbox" aria-describedby="iris-connect-mark-read-note" checked={allowMarkRead} disabled={deciding} onChange={(event) => setAllowMarkRead(event.target.checked)} /> <span>{t("connect.scopeMarkRead")}</span>
          </label>
          <p id="iris-connect-mark-read-note">{t("connect.markReadNote")}</p>
        </> : null}
        {isOperator && loaded.consent.scopes.includes("iris.operate") ? <>
          <label className="iris-connect-send">
            <input type="checkbox" aria-describedby="iris-connect-operate-note" checked={allowOperate} disabled={deciding} onChange={(event) => setAllowOperate(event.target.checked)} /> <span>{t("connect.scopeOperate")}</span>
          </label>
          <p id="iris-connect-operate-note">{t("connect.operateNote")}</p>
        </> : null}
        {isOperator && loaded.consent.scopes.includes("iris.access") ? <>
          <label className="iris-connect-send">
            <input type="checkbox" aria-describedby="iris-connect-access-note" checked={allowAccess} disabled={deciding} onChange={(event) => setAllowAccess(event.target.checked)} /> <span>{t("connect.scopeAccess")}</span>
          </label>
          <p id="iris-connect-access-note">{t("connect.accessNote")}</p>
        </> : null}
        {/* What the assistant gets. The account's own rw would look like leave to send. */}
        <RepositoryList title={t("connect.repositoriesTitle")} repositories={loaded.repositories} all={loaded.repositories} />
        {loaded.repositories.length === 0 ? <p>{t("connect.noRepositories")}</p> : null}
        {/* The hub checks the account's access on each call, so the lists do not limit the grant. */}
        <p>{t("connect.accessNow")}</p>
        <p>{t("connect.limit")}</p>
        {decisionFailed ? <p role="alert">{t("connect.failed")}</p> : null}
        {badCallback ? <p role="alert">{t("connect.badCallback")}</p> : null}
        {/* Always present, so that a screen reader hears its text come back when a box is unticked. */}
        <p id="iris-connect-unticked" role="status">{unticked(loaded.consent.scopes) ? t("connect.unticked") : ""}</p>
        <div className="iris-connect-actions">
          <button type="button" className="primary-button" aria-describedby={host === null ? "iris-connect-unusable" : unticked(loaded.consent.scopes) ? "iris-connect-unticked" : undefined} disabled={deciding || host === null} onClick={() => void decide(true, loaded.consent.redirect_uri)}>{t("connect.approve")}</button>
          <button type="button" className="secondary-button" disabled={deciding} onClick={() => void decide(false, loaded.consent.redirect_uri)}>{t("connect.deny")}</button>
        </div>
      </> : null}
    </section>
  </main>;
}
