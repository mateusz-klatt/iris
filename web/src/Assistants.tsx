import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";

import { ApiError } from "./api";
import { getSession, listAssistants, revokeAssistant, type AccountSession, type ConnectedAssistant } from "./accountApi";
import { formatWhen } from "./i18n";
import { Isolated } from "./SharedAuthor";
import "./account.css";

const scopeKeys: Record<string, string> = {
  "iris.read": "connect.scopeRead",
  "iris.send": "connect.scopeSend",
  "iris.people": "connect.scopePeople",
  offline_access: "connect.scopeOffline",
};

type Outcome = { kind: "disconnected" | "failed"; client: string };

/**
 * The person's own connected assistants (ADR 045). It is shown without `--connectors` too:
 * turning connectors off revokes nothing, so a person must still be able to disconnect one.
 */
export default function Assistants({ session, onSignedOut }: { session: AccountSession; onSignedOut: () => void }) {
  const { t, i18n } = useTranslation();
  const [assistants, setAssistants] = useState<ConnectedAssistant[] | null>(null);
  const [loadFailed, setLoadFailed] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const [asking, setAsking] = useState("");
  const [busy, setBusy] = useState(false);
  const [outcome, setOutcome] = useState<Outcome | null>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  const keep = useRef<HTMLButtonElement>(null);
  const signedOut = useRef(onSignedOut);

  useEffect(() => { signedOut.current = onSignedOut; }, [onSignedOut]);

  // The question replaces the button that opened it. Focus goes to the answer that changes
  // nothing, so that a second press of Enter disconnects no one.
  useEffect(() => { keep.current?.focus(); }, [asking]);

  useEffect(() => {
    const controller = new AbortController();
    listAssistants(controller.signal).then(setAssistants, (error: unknown) => {
      if (controller.signal.aborted) return;
      if (error instanceof ApiError && error.status === 401) signedOut.current();
      else setLoadFailed(true);
    });
    return () => controller.abort();
  }, [attempt]);

  const disconnect = async (assistant: ConnectedAssistant) => {
    setBusy(true);
    try {
      await revokeAssistant(assistant.id);
    } catch (error) {
      const status = error instanceof ApiError ? error.status : 0;
      // A tab whose browser session was replaced gets 403 for its stale CSRF token, not 401.
      if (status === 401 || (status === 403 && await sessionEnded(session))) {
        onSignedOut();
        return;
      }
      // 404 means the approval is already gone, which is what the person asked for.
      if (status !== 404) {
        setBusy(false);
        setOutcome({ kind: "failed", client: assistant.client_name });
        return;
      }
    }
    setBusy(false);
    setAsking("");
    setAssistants((current) => current!.filter((item) => item.id !== assistant.id));
    setOutcome({ kind: "disconnected", client: assistant.client_name });
    // The button that had focus is gone with its row. So is the heading, if the person left the page.
    heading.current?.focus();
  };

  return <section className="settings-card iris-assistants" aria-labelledby="iris-assistants-heading">
    <h2 id="iris-assistants-heading" ref={heading} tabIndex={-1}>{t("assistants.title")}</h2>
    <p>{t("assistants.hint")}</p>
    {loadFailed ? <>
      <p role="alert">{t("assistants.loadFailed")}</p>
      <button type="button" className="secondary-button" onClick={() => { setLoadFailed(false); setAttempt((value) => value + 1); }}>{t("accountUi.retry")}</button>
    </> : assistants === null ? <p role="status">{t("assistants.loading")}</p> : null}
    {assistants?.length === 0 ? <p>{t("assistants.empty")}</p> : null}
    {assistants?.length ? <ul className="iris-assistant-list">{assistants.map((assistant) => {
      const client = assistant.client_name;
      const details = `iris-assistant-${assistant.id}`;
      return <li key={assistant.id}>
        {/* The assistant chose its name, so the name keeps its writing direction to itself. */}
        <h3 id={`${details}-name`}><bdi>{client}</bdi></h3>
        <div id={details}>
          <p>{t("assistants.since", { date: formatWhen(new Date(assistant.created_ms).toISOString(), i18n.language) })}</p>
          <p>{t("assistants.can")}</p>
          <ul>{assistant.scopes.map((scope) => <li key={scope}>{scope in scopeKeys ? t(scopeKeys[scope]!) : scope}</li>)}</ul>
        </div>
        {asking === assistant.id ? <div role="group" aria-labelledby={`${details}-confirm`}>
          <p id={`${details}-confirm`}><Isolated values={{ client }} text={(slots) => t("assistants.confirm", slots)} /></p>
          <div className="iris-connect-actions">
            <button type="button" className="primary-button" aria-describedby={`${details}-confirm`} disabled={busy} onClick={() => void disconnect(assistant)}>{t("assistants.disconnect")}</button>
            <button type="button" ref={keep} className="secondary-button" aria-describedby={`${details}-confirm`} disabled={busy} onClick={() => { setAsking(""); setOutcome(null); heading.current!.focus(); }}>{t("assistants.keep")}</button>
          </div>
        </div> : <button type="button" className="secondary-button" id={`${details}-disconnect`} aria-labelledby={`${details}-disconnect ${details}-name`} aria-describedby={details} disabled={busy} onClick={() => { setAsking(assistant.id); setOutcome(null); }}>{t("assistants.disconnect")}</button>}
      </li>;
    })}</ul> : null}
    {/* Always present, so that a screen reader hears its text arrive. */}
    <p className="form-status" role="status">{outcome === null ? "" : <Isolated values={{ client: outcome.client }} text={(slots) => t(`assistants.${outcome.kind}`, slots)} />}</p>
  </section>;
}

async function sessionEnded(session: AccountSession): Promise<boolean> {
  try {
    await getSession(undefined, session);
    return false;
  } catch (error) {
    return error instanceof ApiError && error.status === 401;
  }
}
