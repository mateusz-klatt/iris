import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import type { Repository } from "./api";
import type { HandoffTarget } from "./consoleRoute";
import { focusLost } from "./focusLost";
import { HandoffList } from "./HandoffList";
import { ScopeName, Status } from "./HandoffParts";
import { DeleteAll } from "./HandoffScope";
import { HandoffView } from "./HandoffView";
import type { HandoffHeadVersion, NoteScope } from "./notesApi";
import { noteWords } from "./noteWords";
import { recordChoice } from "./recordName";
import "./handoffs.css";

/** What a hub that serves no notes still has stored. It can only be deleted. */
export function StoredHandoffs({ scope, repository }: { scope: NoteScope; repository?: string }) {
  const { t } = useTranslation();
  const words = noteWords[scope.kind];
  const heading = useRef<HTMLHeadingElement>(null);
  const [deleted, setDeleted] = useState(false);
  return (
    <section aria-label={t(words.title)}>
      <div className="panel-heading"><h2 ref={heading} tabIndex={-1}><ScopeName repository={repository} /></h2></div>
      {/* The page of handoffs says so above the choice of a repository. */}
      {scope.kind === "handoffs" || deleted ? null : <p className="readonly-notice handoff-review">{t("preferences.off")}</p>}
      <Status>{deleted ? t(words.purging) : ""}</Status>
      {deleted ? null : <DeleteAll scope={scope} repository={repository} onDeleted={() => { setDeleted(true); heading.current!.focus(); }} />}
    </section>
  );
}

interface NotesPanelProps {
  /** Whose notes are shown. Absent while there is nothing to list. Needs a stable identity. */
  scope: NoteScope | undefined;
  /** The name of the repository. Absent for a person's own notes. */
  repository?: string;
  /** Whether this account may do what only an operator does in a repository. */
  canManage: boolean;
  noteId: string | undefined;
  /** Takes the note to open, or nothing for the list. */
  onShow: (noteId?: string) => void;
  /** What stands above the notes. */
  children?: ReactNode;
}

/** A list of notes, or the one that is open in its place. They are read when the page opens and on request, never live. */
export function NotesPanel({ scope, repository, canManage, noteId, onShow, children }: NotesPanelProps) {
  const panel = useRef<HTMLDivElement>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  const shownNote = useRef(noteId);
  const [saved, setSaved] = useState<{ noteId: string; version: HandoffHeadVersion | undefined } | null>(null);
  useEffect(() => {
    // The button that led here is gone with its page.
    if (shownNote.current !== noteId && focusLost(panel.current!)) {
      heading.current?.focus();
    }
    shownNote.current = noteId;
  }, [noteId]);
  return (
    <div ref={panel} className="panel handoffs-panel">
      {children}
      {/* The keys make another repository, or another note, start anew. */}
      {scope === undefined ? null : noteId === undefined ? (
        <HandoffList
          key={JSON.stringify(scope)} scope={scope} repository={repository} canManage={canManage} heading={heading}
          onOpen={(id, version) => {
            setSaved({ noteId: id, version });
            onShow(id);
          }}
        />
      ) : (
        <HandoffView
          key={JSON.stringify([scope, noteId])} scope={scope} repository={repository} noteId={noteId} canManage={canManage} heading={heading}
          saved={saved?.noteId === noteId ? saved.version : undefined}
          onSaved={(version) => setSaved({ noteId, version })} onBack={() => onShow()}
        />
      )}
    </div>
  );
}

interface Props {
  repositories: Repository[];
  /** Whether the hub serves handoffs. Without them an operator can only delete what is stored. */
  served: boolean;
  isOperator: boolean;
  target: HandoffTarget;
  onNavigate: (target: HandoffTarget) => void;
}

/** The handoffs of one repository (ADR 057). */
export function HandoffsPanel({ repositories, served, isOperator, target, onNavigate }: Props) {
  const { t } = useTranslation();
  const { repositoryId, noteId } = target;
  const scope = useMemo((): NoteScope | undefined => repositoryId === undefined ? undefined : { kind: "handoffs", repositoryId }, [repositoryId]);
  const choices = repositories.filter((repository) => repository.kind !== "outside")
    .map((repository) => ({ id: repository.id, name: recordChoice(repository, repositories, t) }));
  const chosen = choices.find((choice) => choice.id === repositoryId);
  const name = chosen?.name ?? repositoryId;
  return (
    <NotesPanel scope={served ? scope : undefined} repository={name} canManage={isOperator} noteId={noteId} onShow={(id) => onNavigate({ repositoryId, noteId: id })}>
      {served ? null : <p className="readonly-notice handoff-review">{t("handoffs.off")}</p>}
      <label className="handoff-picker">
        {t("operator.repository")}
        <select id="iris-handoffs-repository" name="handoffs_repository" value={repositoryId ?? ""} onChange={(event) => onNavigate(event.target.value === "" ? {} : { repositoryId: event.target.value })}>
          <option value="">{t("handoffs.choose")}</option>
          {/* An address can name a repository that this account can't see. The hub then says so. */}
          {repositoryId !== undefined && chosen === undefined ? <option value={repositoryId} dir="auto">{repositoryId}</option> : null}
          {/* An option can't hold a <bdi>. */}
          {choices.map(({ id, name: choice }) => <option key={id} value={id} dir="auto">{choice}</option>)}
        </select>
      </label>
      {scope === undefined ? (served ? <p className="state-panel">{t("handoffs.chooseHint")}</p> : null)
        : served ? null : <StoredHandoffs key={repositoryId} scope={scope} repository={name} />}
    </NotesPanel>
  );
}
