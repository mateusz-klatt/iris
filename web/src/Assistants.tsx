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
  const card = useRef<HTMLElement>(null);
  const mounted = useRef(true);
  const signedOut = useRef(onSignedOut);
  // The button to focus when a question closes unanswered, and the assistant to report on once
  // the hub has listed what is left.
  const returnTo = useRef("");
  const ended = useRef<ConnectedAssistant | null>(null);

  useEffect(() => { signedOut.current = onSignedOut; }, [onSignedOut]);

  useEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; };
  }, []);

  // The question replaces the button that opened it. Focus goes to the answer that changes
  // nothing, so that a second press of Enter disconnects no one.
  useEffect(() => {
    keep.current?.focus();
    if (returnTo.current !== "") document.getElementById(returnTo.current)!.focus();
    returnTo.current = "";
  }, [asking]);

  useEffect(() => {
    const controller = new AbortController();
    listAssistants(controller.signal).then((list) => {
      setAssistants(list);
      setBusy(false);
      const gone = ended.current;
      ended.current = null;
      // The person may have approved the assistant again elsewhere, so it can still be connected.
      if (gone !== null && !list.some((item) => item.client_id === gone.client_id)) {
        setOutcome({ kind: "disconnected", client: gone.client_name });
      }
    }, (error: unknown) => {
      if (controller.signal.aborted) return;
      setAssistants(null);
      setBusy(false);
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
      if (!mounted.current) return;
      const status = error instanceof ApiError ? error.status : 0;
      // A tab whose browser session was replaced gets 403 for its stale CSRF token, not 401.
      const over = status === 401 || (status === 403 && await sessionEnded(session));
      if (!mounted.current) return;
      if (over) {
        onSignedOut();
        return;
      }
      // 404 means this approval is already gone, which is what the person asked for.
      if (status !== 404) {
        setBusy(false);
        setOutcome({ kind: "failed", client: assistant.client_name });
        return;
      }
    }
    if (!mounted.current) return;
    // The button that had focus goes with its row. A person who has moved on keeps their place.
    if (document.activeElement === document.body || card.current!.contains(document.activeElement)) heading.current!.focus();
    // Still busy until the list is read again, so that no second answer meets a changing list.
    setAsking("");
    setAssistants((current) => current!.filter((item) => item.id !== assistant.id));
    ended.current = assistant;
    setAttempt((value) => value + 1);
  };

  return <section ref={card} className="settings-card iris-assistants" aria-labelledby="iris-assistants-heading">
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
          <p>{t("assistants.since", { date: formatWhen(new Date(assistant.created_ms).toISOString(), i18n.language) })} <small><code>{shortID(assistant)}</code></small></p>
          <p>{t("assistants.permissions")}</p>
          <ul>{assistant.scopes.map((scope) => <li key={scope}>{scope in scopeKeys ? t(scopeKeys[scope]!) : scope}</li>)}</ul>
        </div>
        {asking === assistant.id ? <div role="group" aria-labelledby={`${details}-confirm`}>
          <p id={`${details}-confirm`}><Isolated values={{ client: <><bdi>{client}</bdi> <small><code>{shortID(assistant)}</code></small></> }} text={(slots) => t("assistants.confirm", slots)} /></p>
          <div className="iris-connect-actions">
            <button type="button" className="primary-button" aria-describedby={`${details}-confirm`} disabled={busy} onClick={() => void disconnect(assistant)}>{t("assistants.disconnect")}</button>
            <button type="button" ref={keep} className="secondary-button" aria-describedby={`${details}-confirm`} disabled={busy} onClick={() => { returnTo.current = `${details}-disconnect`; setAsking(""); setOutcome(null); }}>{t("assistants.keep")}</button>
          </div>
        </div> : <button type="button" className="secondary-button" id={`${details}-disconnect`} aria-labelledby={`${details}-disconnect ${details}-name`} aria-describedby={details} disabled={busy} onClick={() => { setAsking(assistant.id); setOutcome(null); }}>{t("assistants.disconnect")}</button>}
      </li>;
    })}</ul> : null}
    {/* Always present, so that a screen reader hears its text arrive. */}
    <p className="form-status" role="status">{outcome === null ? "" : <Isolated values={{ client: outcome.client }} text={(slots) => t(`assistants.${outcome.kind}`, slots)} />}</p>
  </section>;
}

/** Names are chosen by the assistants and can repeat, so each row also shows its approval's own ID. */
function shortID(assistant: ConnectedAssistant): string {
  return assistant.id.slice(0, 11);
}

async function sessionEnded(session: AccountSession): Promise<boolean> {
  try {
    await getSession(undefined, session);
    return false;
  } catch (error) {
    return error instanceof ApiError && error.status === 401;
  }
}
