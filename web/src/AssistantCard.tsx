import { useEffect, useRef, useState, type ReactNode, type RefObject } from "react";
import { useTranslation } from "react-i18next";

import { ApiError } from "./api";
import type { AccountSession } from "./accountApi";
import { focusLost } from "./focusLost";
import { formatWhen } from "./i18n";
import { sessionEnded } from "./sessionEnded";
import { Isolated } from "./SharedAuthor";
import "./account.css";

/** What a card shows of one assistant or computer. */
export interface AssistantRow {
  /** Names are chosen freely and can repeat, so each row also shows the start of its own ID. */
  id: string;
  /** The assistant's client ID. After a new approval it has the same one in a row with another ID. */
  client: string;
  name: string;
  since: number;
  details: ReactNode;
  /** The section of the catalog with the row's own texts, when they are not the card's. */
  texts?: string;
}

/** What the two cards of the Account page have in common. */
export interface AssistantCardOwner {
  session: AccountSession;
  /** A new value makes the card load its list again. */
  revision: number;
  /** Gives both cards a new revision, because what ends in one of them changes the other. */
  onChanged: () => void;
  onSignedOut: () => void;
}

interface AssistantCardProps extends AssistantCardOwner {
  /** The section of the catalog with the card's texts. */
  texts: string;
  /** The keys in that section of the button that ends a row, and of the report that it has ended. */
  action: string;
  done: string;
  /** The key in that section of a note above a list that has something in it. */
  note?: string;
  /** Leaves the card off the page until it has something to list. */
  hideEmpty?: boolean;
  heading: RefObject<HTMLHeadingElement | null>;
  load: (signal: AbortSignal) => Promise<AssistantRow[]>;
  end: (row: AssistantRow) => Promise<void>;
  children?: ReactNode;
}

type Outcome = { key: string; client: string; name: string; texts: string };

/** A card of the Account page that lists assistants or computers and, after a question, ends one of them. */
export default function AssistantCard({ texts, action, done, note, hideEmpty = false, heading, load, end, session, revision, onChanged, onSignedOut, children }: AssistantCardProps) {
  const { t, i18n } = useTranslation();
  const [rows, setRows] = useState<AssistantRow[] | null>(null);
  const [loadFailed, setLoadFailed] = useState(false);
  const [shown, setShown] = useState(false);
  const [asking, setAsking] = useState("");
  const [busy, setBusy] = useState(false);
  const [outcome, setOutcome] = useState<Outcome | null>(null);
  const keep = useRef<HTMLButtonElement>(null);
  const card = useRef<HTMLElement>(null);
  const list = useRef<HTMLUListElement>(null);
  const mounted = useRef(true);
  const signedOut = useRef(onSignedOut);
  // The button to focus when a question closes unanswered, and whether focus was in the card when
  // the hub sent another list.
  const returnTo = useRef("");
  const hadFocus = useRef<boolean | undefined>(false);

  useEffect(() => { signedOut.current = onSignedOut; }, [onSignedOut]);

  useEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; };
  }, []);

  // The question replaces the button that opened it. Focus goes to the answer that changes
  // nothing, so that a second press of Enter ends nothing.
  useEffect(() => {
    keep.current?.focus();
    if (returnTo.current !== "") document.getElementById(returnTo.current)!.focus();
    returnTo.current = "";
  }, [asking]);

  useEffect(() => {
    const controller = new AbortController();
    const show = (next: AssistantRow[] | null) => {
      hadFocus.current = card.current?.contains(document.activeElement);
      setRows(next);
      setLoadFailed(next === null);
    };
    load(controller.signal).then(show, (error: unknown) => {
      if (controller.signal.aborted) return;
      if (error instanceof ApiError && error.status === 401) signedOut.current();
      else show(null);
    });
    return () => controller.abort();
  }, [load, revision]);

  // After a change in the other card, the new list can be without the row that had focus.
  useEffect(() => {
    if (hadFocus.current && focusLost(card.current!)) heading.current!.focus();
    hadFocus.current = false;
  }, [heading, rows, loadFailed]);

  /** Shows no list until the hub has sent what there is now. */
  const startOver = () => {
    // The button that had focus goes with its row. A person who has moved on keeps their place.
    if (focusLost(card.current!) || list.current?.contains(document.activeElement)) heading.current!.focus();
    setRows(null);
    setLoadFailed(false);
    setAsking("");
    onChanged();
  };

  const finish = async (row: AssistantRow) => {
    const { client, name, texts: section = texts } = row;
    setBusy(true);
    try {
      await end(row);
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
      // 404 means that it is already gone, which is what the person asked for.
      if (status !== 404) {
        setBusy(false);
        setOutcome({ key: "failed", client, name, texts: section });
        return;
      }
    }
    if (!mounted.current) return;
    setBusy(false);
    setOutcome({ key: done, client, name, texts: section });
    startOver();
  };

  // A card that has been on the page stays there, since the person may be in it.
  if (!shown && (!hideEmpty || loadFailed || rows?.length)) setShown(true);
  if (!shown) return null;
  // Only the hub knows whether the last report still holds: the person may have connected the
  // assistant again elsewhere, or ended it in the other card.
  const report = outcome !== null && rows?.some((row) => row.client === outcome.client) === (outcome.key === "failed") ? outcome : null;

  // A new attempt to add an assistant makes the report on an earlier one old news.
  return <section ref={card} className="settings-card iris-assistants" aria-labelledby={`iris-${texts}-heading`} onSubmit={() => setOutcome(null)}>
    <h2 id={`iris-${texts}-heading`} ref={heading} tabIndex={-1}>{t(`${texts}.title`)}</h2>
    <p>{t(`${texts}.hint`)}</p>
    {loadFailed ? <>
      <p role="alert">{t(`${texts}.loadFailed`)}</p>
      <button type="button" className="secondary-button" onClick={() => { heading.current!.focus(); startOver(); }}>{t("accountUi.retry")}</button>
    </> : rows === null ? <p role="status">{t(`${texts}.loading`)}</p> : null}
    {rows?.length === 0 ? <p>{t(`${texts}.empty`)}</p> : null}
    {note !== undefined && rows?.length ? <p>{t(`${texts}.${note}`)}</p> : null}
    {rows?.length ? <ul ref={list} className="iris-assistant-list">{rows.map((row) => {
      const { texts: section = texts } = row;
      const details = `iris-assistant-${row.id}`;
      const shortID = <small><code>{row.id.slice(0, 11)}</code></small>;
      return <li key={row.id}>
        {/* The name was chosen freely, so it keeps its writing direction to itself. */}
        <h3 id={`${details}-name`}><bdi>{row.name}</bdi></h3>
        <div id={details}>
          <p>{t(`${section}.since`, { date: formatWhen(new Date(row.since).toISOString(), i18n.language) })} {shortID}</p>
          {row.details}
        </div>
        {asking === row.id ? <div role="group" aria-labelledby={`${details}-confirm`}>
          <p id={`${details}-confirm`}><Isolated values={{ client: <><bdi>{row.name}</bdi> {shortID}</> }} text={(slots) => t(`${section}.confirm`, slots)} /></p>
          <div className="iris-connect-actions">
            <button type="button" className="primary-button" aria-describedby={`${details}-confirm`} disabled={busy} onClick={() => void finish(row)}>{t(`${section}.${action}`)}</button>
            <button type="button" ref={keep} className="secondary-button" aria-describedby={`${details}-confirm`} disabled={busy} onClick={() => { returnTo.current = `${details}-end`; setAsking(""); setOutcome(null); }}>{t(`${section}.keep`)}</button>
          </div>
        </div> : <button type="button" className="secondary-button" id={`${details}-end`} aria-labelledby={`${details}-end ${details}-name`} aria-describedby={details} disabled={busy} onClick={() => { setAsking(row.id); setOutcome(null); }}>{t(`${section}.${action}`)}</button>}
      </li>;
    })}</ul> : null}
    {/* Always present, so that a screen reader hears its text arrive. */}
    <p className="form-status" role="status">{report === null ? "" : <Isolated values={{ client: report.name }} text={(slots) => t(`${report.texts}.${report.key}`, slots)} />}</p>
    {children}
  </section>;
}
