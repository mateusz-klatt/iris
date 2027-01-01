import { useState } from "react";
import { useTranslation } from "react-i18next";

import { ChangeForm, CheckedContent, ContentFields, EditForm, type HandoffEditing } from "./HandoffChange";
import { sentContent, validContent, validTask } from "./handoffDraft";
import { Notice } from "./HandoffParts";
import { refusalOf } from "./handoffRefusals";
import { listHandoffs, readHandoff, recordHandoff, type HandoffsPage, type NewHandoff } from "./notesApi";
import { useNoteChange } from "./useNoteChange";

type Created =
  | { kind: "saved"; noteId: string; sequence: number }
  | { kind: "exists"; noteId: string }
  | { kind: "free"; page: HandoffsPage };

/**
 * Creates a handoff. When the list has changed since it was read, this reads it again and looks for
 * the task. It never creates a second time by itself: the person decides.
 */
async function create(draft: NewHandoff): Promise<Created> {
  const { repository_id, task } = draft;
  try {
    const { note_id, head_sequence } = await recordHandoff(draft);
    return { kind: "saved", noteId: note_id, sequence: head_sequence };
  } catch (error) {
    const { code, details } = refusalOf(error);
    if (code === "conflict" && details?.note_id !== undefined) {
      return { kind: "exists", noteId: details.note_id };
    }
    if (code !== "stale_generation") {
      throw error;
    }
  }
  const page = await listHandoffs({ repository_id });
  try {
    return { kind: "exists", noteId: (await readHandoff({ repository_id, task })).note_id };
  } catch (error) {
    if (refusalOf(error).code !== "not_found") {
      throw error;
    }
    return { kind: "free", page };
  }
}

interface CreateProps {
  repositoryId: string;
  repository: string;
  /** The newest page of the list, or the last one that was shown. */
  page: HandoffsPage;
  /** Whether the list shows that page, and no request runs. */
  current: boolean;
  onOpen: (noteId: string, savedAs?: number) => void;
  onCancel: () => void;
}

export function CreateHandoff({ repositoryId, repository, page, current, onOpen, onCancel }: CreateProps) {
  const { t } = useTranslation();
  const change = useNoteChange();
  const [draft, setDraft] = useState({ task: "", text: "", commit: "" });
  // What the last attempt found out, for the task that it was about.
  const [found, setFound] = useState<{ task: string; result: Created } | null>(null);
  // The page that create read, until the list has a newer one.
  const [fresh, setFresh] = useState<{ instead: HandoffsPage; page: HandoffsPage } | null>(null);
  const { stream, creation_generation, can_record } = fresh?.instead === page ? fresh.page : page;
  const { task } = draft;
  const validName = validTask(task);
  const result = found?.task === task ? found.result : undefined;

  const save = () => {
    setFound(null);
    void change.run(
      () => create({ repository_id: repositoryId, stream, task, creation_generation, ...sentContent(draft) }),
      (answer) => {
        if (answer.kind === "saved") {
          onOpen(answer.noteId, answer.sequence);
          return;
        }
        setFound({ task, result: answer });
        if (answer.kind === "free") {
          setFresh({ instead: page, page: answer.page });
        }
      },
    );
  };
  return (
    <ChangeForm
      title={t("handoffs.create")} subject="repository" intro={<p>{t("handoffs.warning")}</p>}
      draft={[draft]} ready={current && can_record && validName && validContent(draft)}
      change={change} repository={repository} task={task} checked={<CheckedContent {...draft} />}
      onSave={save} onCancel={onCancel}
      notice={!can_record ? <Notice>{t("handoffs.unsaved.forbidden")}</Notice>
        : result?.kind === "exists" ? <Notice key="exists">
          <p>{t("handoffs.exists")}</p>
          <button type="button" className="secondary-button" onClick={() => onOpen(result.noteId)}>{t("handoffs.openExisting")}</button>
        </Notice>
        : result?.kind === "free" ? <Notice key="free">{t("handoffs.stillFree")}</Notice> : null}
    >
      <label htmlFor="iris-handoff-task">{t("handoffs.task")}</label>
      <input id="iris-handoff-task" name="task" autoComplete="off" autoCapitalize="none" spellCheck={false} value={task} aria-invalid={task !== "" && !validName} aria-describedby="iris-handoff-task-note" onChange={(event) => setDraft({ ...draft, task: event.target.value })} />
      <small id="iris-handoff-task-note" data-state={task !== "" && !validName ? "error" : undefined}>{t("handoffs.taskHint")}</small>
      <ContentFields value={draft} onChange={(content) => setDraft({ ...draft, ...content })} />
    </ChangeForm>
  );
}

export function UpdateHandoff(editing: HandoffEditing) {
  const { t } = useTranslation();
  const [draft, setDraft] = useState({ text: editing.handoff.untrusted_data.text ?? "", commit: "" });
  return (
    <EditForm
      {...editing} title={t("handoffs.update")} intro={<p>{t("handoffs.warning")}</p>} newerText={t("handoffs.newerDraft")}
      draft={[draft]} ready={validContent(draft)} checked={<CheckedContent {...draft} />}
      send={(head) => recordHandoff({ ...head, ...sentContent(draft) })}
    >
      <ContentFields value={draft} onChange={setDraft} />
    </EditForm>
  );
}
