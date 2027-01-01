import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";

import type { Repository } from "./api";
import type { HandoffTarget } from "./consoleRoute";
import { focusLost } from "./focusLost";
import { HandoffList } from "./HandoffList";
import { Status } from "./HandoffParts";
import { DeleteAll } from "./HandoffScope";
import { HandoffView } from "./HandoffView";
import type { HandoffHeadVersion } from "./notesApi";
import { recordChoice } from "./recordName";
import "./handoffs.css";

interface Props {
  repositories: Repository[];
  /** Whether the hub serves handoffs. Without them an operator can only delete what is stored. */
  served: boolean;
  isOperator: boolean;
  target: HandoffTarget;
  onNavigate: (target: HandoffTarget) => void;
}

function StoredHandoffs({ repositoryId, repository }: { repositoryId: string; repository: string }) {
  const { t } = useTranslation();
  const heading = useRef<HTMLHeadingElement>(null);
  const [deleted, setDeleted] = useState(false);
  return (
    <section aria-label={t("handoffs.title")}>
      <div className="panel-heading"><h2 ref={heading} tabIndex={-1}><bdi>{repository}</bdi></h2></div>
      <Status>{deleted ? t("handoffs.purging") : ""}</Status>
      {deleted ? null : <DeleteAll repositoryId={repositoryId} repository={repository} onDeleted={() => { setDeleted(true); heading.current!.focus(); }} />}
    </section>
  );
}

/** The handoffs of one repository (ADR 057). They are read when the page opens and on request, never live. */
export function HandoffsPanel({ repositories, served, isOperator, target, onNavigate }: Props) {
  const { t } = useTranslation();
  const { repositoryId, noteId } = target;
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

  const choices = repositories.filter((repository) => repository.kind !== "outside")
    .map((repository) => ({ id: repository.id, name: recordChoice(repository, repositories, t) }));
  const chosen = choices.find((choice) => choice.id === repositoryId);
  const name = chosen?.name ?? repositoryId!;
  return (
    <div ref={panel} className="panel handoffs-panel">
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
      {repositoryId === undefined ? (served ? <p className="state-panel">{t("handoffs.chooseHint")}</p> : null)
        : !served ? <StoredHandoffs key={repositoryId} repositoryId={repositoryId} repository={name} />
        : noteId === undefined ? (
          <HandoffList
            key={repositoryId} repositoryId={repositoryId} repository={name} isOperator={isOperator} heading={heading}
            onOpen={(id, version) => {
              setSaved({ noteId: id, version });
              onNavigate({ repositoryId, noteId: id });
            }}
          />
        ) : (
          <HandoffView
            key={`${repositoryId} ${noteId}`} repositoryId={repositoryId} repository={name} noteId={noteId} isOperator={isOperator} heading={heading}
            saved={saved?.noteId === noteId ? saved.version : undefined}
            onSaved={(version) => setSaved({ noteId, version })} onBack={() => onNavigate({ repositoryId })}
          />
        )}
    </div>
  );
}
