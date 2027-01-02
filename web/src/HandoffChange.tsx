import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { maxTextBytes, textBytes, validCommit, type ContentDraft } from "./handoffDraft";
import { Notice, PlainText, RepositoryRow, Unsaved } from "./HandoffParts";
import type { Subject } from "./handoffRefusals";
import type { Handoff, HandoffHead, NoteKind, NoteScope, RecordedHandoff } from "./notesApi";
import { noteWords } from "./noteWords";
import { useReview } from "./review";
import { useNoteChange, type NoteChange } from "./useNoteChange";

interface ChangeFormProps {
  title: string;
  kind: NoteKind;
  subject: Subject;
  /** What is always shown above the fields and above the check. */
  intro: ReactNode;
  /** What the change is based on. Another one closes the check, so that the person checks again. */
  basis: string;
  /** Whether the draft can be sent as it is. */
  ready: boolean;
  change: NoteChange;
  /** What else stands in the way. */
  notice: ReactNode;
  /** The name of the repository. Absent for a person's own note. */
  repository?: string;
  task: string;
  /** What the check shows after the repository and the name of the note. */
  checked: ReactNode;
  onSave: () => void;
  onCancel: () => void;
  /** The fields. They keep nothing themselves, because the check takes their place. */
  children: ReactNode;
}

/** A form in two steps: the fields, and then a check of exactly what will be sent. */
export function ChangeForm({ title, kind, subject, intro, basis, ready, change, notice, repository, task, checked, onSave, onCancel, children }: ChangeFormProps) {
  const { t } = useTranslation();
  const review = useReview(basis);
  const form = useRef<HTMLFormElement>(null);
  const heading = useId();
  useEffect(() => {
    // Not a button: an Enter key that is still held down would press it before anybody has read.
    form.current!.querySelector<HTMLElement>(review.open ? "h4" : "input, textarea")!.focus();
  }, [review.open]);
  return (
    <form ref={form} className="settings-form handoff-form" aria-label={title} noValidate onSubmit={(event) => { event.preventDefault(); review.start(); }}>
      <h3>{title}</h3>
      {intro}
      {review.open ? (
        <section key="check" className="draft-review" aria-labelledby={heading}>
          <h4 id={heading} tabIndex={-1}>{t("handoffs.check")}</h4>
          <dl>
            <RepositoryRow name={repository} />
            <dt>{t(noteWords[kind].checkedName)}</dt><dd><bdi>{task}</bdi></dd>
            {checked}
          </dl>
        </section>
      ) : children}
      {notice}
      {change.failure === null ? null : <Unsaved error={change.failure.error} kind={kind} subject={subject} />}
      {review.open ? (
        <div key="save" className="draft-review-actions">
          <button type="button" className="primary-button" disabled={change.busy || !ready} onClick={onSave}>{t("handoffs.save")}</button>
          <button type="button" className="secondary-button" disabled={change.busy} onClick={review.stop}>{t("handoffs.edit")}</button>
        </div>
      ) : (
        <div key="review" className="draft-review-actions">
          <button type="submit" className="primary-button" disabled={change.busy || !ready}>{t("handoffs.review")}</button>
          <button type="button" className="secondary-button" disabled={change.busy} onClick={onCancel}>{t("handoffs.cancel")}</button>
        </div>
      )}
    </form>
  );
}

/** The fields for the text and, in a handoff, for the commit. A person's own note is about no commit. */
export function ContentFields({ kind, value, onChange }: { kind: NoteKind; value: ContentDraft; onChange: (value: ContentDraft) => void }) {
  const { t } = useTranslation();
  const used = textBytes(value.text);
  const max = maxTextBytes[kind];
  const wrongCommit = !validCommit(value.commit);
  return <>
    <label htmlFor="iris-handoff-text">{t("handoffs.text")}</label>
    <textarea id="iris-handoff-text" name="text" value={value.text} aria-invalid={used > max} aria-describedby="iris-handoff-text-note" onChange={(event) => onChange({ ...value, text: event.target.value })} />
    <small id="iris-handoff-text-note" data-state={used > max ? "error" : undefined}>{t("handoffs.used", { used, max })}</small>
    {kind === "preferences" ? null : <>
      <label htmlFor="iris-handoff-commit">{t("handoffs.commitOptional")}</label>
      <input id="iris-handoff-commit" name="source_commit" autoComplete="off" spellCheck={false} value={value.commit} aria-invalid={wrongCommit} aria-describedby="iris-handoff-commit-note" onChange={(event) => onChange({ ...value, commit: event.target.value })} />
      <small id="iris-handoff-commit-note" data-state={wrongCommit ? "error" : undefined}>{t("handoffs.commitHint")}</small>
    </>}
  </>;
}

export function CheckedContent({ text, commit }: ContentDraft) {
  const { t } = useTranslation();
  return <>
    <dt>{t("handoffs.text")}</dt><dd><PlainText text={text} /></dd>
    {commit === "" ? null : <><dt>{t("handoffs.commit")}</dt><dd><bdi>{commit}</bdi></dd></>}
  </>;
}

/** What every change of an open note needs from its page. */
export interface HandoffEditing {
  /** The note that is shown. */
  handoff: Handoff;
  scope: NoteScope;
  /** The name of the repository. Absent for a person's own note. */
  repository?: string;
  /** Whether the page shows the newest version that it knows of, and no request runs. */
  current: boolean;
  /** Whether the page shows another version than when the form was opened. */
  newer: boolean;
  onSaved: (answer: RecordedHandoff) => void;
  /** Reads the note again. */
  onReread: () => void;
  /** Called after a refusal that can mean that the person may no longer read the note. */
  onLost: () => void;
  onCancel: () => void;
}

interface EditFormProps extends HandoffEditing {
  title: string;
  intro: ReactNode;
  newerText: string;
  ready: boolean;
  checked: ReactNode;
  send: (head: HandoffHead) => Promise<RecordedHandoff>;
  children: ReactNode;
}

/**
 * A change of the newest version that the person has seen. After a conflict they check it again.
 * They also do after a change that got no answer, because it may have been made. Nothing is sent
 * then until the page has read the note again.
 */
export function EditForm({ handoff, scope, repository, current, newer, onSaved, onReread, onLost, onCancel, newerText, ready, send, ...form }: EditFormProps) {
  const change = useNoteChange(onLost);
  const { stream, note_id, head_sequence } = handoff;
  // The page can show another version by the time that a change fails than when it was sent.
  const shown = useRef(handoff);
  shown.current = handoff;
  // How many changes got no answer, and what was shown when the last of them failed. Each successful
  // read gives a new object, also when the hub's answer is the same.
  const [unsure, setUnsure] = useState<{ count: number; shown?: Handoff }>({ count: 0 });
  const onUnsure = () => {
    setUnsure({ count: unsure.count + 1, shown: shown.current });
    onReread();
  };
  return (
    <ChangeForm
      {...form} kind={scope.kind} subject="note" change={change} repository={repository} task={handoff.untrusted_data.task}
      basis={`${stream} ${head_sequence} ${unsure.count}`} ready={ready && current && handoff !== unsure.shown}
      notice={newer ? <Notice>{newerText}</Notice> : null}
      onSave={() => void change.run(() => send({ stream, note_id, expected_head: head_sequence }), onSaved, { onMoved: onReread, onUnsure })}
      onCancel={onCancel}
    />
  );
}
