import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";

import { ApiError, getOverview, type Repository } from "./api";
import { decideConnectorRequest, getConnectorRequest, type AccountSession, type ConnectorConsent } from "./accountApi";
import { loadLocale } from "./i18n";
import { isSupportedLocale } from "./preferences";
import { Isolated } from "./SharedAuthor";
import "./account.css";

const scopeKeys: Record<string, string> = {
  "iris.read": "connect.scopeRead",
  offline_access: "connect.scopeOffline",
};

type Loaded =
  | { kind: "loading" }
  | { kind: "ready"; consent: ConnectorConsent; repositories: Repository[] }
  | { kind: "expired" }
  | { kind: "failed" }
  | { kind: "disabled" };

function failure(error: unknown): Loaded {
  return error instanceof ApiError && error.status === 404 ? { kind: "expired" } : { kind: "failed" };
}

/** The host a decision returns to, in its ASCII form, or the whole address if the browser cannot read it. */
function callbackHost(redirectURI: string): string {
  try {
    return new URL(redirectURI).host;
  } catch {
    return redirectURI;
  }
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
  const [allowSend, setAllowSend] = useState(false);
  const [allowPeople, setAllowPeople] = useState(false);
  const [badCallback, setBadCallback] = useState(false);

  useEffect(() => {
    void loadLocale(isSupportedLocale(session.account.ui_locale) ? session.account.ui_locale : "en");
  }, [session]);

  useEffect(() => {
    if (!enabled) return;
    const controller = new AbortController();
    Promise.all([getConnectorRequest(request, controller.signal), getOverview(controller.signal)]).then(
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
      const callback = await decideConnectorRequest(request, approve, allowSend, allowSend && allowPeople);
      try {
        const target = new URL(callback);
        const registered = new URL(redirectURI);
        if (target.protocol === "https:" && target.origin === registered.origin && target.pathname === registered.pathname) {
          window.location.assign(target.href);
          return;
        }
      } catch {
        // The decision was recorded, but the return address could not be opened.
      }
      setBadCallback(true);
    } catch (error) {
      setDeciding(false);
      const next = failure(error);
      if (next.kind === "expired") setLoaded(next);
      else setDecisionFailed(true);
    }
  };

  const { display_name: displayName, username } = session.account;
  const account = displayName ? `${displayName} (${username})` : username;
  return <main className="content">
    <section className="iris-connect settings-card" aria-labelledby="iris-connect-heading">
      <h1 id="iris-connect-heading">{t("connect.title")}</h1>
      {loaded.kind === "loading" ? <p role="status">{t("connect.loading")}</p> : null}
      {loaded.kind === "expired" || loaded.kind === "failed" || loaded.kind === "disabled" ? <>
        <p role="alert">{t(`connect.${loaded.kind}`, { command: "iris serve --connectors" })}</p>
        <div className="iris-connect-actions">
          {loaded.kind === "failed" ? <button type="button" className="primary-button" onClick={() => { setLoaded({ kind: "loading" }); setAttempt((value) => value + 1); }}>{t("accountUi.retry")}</button> : null}
          <button type="button" onClick={onDone}>{t("connect.openConsole")}</button>
        </div>
      </> : null}
      {loaded.kind === "ready" ? <>
        <p><Isolated values={{ client: loaded.consent.client_name, account }} text={(slots) => t("connect.request", slots)} /></p>
        <p>{t("connect.callback", { host: callbackHost(loaded.consent.redirect_uri) })}</p>
        <h2>{t("connect.scopesTitle")}</h2>
        <ul>{loaded.consent.scopes.filter((scope) => scope !== "iris.send" && scope !== "iris.people").map((scope) => <li key={scope}>{scope in scopeKeys ? t(scopeKeys[scope]!) : scope}</li>)}</ul>
        {/* Sending acts in the person's name, so it is their separate, unticked choice. */}
        {loaded.consent.scopes.includes("iris.send") ? <label className="iris-connect-send">
          <input type="checkbox" checked={allowSend} disabled={deciding} onChange={(event) => setAllowSend(event.target.checked)} /> {t("connect.scopeSend")}
        </label> : null}
        {loaded.consent.scopes.includes("iris.people") ? <>
          <label className="iris-connect-send">
            <input type="checkbox" aria-describedby="iris-connect-people-note" checked={allowSend && allowPeople} disabled={deciding || !allowSend} onChange={(event) => setAllowPeople(event.target.checked)} /> {t("connect.scopePeople")}
          </label>
          <p id="iris-connect-people-note">{t("connect.peopleNote")}</p>
        </> : null}
        <h2>{t("connect.repositoriesTitle")}</h2>
        {loaded.repositories.length === 0
          ? <p>{t("connect.noRepositories")}</p>
          : <ul>{loaded.repositories.map((repository) => <li key={repository.id}>
            {repository.name}{repository.console_access !== undefined ? ` · ${t(`access.${repository.console_access}`)}` : ""}
          </li>)}</ul>}
        <p>{t("connect.limit")}</p>
        {decisionFailed ? <p role="alert">{t("connect.failed")}</p> : null}
        {badCallback ? <p role="alert">{t("connect.badCallback")}</p> : null}
        <div className="iris-connect-actions">
          <button type="button" className="primary-button" disabled={deciding} onClick={() => void decide(true, loaded.consent.redirect_uri)}>{t("connect.approve")}</button>
          <button type="button" disabled={deciding} onClick={() => void decide(false, loaded.consent.redirect_uri)}>{t("connect.deny")}</button>
        </div>
      </> : null}
    </section>
  </main>;
}
