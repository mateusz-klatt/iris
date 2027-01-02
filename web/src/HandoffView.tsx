import { useCallback, useEffect, useRef, useState, type RefObject } from "react";
import { useTranslation } from "react-i18next";

import { UpdateHandoff } from "./HandoffForm";
import { CorrectHandoff, DeleteHandoff, WithdrawHandoff } from "./HandoffOperator";
import { Facts, PlainText, Refused, State, Status, When } from "./HandoffParts";
import { readHandoff, readHandoffHistory, sameHead, type Handoff, type HandoffHeadVersion, type NoteScope } from "./notesApi";
import { noteWords } from "./noteWords";
import { Isolated } from "./SharedAuthor";
import { landFocus, useNotePages } from "./useNotePages";

// A version in the history says what it was, not what applies now.
const entryKeys = {
  fact: "handoffs.entry",
  withdrawn: "handoffs.withdrawal",
} as const;

const forms = { update: UpdateHandoff, correct: CorrectHandoff, withdraw: WithdrawHandoff };

interface HistoryProps {
  scope: NoteScope;
  noteId: string;
  /** Called with a refusal after which the page may no longer show the note. */
  onLost: (error: unknown) => void;
  /** Called when the history starts again by itself, because the hub answers from another state than before. It keeps its identity. */
  onMoved: () => void;
}

function HandoffHistory({ scope, noteId, onLost, onMoved }: HistoryProps) {
  const { t } = useTranslation();
  const section = useRef<HTMLElement>(null);
  const history = useNotePages(section, useCallback(
    (before: string | undefined, signal: AbortSignal) => readHandoffHistory(scope, { note_id: noteId, before }, signal),
    [scope, noteId],
  ), onMoved);
  const { last, pages, failure, lost, busy } = history;
  useEffect(() => {
    if (lost) {
      onLost(failure!.error);
    }
  }, [lost, failure, onLost]);
  const versions = pages.flatMap((page) => page.versions);
  return (
    <section ref={section} aria-label={t("handoffs.history")} aria-busy={busy}>
      <div className="panel-heading"><h2 tabIndex={-1}>{t("handoffs.history")}</h2></div>
      <Status>{busy ? t("handoffs.historyLoading") : failure !== null ? "" : t(pages.length > 1 ? "handoffs.historyGrown" : "handoffs.historyLoaded")}</Status>
      {last !== undefined && versions.length === 0 ? <p className="state-panel">{t(noteWords[scope.kind].noVersions)}</p> : null}
      {versions.length === 0 ? null : (
        <ol className="vote-list">
          {versions.map((version) => (
            <li key={version.sequence} className="handoff-body" tabIndex={-1} data-new={version === last!.versions[0] ? "" : undefined}>
              <p><strong>{t("handoffs.version", { number: version.sequence })}</strong> · {t(entryKeys[version.state])}</p>
              {version.untrusted_data.text === undefined ? <p>{t("handoffs.noText")}</p> : <PlainText text={version.untrusted_data.text} />}
              <Facts version={version} untrusted={version.untrusted_data} />
            </li>
          ))}
        </ol>
      )}
      {failure !== null ? <Refused error={failure.error} kind={scope.kind} subject="note" onRetry={history.retry} />
        : last?.next ? <button type="button" data-more className="back-link" disabled={busy} onClick={() => history.more(last.next!)}>{t("handoffs.older")}</button> : null}
    </section>
  );
}

interface ViewProps {
  /** Needs a stable identity. */
  scope: NoteScope;
  /** The name of the repository. Absent for a person's own note. */
  repository?: string;
  noteId: string;
  /** Whether this account may also correct the past, withdraw and delete. */
  canManage: boolean;
  /** The version that this account has just saved. */
  saved: HandoffHeadVersion | undefined;
  heading: RefObject<HTMLHeadingElement | null>;
  /** Takes a version that was saved, or undefined when the page has shown another one since. */
  onSaved: (saved: HandoffHeadVersion | undefined) => void;
  onBack: () => void;
}

/** Whether a page that shows this note has gone past the saved version. Until it is read again, it shows an older one. */
function goesPast(handoff: HandoffHeadVersion, saved: HandoffHeadVersion): boolean {
  return handoff.stream !== saved.stream || handoff.head_sequence > saved.head_sequence;
}

export function HandoffView({ scope, repository, noteId, canManage, saved, heading, onSaved, onBack }: ViewProps) {
  const { t } = useTranslation();
  const words = noteWords[scope.kind];
  const section = useRef<HTMLElement>(null);
  const reading = useNotePages(section, useCallback(
    (_before: string | undefined, signal: AbortSignal) => readHandoff(scope, { note_id: noteId }, signal),
    [scope, noteId],
  ));
  // A refresh reads the history again too, from its first page.
  const [round, setRound] = useState(0);
  // A refusal of the history takes the text away as well, until the reader asks again. An answer
  // to a read that was already on its way doesn't bring it back.
  const [lost, setLost] = useState<{ error: unknown } | null>(null);
  useEffect(() => {
    if (lost !== null) {
      landFocus(section.current!);
    }
  }, [lost]);
  const onLost = useCallback((error: unknown) => setLost({ error }), []);
  // The open form, and the version that it was opened for.
  const [editing, setEditing] = useState<{ form: keyof typeof forms; handoff: Handoff } | null>(null);
  const [deleting, setDeleting] = useState(false);

  const failure = lost ?? reading.failure;
  const handoff = lost === null ? reading.last : undefined;
  const current = failure === null && !reading.busy;
  // The fields can hold the hub's text, so the form goes with the note. Any other failure leaves the draft.
  if (editing !== null && handoff === undefined) {
    setEditing(null);
  }
  const passed = saved !== undefined && handoff !== undefined && goesPast(handoff, saved);
  useEffect(() => {
    // For good: the line doesn't come back when a later read fails.
    if (passed) {
      onSaved(undefined);
    }
  }, [passed, onSaved]);
  const savedLine = saved === undefined || passed ? undefined : t("handoffs.saved", { sequence: saved.head_sequence });
  const read = (how: () => void) => () => {
    // What was read before the history was refused stays away: while the new read runs, and when
    // it fails in a way that will pass. Only a new answer of the hub shows the note again.
    if (lost !== null) {
      reading.forget();
    }
    setLost(null);
    how();
    setRound((count) => count + 1);
  };
  const again = read(reading.refresh);
  // After a refusal that can mean lost access, and after a deletion that may have been made, only an
  // answer of the hub keeps the text and the history.
  const recheck = read(reading.recheck);
  const close = () => {
    setEditing(null);
    heading.current!.focus();
  };
  const Form = editing === null ? null : forms[editing.form];
  const action = (form: keyof typeof forms, label: string) => (
    <button type="button" className="secondary-button" disabled={deleting} onClick={() => setEditing({ form, handoff: handoff! })}>{label}</button>
  );
  return (
    <>
      <button type="button" className="back-link" onClick={onBack}>{t("handoffs.back")}</button>
      <section ref={section} aria-label={t(words.one)} aria-busy={reading.busy}>
        <div className="panel-heading">
          <h2 ref={heading} tabIndex={-1}>{handoff === undefined ? t(words.one) : <bdi>{handoff.untrusted_data.task}</bdi>}</h2>
          <button type="button" className="secondary-button" disabled={deleting} onClick={again}>{t("handoffs.refresh")}</button>
        </div>
        <Status>{savedLine ?? (reading.busy ? t(words.opening) : failure !== null ? "" : t(words.opened))}</Status>
        {failure === null ? null : <Refused error={failure.error} kind={scope.kind} subject="note" disabled={deleting} onRetry={again} />}
        {handoff === undefined ? null : (
          <div className="handoff-body">
            {handoff.untrusted_data.text === undefined ? <p>{t("handoffs.noText")}</p> : <>
              {/* A person's own note holds only what that person wrote. */}
              {scope.kind === "handoffs" ? <p>{t("handoffs.unchecked")}</p> : null}
              <PlainText text={handoff.untrusted_data.text} />
            </>}
            <Facts version={handoff.version} untrusted={handoff.untrusted_data}>
              <dt>{t("handoffs.state")}</dt><dd><State of={handoff.state} /></dd>
            </Facts>
            <p><Isolated values={{ earliest: <When at={handoff.earliest} />, latest: <When at={handoff.latest} /> }} text={(slots) => t("handoffs.bounds", slots)} /></p>
          </div>
        )}
        {handoff === undefined ? null : Form !== null ? (
          <Form
            handoff={handoff} scope={scope} repository={repository} current={current}
            newer={!sameHead(handoff, editing!.handoff)}
            onSaved={(answer) => { onSaved(answer); close(); again(); }}
            onReread={again} onLost={recheck} onCancel={close}
          />
        ) : (
          <div className="handoff-actions">
            {handoff.can_record ? action("update", t("handoffs.update")) : null}
            {canManage ? <>
              {action("correct", t("handoffs.correct"))}
              {action("withdraw", t("handoffs.withdraw"))}
              <DeleteHandoff handoff={handoff} scope={scope} repository={repository} onDeleted={onBack} onReread={again} onLost={recheck} onBusy={setDeleting} />
            </> : null}
          </div>
        )}
      </section>
      {/* When the history starts again, the times that the note gives for the hub's answers are old too. */}
      {handoff === undefined ? null : <HandoffHistory key={round} scope={scope} noteId={noteId} onLost={onLost} onMoved={reading.refresh} />}
    </>
  );
}
