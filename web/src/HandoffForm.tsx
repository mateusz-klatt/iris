import { useRef, useState } from "react";
import { useTranslation } from "react-i18next";

import { ChangeForm, CheckedContent, ContentFields, EditForm, type HandoffEditing } from "./HandoffChange";
import { sentContent, validContent, validTask } from "./handoffDraft";
import { Notice } from "./HandoffParts";
import { mayHaveChanged, mayHaveLostAccess, refusalOf } from "./handoffRefusals";
import { listHandoffs, readHandoff, recordHandoff, type HandoffHeadVersion, type HandoffsPage, type NewHandoff, type NoteScope, type RecordedHandoff } from "./notesApi";
import { noteWords } from "./noteWords";
import { useNoteChange } from "./useNoteChange";

/** What came of an attempt. With `unsure` nobody knows yet whether the note was or will be created. */
type Created =
  | { kind: "saved"; answer: RecordedHandoff }
  | { kind: "exists"; noteId: string }
  | { kind: "free"; page: HandoffsPage; unsure: boolean }
  | { kind: "unread"; unsure: boolean };

/**
 * Reads the list again, and looks for the name. `sent` is the create that got no answer. It is absent
 * when the hub refused to create because the list had changed.
 */
async function lookUp(scope: NoteScope, task: string, sent: NewHandoff | undefined): Promise<Created> {
  try {
    const page = await listHandoffs(scope);
    try {
      return { kind: "exists", noteId: (await readHandoff(scope, { task })).note_id };
    } catch (error) {
      if (refusalOf(error).code !== "not_found") {
        throw error;
      }
      // A create changes the generation. While it is the same, the hub can still be about to make the one that was sent.
      return { kind: "free", page, unsure: page.stream === sent?.stream && page.creation_generation === sent.creation_generation };
    }
  } catch (error) {
    if (mayHaveLostAccess(error)) {
      throw error;
    }
    return { kind: "unread", unsure: sent !== undefined };
  }
}

/**
 * Creates a note. When the list has changed since it was read, or when the hub gave no answer, this
 * looks for the name. It never creates a second time by itself: the person decides.
 *
 * `unanswered` holds what was sent without an answer, by name, until the hub has said whether the note
 * is there. Until then another attempt only looks for the name.
 */
async function create(scope: NoteScope, draft: NewHandoff, unanswered: Map<string, NewHandoff>): Promise<Created> {
  const { task } = draft;
  if (!unanswered.has(task)) {
    try {
      return { kind: "saved", answer: await recordHandoff(scope, draft) };
    } catch (error) {
      const { code, details } = refusalOf(error);
      if (code === "conflict" && details?.note_id !== undefined) {
        return { kind: "exists", noteId: details.note_id };
      }
      if (mayHaveChanged(error)) {
        unanswered.set(task, draft);
      } else if (code !== "stale_generation") {
        throw error;
      }
    }
  }
  const found = await lookUp(scope, task, unanswered.get(task));
  if (found.kind !== "unread") {
    unanswered.delete(task);
  }
  return found;
}

interface CreateProps {
  scope: NoteScope;
  /** The name of the repository. Absent for a person's own notes. */
  repository?: string;
  /** The newest page of the list, or the last one that was shown. */
  page: HandoffsPage;
  /** Whether the list shows that page, and no request runs. */
  current: boolean;
  onOpen: (noteId: string, saved?: HandoffHeadVersion) => void;
  /** Called after a refusal that can mean that the person may no longer read the list. */
  onLost: () => void;
  onCancel: () => void;
}

export function CreateHandoff({ scope, repository, page, current, onOpen, onLost, onCancel }: CreateProps) {
  const { t } = useTranslation();
  const { kind } = scope;
  const words = noteWords[kind];
  const change = useNoteChange(onLost);
  const [draft, setDraft] = useState({ task: "", text: "", commit: "" });
  // What the last attempt found out, for the name that it was about.
  const [found, setFound] = useState<{ task: string; result: Created } | null>(null);
  // The page that create read, until the list has a newer one.
  const [fresh, setFresh] = useState<{ instead: HandoffsPage; page: HandoffsPage } | null>(null);
  const unanswered = useRef(new Map<string, NewHandoff>());
  const { stream, creation_generation, can_record } = fresh?.instead === page ? fresh.page : page;
  const { task } = draft;
  const validName = validTask(task);
  const result = found?.task === task ? found.result : undefined;

  const save = () => {
    setFound(null);
    void change.run(
      () => create(scope, { stream, task, creation_generation, ...sentContent(draft) }, unanswered.current),
      (created) => {
        if (created.kind === "saved") {
          onOpen(created.answer.note_id, created.answer);
          return;
        }
        setFound({ task, result: created });
        if (created.kind === "free") {
          setFresh({ instead: page, page: created.page });
        }
      },
    );
  };
  return (
    <ChangeForm
      title={t(words.create)} kind={kind} subject="scope" intro={<p>{t(words.warning)}</p>}
      // A list that has changed doesn't change what will be sent, so the check stays open.
      basis="" ready={current && can_record && validName && validContent(draft, kind)}
      change={change} repository={repository} task={task} checked={<CheckedContent {...draft} />}
      onSave={save} onCancel={onCancel}
      notice={!can_record ? <Notice>{t(words.forbidden)}</Notice>
        : result?.kind === "exists" ? <Notice key="exists">
          <p>{t(words.exists)}</p>
          <button type="button" className="secondary-button" onClick={() => onOpen(result.noteId)}>{t("handoffs.openExisting")}</button>
        </Notice>
        : result?.kind === "free" ? <Notice key="free">{t(result.unsure ? "handoffs.unsaved.unsure" : words.stillFree)}</Notice>
        : result?.kind === "unread" ? <Notice key="unread">{t(result.unsure ? "handoffs.unsaved.unsure" : words.listChanged)}</Notice> : null}
    >
      <label htmlFor="iris-handoff-task">{t(words.name)}</label>
      <input id="iris-handoff-task" name="task" autoComplete="off" autoCapitalize="none" spellCheck={false} value={task} aria-invalid={task !== "" && !validName} aria-describedby="iris-handoff-task-note" onChange={(event) => setDraft({ ...draft, task: event.target.value })} />
      <small id="iris-handoff-task-note" data-state={task !== "" && !validName ? "error" : undefined}>{t("handoffs.taskHint")}</small>
      <ContentFields kind={kind} value={draft} onChange={(content) => setDraft({ ...draft, ...content })} />
    </ChangeForm>
  );
}

export function UpdateHandoff(editing: HandoffEditing) {
  const { t } = useTranslation();
  const { scope } = editing;
  const words = noteWords[scope.kind];
  const [draft, setDraft] = useState({ text: editing.handoff.untrusted_data.text ?? "", commit: "" });
  return (
    <EditForm
      {...editing} title={t("handoffs.update")} intro={<p>{t(words.warning)}</p>} newerText={t(words.newerDraft)}
      ready={validContent(draft, scope.kind)} checked={<CheckedContent {...draft} />}
      send={(head) => recordHandoff(scope, { ...head, ...sentContent(draft) })}
    >
      <ContentFields kind={scope.kind} value={draft} onChange={setDraft} />
    </EditForm>
  );
}
