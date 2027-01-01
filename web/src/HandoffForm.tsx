import { useState } from "react";
import { useTranslation } from "react-i18next";

import { ChangeForm, CheckedContent, ContentFields, EditForm, type HandoffEditing } from "./HandoffChange";
import { sentContent, validContent, validTask } from "./handoffDraft";
import { Notice } from "./HandoffParts";
import { mayHaveLostAccess, refusalOf } from "./handoffRefusals";
import { listHandoffs, readHandoff, recordHandoff, type HandoffHeadVersion, type HandoffsPage, type NewHandoff, type RecordedHandoff } from "./notesApi";
import { useNoteChange } from "./useNoteChange";

type Created =
  | { kind: "saved"; answer: RecordedHandoff }
  | { kind: "exists"; noteId: string }
  | { kind: "free"; page: HandoffsPage }
  | { kind: "unread" };

/** Reads the list again after the hub refused to create because it had changed, and looks for the task. */
async function lookUp(repository_id: string, task: string): Promise<Created> {
  try {
    const page = await listHandoffs({ repository_id });
    try {
      return { kind: "exists", noteId: (await readHandoff({ repository_id, task })).note_id };
    } catch (error) {
      if (refusalOf(error).code !== "not_found") {
        throw error;
      }
      return { kind: "free", page };
    }
  } catch (error) {
    if (mayHaveLostAccess(error)) {
      throw error;
    }
    return { kind: "unread" };
  }
}

/**
 * Creates a handoff. When the list has changed since it was read, this looks for the task. It never
 * creates a second time by itself: the person decides.
 */
async function create(draft: NewHandoff): Promise<Created> {
  try {
    return { kind: "saved", answer: await recordHandoff(draft) };
  } catch (error) {
    const { code, details } = refusalOf(error);
    if (code === "conflict" && details?.note_id !== undefined) {
      return { kind: "exists", noteId: details.note_id };
    }
    if (code !== "stale_generation") {
      throw error;
    }
  }
  return lookUp(draft.repository_id, draft.task);
}

interface CreateProps {
  repositoryId: string;
  repository: string;
  /** The newest page of the list, or the last one that was shown. */
  page: HandoffsPage;
  /** Whether the list shows that page, and no request runs. */
  current: boolean;
  onOpen: (noteId: string, saved?: HandoffHeadVersion) => void;
  /** Called after a refusal that can mean that the person may no longer read the list. */
  onLost: () => void;
  onCancel: () => void;
}

export function CreateHandoff({ repositoryId, repository, page, current, onOpen, onLost, onCancel }: CreateProps) {
  const { t } = useTranslation();
  const change = useNoteChange(onLost);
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
      title={t("handoffs.create")} subject="repository" intro={<p>{t("handoffs.warning")}</p>}
      // A list that has changed doesn't change what will be sent, so the check stays open.
      basis="" ready={current && can_record && validName && validContent(draft)}
      change={change} repository={repository} task={task} checked={<CheckedContent {...draft} />}
      onSave={save} onCancel={onCancel}
      notice={!can_record ? <Notice>{t("handoffs.unsaved.forbidden")}</Notice>
        : result?.kind === "exists" ? <Notice key="exists">
          <p>{t("handoffs.exists")}</p>
          <button type="button" className="secondary-button" onClick={() => onOpen(result.noteId)}>{t("handoffs.openExisting")}</button>
        </Notice>
        : result?.kind === "free" ? <Notice key="free">{t("handoffs.stillFree")}</Notice>
        : result?.kind === "unread" ? <Notice key="unread">{t("handoffs.unsaved.listChanged")}</Notice> : null}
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
      ready={validContent(draft)} checked={<CheckedContent {...draft} />}
      send={(head) => recordHandoff({ ...head, ...sentContent(draft) })}
    >
      <ContentFields value={draft} onChange={setDraft} />
    </EditForm>
  );
}
