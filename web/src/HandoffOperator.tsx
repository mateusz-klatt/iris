import { useEffect, useId, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { CheckedContent, ContentFields, EditForm, type HandoffEditing } from "./HandoffChange";
import { checkInterval, sentContent, validContent, type CheckedInterval, type IntervalDraft } from "./handoffDraft";
import { Notice, Unsaved } from "./HandoffParts";
import { refusalText, type Subject } from "./handoffRefusals";
import { formatWhen } from "./i18n";
import { correctHandoff, deleteHandoff, previewHandoffDeletion, sameHead, withdrawHandoff, type Handoff, type HandoffInterval } from "./notesApi";
import { useNoteChange } from "./useNoteChange";

const noInterval: IntervalDraft = { from: "", until: "" };

/** Two times in the browser's time zone, and what is wrong with them. */
function IntervalFields({ value, problem, earliest, onChange }: { value: IntervalDraft; problem: CheckedInterval["problem"]; earliest: string; onChange: (value: IntervalDraft) => void }) {
  const { t, i18n } = useTranslation();
  return <>
    <label htmlFor="iris-handoff-start">{t("handoffs.start")}</label>
    <input id="iris-handoff-start" name="valid_from" type="datetime-local" step="1" required value={value.from} aria-describedby="iris-handoff-interval-note" onChange={(event) => onChange({ ...value, from: event.target.value })} />
    <label htmlFor="iris-handoff-end">{t("handoffs.end")}</label>
    <input id="iris-handoff-end" name="valid_until" type="datetime-local" step="1" value={value.until} aria-describedby="iris-handoff-interval-note" onChange={(event) => onChange({ ...value, until: event.target.value })} />
    <small id="iris-handoff-interval-note" role="status" data-state="error">{problem === undefined ? "" : t(problem, { earliest: formatWhen(earliest, i18n.language) })}</small>
  </>;
}

function CheckedTimes({ sent }: { sent: HandoffInterval | undefined }) {
  const { t } = useTranslation();
  return <>
    <dt>{t("handoffs.when")}</dt>
    <dd>{sent === undefined ? t("handoffs.fromNow")
      : t(sent.valid_until === undefined ? "handoffs.utcStart" : "handoffs.utcRange", { from: sent.valid_from, until: sent.valid_until })}</dd>
  </>;
}

/** Says what applied during a time in the past. */
export function CorrectHandoff(editing: HandoffEditing) {
  const { t } = useTranslation();
  const [draft, setDraft] = useState({ text: "", commit: "" });
  const [interval, setInterval] = useState(noInterval);
  const { sent, problem } = checkInterval(interval, editing.handoff);
  return (
    <EditForm
      {...editing} title={t("handoffs.correct")} newerText={t("handoffs.newerDraft")}
      intro={<><p>{t("handoffs.correctHint")}</p><p>{t("handoffs.warning")}</p></>}
      ready={sent !== undefined && validContent(draft)}
      checked={<><CheckedTimes sent={sent} /><CheckedContent {...draft} /></>}
      send={(head) => correctHandoff({ ...head, ...sent!, ...sentContent(draft) })}
    >
      <IntervalFields value={interval} problem={problem} earliest={editing.handoff.earliest} onChange={setInterval} />
      <ContentFields value={draft} onChange={setDraft} />
    </EditForm>
  );
}

/** Says that a handoff no longer applies, or didn't during a time in the past. */
export function WithdrawHandoff(editing: HandoffEditing) {
  const { t } = useTranslation();
  const [past, setPast] = useState(false);
  const [interval, setInterval] = useState(noInterval);
  const { sent, problem } = past ? checkInterval(interval, editing.handoff) : {};
  return (
    <EditForm
      {...editing} title={t("handoffs.withdraw")} intro={<p>{t("handoffs.withdrawHint")}</p>} newerText={t("handoffs.newer")}
      ready={!past || sent !== undefined} checked={<CheckedTimes sent={sent} />}
      send={(head) => withdrawHandoff({ ...head, ...sent })}
    >
      <fieldset className="handoff-choices">
        <legend>{t("handoffs.when")}</legend>
        <label><input id="iris-handoff-now" type="radio" name="withdraw_when" checked={!past} onChange={() => setPast(false)} /> {t("handoffs.fromNow")}</label>
        <label><input id="iris-handoff-past" type="radio" name="withdraw_when" checked={past} onChange={() => setPast(true)} /> {t("handoffs.pastTime")}</label>
      </fieldset>
      {past ? <IntervalFields value={interval} problem={problem} earliest={editing.handoff.earliest} onChange={setInterval} /> : null}
    </EditForm>
  );
}

interface DeletionProps<Preview> {
  subject: Subject;
  /** The button that asks for the preview, and the one that deletes. */
  label: string;
  finalLabel: string;
  question: (preview: Preview) => string;
  /** What is deleted, as rows of a description list. */
  facts: ReactNode;
  /** Said when the deletion stopped because of a change. Null for as long as the page doesn't show that change. */
  movedText: string | null;
  /** Answers null when the hub has something else than the person has seen. */
  preview: () => Promise<Preview | null>;
  remove: (preview: Preview) => Promise<unknown>;
  onRemoved: () => void;
  onMoved?: () => void;
  /** Called when the person may no longer read what the page shows, or when that may have been deleted. */
  onLost?: () => void;
  /** Says whether a request runs. Its answer has no place to go if the page removes this meanwhile. Needs a stable identity. */
  onBusy?: (busy: boolean) => void;
}

/**
 * Deletes after a preview and a question. The deletion of one handoff stops when somebody saved a
 * version after the preview. The deletion of all stops only when a handoff was created or deleted
 * after it. It also deletes texts that were updated in between, because an update doesn't change
 * the hub's generation.
 */
export function Deletion<Preview>({ subject, label, finalLabel, question, facts, movedText, preview, remove, onRemoved, onMoved, onLost, onBusy }: DeletionProps<Preview>) {
  const { t } = useTranslation();
  const change = useNoteChange(onLost);
  const { busy } = change;
  useEffect(() => {
    onBusy?.(busy);
    return () => onBusy?.(false);
  }, [busy, onBusy]);
  const [asked, setAsked] = useState<{ preview: Preview } | null>(null);
  const [moved, setMoved] = useState(false);
  // Whether the last request was the deletion and not the preview. Its failure can close the question too.
  const [removing, setRemoving] = useState(false);
  // The button comes back after a question, and then takes the focus that the question had.
  const [returning, setReturning] = useState(false);
  const questionId = useId();
  const factsId = useId();
  const startOver = () => {
    setAsked(null);
    setMoved(true);
    onMoved?.();
  };
  const ask = () => {
    setMoved(false);
    setRemoving(false);
    void change.run(preview, (answer) => {
      if (answer === null) {
        startOver();
      } else {
        setReturning(true);
        setAsked({ preview: answer });
      }
    });
  };
  const removeNow = (confirmed: Preview) => {
    setRemoving(true);
    void change.run(() => remove(confirmed), onRemoved, {
      onMoved: startOver,
      onRestored: () => setAsked(null),
      // What the page shows may be gone. Another attempt begins with a new preview.
      onUnsure: () => { setAsked(null); onLost?.(); },
    });
  };
  return (
    <div className="handoff-deletion">
      {asked === null ? <>
        <button key="ask" type="button" className="secondary-button" autoFocus={returning} disabled={change.busy} onClick={ask}>{label}</button>
        {moved && movedText !== null ? <Notice>{movedText}</Notice> : null}
        {change.failure === null ? null
          : removing ? <Unsaved error={change.failure.error} subject={subject} />
          : <Notice>{refusalText(change.failure.error, subject, t)}</Notice>}
      </> : (
        <div role="group" aria-label={label} className="draft-review">
          <p id={questionId}>{question(asked.preview)}</p>
          <dl id={factsId}>{facts}</dl>
          {change.failure === null ? null : <Unsaved error={change.failure.error} subject={subject} />}
          <div className="draft-review-actions">
            <button type="button" className="primary-button" aria-describedby={`${questionId} ${factsId}`} disabled={change.busy} onClick={() => removeNow(asked.preview)}>{finalLabel}</button>
            {/* The safe choice has the focus. Its description says what is asked, which the focus alone would pass over. */}
            <button type="button" className="secondary-button" aria-describedby={`${questionId} ${factsId}`} autoFocus disabled={change.busy} onClick={() => { change.clear(); setAsked(null); }}>{t("handoffs.cancel")}</button>
          </div>
        </div>
      )}
    </div>
  );
}

interface DeleteHandoffProps {
  handoff: Handoff;
  repositoryId: string;
  repository: string;
  onDeleted: () => void;
  /** Reads the handoff again. */
  onReread: () => void;
  onLost: () => void;
  onBusy: (busy: boolean) => void;
}

export function DeleteHandoff({ handoff, repositoryId, repository, onDeleted, onReread, onLost, onBusy }: DeleteHandoffProps) {
  const { t } = useTranslation();
  const { note_id } = handoff;
  // What the page showed when the person began to delete.
  const [seen, setSeen] = useState(handoff);
  return (
    <Deletion
      subject="handoff" label={t("handoffs.delete")} finalLabel={t("handoffs.deleteFinal")}
      movedText={sameHead(handoff, seen) ? null : t("handoffs.newer")}
      question={() => t("handoffs.deleteQuestion")}
      facts={<>
        <dt>{t("operator.repository")}</dt><dd><bdi>{repository}</bdi></dd>
        <dt>{t("handoffs.checkedTask")}</dt><dd><bdi>{handoff.untrusted_data.task}</bdi></dd>
      </>}
      preview={async () => {
        setSeen(handoff);
        const answer = await previewHandoffDeletion({ repository_id: repositoryId, note_id });
        return sameHead(answer, handoff) ? answer : null;
      }}
      remove={({ stream, head_sequence }) => deleteHandoff({ repository_id: repositoryId, stream, note_id, expected_head: head_sequence })}
      onRemoved={onDeleted} onMoved={onReread} onLost={onLost} onBusy={onBusy}
    />
  );
}
