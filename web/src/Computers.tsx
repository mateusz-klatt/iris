import { useCallback, useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";

import { ApiError } from "./api";
import { listOwnHosts, removeOwnHost, type AccountSession, type IssuedHostCode, type OwnHost, type OwnHosts } from "./accountApi";
import AddComputer from "./AddComputer";
import AssistantCard, { type AssistantRow } from "./AssistantCard";
import ComputerCode, { type CodeState } from "./ComputerCode";
import { formatWhen } from "./i18n";

/** The section of the catalog with the texts of a code that no computer has used. */
const codeTexts = "ownHosts.code";

/** How long after an answer the card asks again while a code can be used, in milliseconds. */
export const codeCheckInterval = 3_000;

/** How many of these checks can fail in a row before the card stops: as many as fit into a code's five minutes. */
export const failedChecksLimit = 100;

function Details({ host }: { host: OwnHost }) {
  const { t, i18n } = useTranslation();
  const { last_used_ms: used } = host;
  return <>
    <p>{t("ownHosts.host", { id: host.host_id })}</p>
    <p>{used === null ? t("ownHosts.unused") : t("ownHosts.used", { date: formatWhen(new Date(used).toISOString(), i18n.language) })}</p>
  </>;
}

/** A code and the computer that used it have the same host ID, so a card row's `client` is that. */
function rows({ hosts, enrollments }: OwnHosts): AssistantRow[] {
  return [
    ...hosts.map((host) => ({ id: host.name, client: host.host_id, name: host.label, since: host.created_ms, details: <Details host={host} /> })),
    ...enrollments.map((code) => ({ id: code.enrollment_id, client: code.host_id, name: code.label, since: code.expires_ms, details: null, texts: codeTexts })),
  ];
}

function codeState({ host_id: id }: IssuedHostCode, listed: OwnHosts | null): CodeState {
  if (listed === null || listed.enrollments.some((code) => code.host_id === id)) return "waiting";
  return listed.hosts.some((host) => host.host_id === id) ? "added" : "gone";
}

/**
 * The computers that the person added (ADR 051), and the form that makes a code for one. The list is
 * shown without `--host-self-register` too: turning it off removes nothing.
 */
export default function Computers({ session, onSignedOut, onHasOwn }: { session: AccountSession; onSignedOut: () => void; onHasOwn?: (has: boolean) => void }) {
  const [revision, setRevision] = useState(0);
  const [listed, setListed] = useState<OwnHosts | null>(null);
  // The code is here and nowhere else, so it is gone when the person closes it or leaves.
  const [issued, setIssued] = useState<IssuedHostCode | null>(null);
  const [failures, setFailures] = useState(0);
  const heading = useRef<HTMLHeadingElement>(null);
  const takesNew = session.host_self_register === true;
  const onChanged = useCallback(() => setRevision((value) => value + 1), []);

  const load = useCallback(async (signal: AbortSignal) => {
    let next: OwnHosts;
    try {
      next = await listOwnHosts(signal);
    } catch (error) {
      // The card says so, and signs out after a 401.
      if (!signal.aborted && !(error instanceof ApiError && error.status === 401)) setFailures((count) => count + 1);
      throw error;
    }
    signal.throwIfAborted();
    setFailures(0);
    setListed(next);
    // Changing the password ends pending enrollment codes, so only active computers keep access.
    onHasOwn?.(next.hosts.length > 0);
    return rows(next);
  }, [onHasOwn]);

  // A code is used on another computer, or expires. Nothing tells the console, so the card asks. A
  // request that fails is asked again, also the first one after the hub made the code.
  const open = listed === null ? issued !== null && failures > 0 : listed.enrollments.length > 0;
  useEffect(() => {
    if (!open || failures >= failedChecksLimit) return;
    const timer = window.setTimeout(onChanged, codeCheckInterval);
    return () => window.clearTimeout(timer);
  }, [open, failures, listed, onChanged]);

  const end = async (row: AssistantRow) => {
    await removeOwnHost(row.texts === codeTexts ? { enrollment_id: row.id } : { name: row.id });
    // The card says that it is over, so the code needs no panel that says so too.
    setIssued((current) => current?.host_id === row.client ? null : current);
  };

  // A new password ends the codes, so the note is about computers only.
  const note = listed?.hosts.length ? "review" : undefined;

  return <AssistantCard session={session} revision={revision} onChanged={onChanged} onSignedOut={onSignedOut}
    texts="ownHosts" action="remove" done="removed" note={note} hideEmpty={!takesNew} heading={heading} load={load} end={end}>
    {issued !== null ? <ComputerCode issued={issued} state={codeState(issued, listed)} onDone={() => { heading.current!.focus(); setIssued(null); }} />
      : takesNew ? <AddComputer session={session} onIssued={(next) => { setListed(null); setIssued(next); onChanged(); }} onUnsure={onChanged} onSignedOut={onSignedOut} /> : null}
  </AssistantCard>;
}
