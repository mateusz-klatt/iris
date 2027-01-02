import { useCallback, useRef, useState, type RefObject } from "react";
import { useTranslation } from "react-i18next";

import { CreateHandoff } from "./HandoffForm";
import { Author, Refused, ScopeName, State, Status } from "./HandoffParts";
import { refusalOf } from "./handoffRefusals";
import { DeleteAll, Sharing, StopSharing } from "./HandoffScope";
import { formatWhen, formatWhenShort } from "./i18n";
import { listHandoffs, type HandoffHeadVersion, type HandoffsPage, type NoteScope } from "./notesApi";
import { noteWords } from "./noteWords";
import { useNotePages } from "./useNotePages";

/**
 * What an operator, or a person with their own notes, can still do while the hub doesn't list the
 * notes for this reason. The hub lets a deletion and an end of sharing pass where it refuses
 * everything else. An isolated repository is shared with nobody already. Nor does the hub share
 * anything while notes are turned off, and it refuses to change the sharing then.
 */
function closedTools(error: unknown): { purge: boolean; stopSharing: boolean } {
  const { code, details } = refusalOf(error);
  const waits = code === "temporarily_unavailable" || (code === "scope_closed" && details?.reason === "recovery_pending");
  return { purge: waits || code === "notes_off" || (code === "scope_closed" && details?.reason === "isolated"), stopSharing: waits };
}

interface ListProps {
  /** Needs a stable identity. */
  scope: NoteScope;
  /** The name of the repository. Absent for a person's own notes. */
  repository?: string;
  /** Whether this account may delete all. Once the hub has listed the notes, its answer says so instead. */
  canManage: boolean;
  heading: RefObject<HTMLHeadingElement | null>;
  onOpen: (noteId: string, saved?: HandoffHeadVersion) => void;
}

export function HandoffList({ scope, repository, canManage, heading, onOpen }: ListProps) {
  const { t, i18n } = useTranslation();
  const words = noteWords[scope.kind];
  const section = useRef<HTMLElement>(null);
  const list = useNotePages(section, useCallback(
    (before: string | undefined, signal: AbortSignal) => listHandoffs(scope, { before }, signal),
    [scope],
  ));
  const { last, pages, failure, lastFailure, busy } = list;
  // The page that the form was opened for. The form holds only what the person typed, so it keeps
  // its draft whatever the hub answers.
  const [creating, setCreating] = useState<HandoffsPage | null>(null);
  const [deleting, setDeleting] = useState(false);
  const current = last !== undefined && failure === null && !busy;
  // The last answer decides, so that a tool stays open while the list is read again.
  const closed = lastFailure !== null && (last?.can_manage ?? canManage) ? closedTools(lastFailure.error) : null;
  const handoffs = pages.flatMap((page) => page.handoffs);
  const focusHeading = () => heading.current!.focus();
  return (
    <section ref={section} aria-label={t(words.list)} aria-busy={busy}>
      <div className="panel-heading">
        <h2 ref={heading} tabIndex={-1}><ScopeName repository={repository} /></h2>
        <div className="handoff-buttons">
          {last?.can_record && creating === null ? <button type="button" className="secondary-button" onClick={() => setCreating(last)}>{t(words.create)}</button> : null}
          <button type="button" className="secondary-button" disabled={deleting} onClick={list.refresh}>{t("handoffs.refresh")}</button>
        </div>
      </div>
      {/* The page of handoffs has its hint above the panel. */}
      {scope.kind === "preferences" ? <p className="note-hint">{t("preferences.hint")}</p> : null}
      <Status>{busy ? t(words.loading) : failure !== null ? "" : t(pages.length > 1 ? words.grown : words.loaded)}</Status>
      {last?.can_manage && last.sharing_review ? <p className="readonly-notice handoff-review">{t("handoffs.sharingReview")}</p> : null}
      {creating === null ? null : (
        <CreateHandoff
          scope={scope} repository={repository} page={last ?? creating} current={current}
          onOpen={onOpen} onLost={list.recheck} onCancel={() => { setCreating(null); focusHeading(); }}
        />
      )}
      {last !== undefined && handoffs.length === 0 ? <p className="state-panel">{t(words.empty)}</p> : null}
      {handoffs.length === 0 ? null : (
        <ul className="vote-list">
          {handoffs.map((handoff) => {
            const { note_id, state, version, bytes, untrusted_data } = handoff;
            return (
              <li key={note_id} className="vote-row">
                <div>
                  <button type="button" className="vote-question" data-new={handoff === last!.handoffs[0] ? "" : undefined} onClick={() => onOpen(note_id)}><bdi>{untrusted_data.task}</bdi></button>
                  {version === undefined ? null : (
                    <time dateTime={version.recorded_at} title={formatWhen(version.recorded_at, i18n.language)}>{formatWhenShort(version.recorded_at, i18n.language)}</time>
                  )}
                </div>
                <p>
                  <strong><State of={state} /></strong>
                  {version === undefined ? null : <>
                    <span><Author version={version} untrusted={untrusted_data} /></span>
                    <span>{t("handoffs.version", { number: version.sequence })}</span>
                  </>}
                  {bytes === undefined ? null : <span>{t("handoffs.bytes", { number: bytes })}</span>}
                </p>
              </li>
            );
          })}
        </ul>
      )}
      {failure !== null ? <Refused error={failure.error} kind={scope.kind} subject="scope" disabled={deleting} onRetry={list.retry} />
        : last?.next ? <button type="button" data-more className="back-link" disabled={busy} onClick={() => list.more(last.next!)}>{t("handoffs.more")}</button> : null}
      {scope.kind === "handoffs" ? <>
        {last?.can_manage ? <Sharing scope={scope} page={last} current={current} onSaved={list.refresh} onLost={list.recheck} /> : null}
        {closed?.stopSharing ? <StopSharing scope={scope} onLost={list.recheck} /> : null}
      </> : null}
      {last?.can_manage || closed?.purge ? (
        <DeleteAll
          scope={scope} repository={repository}
          // The rows go with the hub's answer to the deletion. They don't wait for the new list.
          onDeleted={() => { focusHeading(); list.forget(); list.refresh(); }} onLost={list.recheck} onBusy={setDeleting}
        />
      ) : null}
    </section>
  );
}
