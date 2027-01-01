import { useCallback, useEffect, useRef, useState, type RefObject } from "react";
import { useTranslation } from "react-i18next";

import { UpdateHandoff } from "./HandoffForm";
import { CorrectHandoff, DeleteHandoff, WithdrawHandoff } from "./HandoffOperator";
import { Facts, PlainText, Refused, State, Status, When } from "./HandoffParts";
import { readHandoff, readHandoffHistory, type Handoff } from "./notesApi";
import { Isolated } from "./SharedAuthor";
import { landFocus, useNotePages } from "./useNotePages";

// A version in the history says what it was, not what applies now.
const entryKeys = {
  fact: "handoffs.entry",
  withdrawn: "handoffs.withdrawal",
} as const;

const forms = { update: UpdateHandoff, correct: CorrectHandoff, withdraw: WithdrawHandoff };

interface HistoryProps {
  repositoryId: string;
  noteId: string;
  /** Called with a refusal after which the page may no longer show the handoff. */
  onLost: (error: unknown) => void;
}

function HandoffHistory({ repositoryId, noteId, onLost }: HistoryProps) {
  const { t } = useTranslation();
  const section = useRef<HTMLElement>(null);
  const history = useNotePages(section, useCallback(
    (before: string | undefined, signal: AbortSignal) => readHandoffHistory({ repository_id: repositoryId, note_id: noteId, before }, signal),
    [repositoryId, noteId],
  ));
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
      {last !== undefined && versions.length === 0 ? <p className="state-panel">{t("handoffs.noVersions")}</p> : null}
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
      {failure !== null ? <Refused error={failure.error} subject="handoff" onRetry={history.retry} />
        : last?.next ? <button type="button" className="back-link" disabled={busy} onClick={() => history.more(last.next!)}>{t("handoffs.older")}</button> : null}
    </section>
  );
}

interface ViewProps {
  repositoryId: string;
  repository: string;
  noteId: string;
  isOperator: boolean;
  /** The version that this account has just saved. */
  savedAs: number | undefined;
  heading: RefObject<HTMLHeadingElement | null>;
  onSaved: (sequence: number) => void;
  onBack: () => void;
}

export function HandoffView({ repositoryId, repository, noteId, isOperator, savedAs, heading, onSaved, onBack }: ViewProps) {
  const { t } = useTranslation();
  const section = useRef<HTMLElement>(null);
  const reading = useNotePages(section, useCallback(
    (_before: string | undefined, signal: AbortSignal) => readHandoff({ repository_id: repositoryId, note_id: noteId }, signal),
    [repositoryId, noteId],
  ));
  // A refresh reads the history again too, from its first page.
  const [round, setRound] = useState(0);
  // A refusal of the history takes the text away as well.
  const [lost, setLost] = useState<{ error: unknown } | null>(null);
  useEffect(() => {
    if (lost !== null) {
      landFocus(section.current!);
    }
  }, [lost]);
  const onLost = useCallback((error: unknown) => setLost({ error }), []);
  // The open form, and the handoff that it was opened for. It keeps its draft whatever the hub answers.
  const [editing, setEditing] = useState<{ form: keyof typeof forms; handoff: Handoff } | null>(null);

  const failure = lost ?? reading.failure;
  const handoff = lost === null ? reading.last : undefined;
  const current = handoff !== undefined && failure === null && !reading.busy;
  const again = () => {
    setLost(null);
    reading.refresh();
    setRound((count) => count + 1);
  };
  const close = () => {
    setEditing(null);
    heading.current!.focus();
  };
  const Form = editing === null ? null : forms[editing.form];
  return (
    <>
      <button type="button" className="back-link" onClick={onBack}>{t("handoffs.back")}</button>
      <section ref={section} aria-label={t("handoffs.one")} aria-busy={reading.busy}>
        <div className="panel-heading">
          <h2 ref={heading} tabIndex={-1}>{handoff === undefined ? t("handoffs.one") : <bdi>{handoff.untrusted_data.task}</bdi>}</h2>
          <button type="button" className="secondary-button" onClick={again}>{t("handoffs.refresh")}</button>
        </div>
        <Status>{reading.busy ? t("handoffs.opening") : failure !== null ? "" : savedAs === undefined ? t("handoffs.opened") : t("handoffs.saved", { sequence: savedAs })}</Status>
        {failure === null ? null : <Refused error={failure.error} subject="handoff" onRetry={again} />}
        {handoff === undefined ? null : (
          <div className="handoff-body">
            {handoff.untrusted_data.text === undefined ? <p>{t("handoffs.noText")}</p> : <>
              <p>{t("handoffs.unchecked")}</p>
              <PlainText text={handoff.untrusted_data.text} />
            </>}
            <Facts version={handoff.version} untrusted={handoff.untrusted_data}>
              <dt>{t("handoffs.state")}</dt><dd><State of={handoff.state} /></dd>
            </Facts>
            <p><Isolated values={{ earliest: <When at={handoff.earliest} />, latest: <When at={handoff.latest} /> }} text={(slots) => t("handoffs.bounds", slots)} /></p>
          </div>
        )}
        {Form === null ? null : (
          <Form
            handoff={handoff ?? editing!.handoff} repositoryId={repositoryId} repository={repository} current={current}
            newer={current && handoff.head_sequence !== editing!.handoff.head_sequence}
            onSaved={(answer) => { onSaved(answer.head_sequence); close(); again(); }}
            onMoved={again} onCancel={close}
          />
        )}
        {Form !== null || handoff === undefined ? null : (
          <div className="handoff-actions">
            {handoff.can_record ? <button type="button" className="secondary-button" onClick={() => setEditing({ form: "update", handoff })}>{t("handoffs.update")}</button> : null}
            {isOperator ? <>
              <button type="button" className="secondary-button" onClick={() => setEditing({ form: "correct", handoff })}>{t("handoffs.correct")}</button>
              <button type="button" className="secondary-button" onClick={() => setEditing({ form: "withdraw", handoff })}>{t("handoffs.withdraw")}</button>
              <DeleteHandoff handoff={handoff} repositoryId={repositoryId} repository={repository} onDeleted={onBack} onMoved={again} />
            </> : null}
          </div>
        )}
      </section>
      {handoff === undefined ? null : <HandoffHistory key={round} repositoryId={repositoryId} noteId={noteId} onLost={onLost} />}
    </>
  );
}
