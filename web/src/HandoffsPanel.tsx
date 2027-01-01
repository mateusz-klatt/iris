import { useCallback, useEffect, useRef, useState, type ReactNode, type RefObject } from "react";
import { useTranslation } from "react-i18next";
import type { TFunction } from "i18next";

import { ApiError, type Repository } from "./api";
import type { HandoffTarget } from "./consoleRoute";
import { focusLost } from "./focusLost";
import { formatWhen, formatWhenShort } from "./i18n";
import { listHandoffs, readHandoff, readHandoffHistory, type NoteUntrusted, type NoteVersion } from "./notesApi";
import { recordChoice } from "./recordName";
import { useNotePages } from "./useNotePages";
import "./handoffs.css";

interface Props {
  repositories: Repository[];
  target: HandoffTarget;
  onNavigate: (target: HandoffTarget) => void;
}

const stateKeys = {
  fact: "handoffs.applies",
  withdrawn: "handoffs.withdrawn",
  no_fact: "handoffs.nothingApplies",
} as const;

// A version in the history says what it was, not what applies now.
const entryKeys = {
  fact: "handoffs.entry",
  withdrawn: "handoffs.withdrawal",
} as const;

const authorKeys = {
  agent: "handoffs.agent",
  person: "handoffs.person",
  assistant: "handoffs.assistant",
} as const;

const refusalKeys = new Map([
  ["notes_off", "handoffs.refused.notesOff"],
  ["forbidden", "handoffs.refused.forbidden"],
  ["not_found", "handoffs.refused.notFound"],
  ["scope_closed isolated", "handoffs.refused.isolated"],
  ["scope_closed purge", "handoffs.refused.purge"],
  ["scope_closed retirement", "handoffs.refused.retirement"],
  ["temporarily_unavailable", "handoffs.refused.unavailable"],
  ["history_expired", "handoffs.refused.expired"],
]);

function refusalText(error: unknown, t: TFunction): string {
  const refusal = error instanceof ApiError ? error.refusal : undefined;
  const name = refusal?.code === "scope_closed" ? `scope_closed ${refusal.details?.reason}` : refusal?.code;
  return t(refusalKeys.get(String(name)) ?? "handoffs.failed");
}

function Refused({ error, onRetry }: { error: unknown; onRetry: () => void }) {
  const { t } = useTranslation();
  return (
    <div className="state-panel state-error" role="alert">
      <p>{refusalText(error, t)}</p>
      <button type="button" className="primary-button" onClick={onRetry}>{t("operator.retry")}</button>
    </div>
  );
}

function When({ at }: { at: string }) {
  const { i18n } = useTranslation();
  return <time dateTime={at}>{formatWhen(at, i18n.language)}</time>;
}

function Author({ version, untrusted }: { version: NoteVersion; untrusted: NoteUntrusted }) {
  const { t } = useTranslation();
  return <>
    {t(authorKeys[version.author.kind])} · <bdi>{untrusted.author_name}</bdi>
    {untrusted.connector ? <> · <bdi>{untrusted.connector}</bdi></> : null}
  </>;
}

/** What is known about one version, with the rows of `children` after it. */
function Facts({ version, untrusted, children }: { version: NoteVersion | undefined; untrusted: NoteUntrusted; children?: ReactNode }) {
  const { t } = useTranslation();
  return (
    <dl className="handoff-facts">
      {version === undefined ? null : <>
        <dt>{t("handoffs.author")}</dt><dd><Author version={version} untrusted={untrusted} /></dd>
        {untrusted.client ? <><dt>{t("handoffs.client")}</dt><dd><bdi>{untrusted.client}</bdi></dd></> : null}
        <dt>{t("handoffs.recorded")}</dt><dd><When at={version.recorded_at} /></dd>
        <dt>{t("handoffs.from")}</dt><dd><When at={version.valid_from} /></dd>
        <dt>{t("handoffs.until")}</dt><dd>{version.valid_until ? <When at={version.valid_until} /> : t("handoffs.noEnd")}</dd>
        {untrusted.source_commit ? <><dt>{t("handoffs.commit")}</dt><dd><bdi>{untrusted.source_commit}</bdi></dd></> : null}
      </>}
      {children}
    </dl>
  );
}

/** The text exactly as it was written. It is never Markdown, and nothing in it becomes a link. */
function PlainText({ text }: { text: string | undefined }) {
  const { t } = useTranslation();
  return text === undefined ? <p>{t("handoffs.noText")}</p> : <pre className="handoff-text"><bdi>{text}</bdi></pre>;
}

interface ListProps {
  repositoryId: string;
  name: string;
  heading: RefObject<HTMLHeadingElement | null>;
  onOpen: (noteId: string) => void;
}

function HandoffList({ repositoryId, name, heading, onOpen }: ListProps) {
  const { t, i18n } = useTranslation();
  const list = useNotePages(useCallback(
    (before: string | undefined, signal: AbortSignal) => listHandoffs({ repository_id: repositoryId, before }, signal),
    [repositoryId],
  ));
  const last = list.pages.at(-1);
  const handoffs = list.pages.flatMap((page) => page.handoffs);
  return (
    <section aria-label={t("handoffs.list")} aria-busy={list.busy}>
      <div className="panel-heading">
        <h2 ref={heading} tabIndex={-1}><bdi>{name}</bdi></h2>
        <button type="button" className="secondary-button" onClick={list.refresh}>{t("handoffs.refresh")}</button>
      </div>
      {last !== undefined && handoffs.length === 0 ? <p className="state-panel">{t("handoffs.empty")}</p> : null}
      {handoffs.length === 0 ? null : (
        <ul className="vote-list">
          {handoffs.map(({ note_id, state, version, bytes, untrusted_data }) => (
            <li key={note_id} className="vote-row">
              <div>
                <button type="button" className="vote-question" onClick={() => onOpen(note_id)}><bdi>{untrusted_data.task}</bdi></button>
                {version === undefined ? null : (
                  <time dateTime={version.recorded_at} title={formatWhen(version.recorded_at, i18n.language)}>{formatWhenShort(version.recorded_at, i18n.language)}</time>
                )}
              </div>
              <p>
                <strong>{t(stateKeys[state])}</strong>
                {version === undefined ? null : <>
                  <span><Author version={version} untrusted={untrusted_data} /></span>
                  <span>{t("handoffs.version", { number: version.sequence })}</span>
                </>}
                <span>{t("handoffs.bytes", { number: bytes })}</span>
              </p>
            </li>
          ))}
        </ul>
      )}
      {list.failure !== null ? <Refused error={list.failure.error} onRetry={list.retry} />
        : last === undefined ? <p className="state-panel" role="status">{t("handoffs.loading")}</p>
        : last.next ? <button type="button" className="back-link" onClick={() => list.more(last.next!)}>{t("handoffs.more")}</button> : null}
    </section>
  );
}

function HandoffHistory({ repositoryId, noteId }: { repositoryId: string; noteId: string }) {
  const { t } = useTranslation();
  const history = useNotePages(useCallback(
    (before: string | undefined, signal: AbortSignal) => readHandoffHistory({ repository_id: repositoryId, note_id: noteId, before }, signal),
    [repositoryId, noteId],
  ));
  const last = history.pages.at(-1);
  const versions = history.pages.flatMap((page) => page.versions);
  return (
    <section aria-label={t("handoffs.history")} aria-busy={history.busy}>
      <div className="panel-heading"><h2>{t("handoffs.history")}</h2></div>
      {last !== undefined && versions.length === 0 ? <p className="state-panel">{t("handoffs.noVersions")}</p> : null}
      {versions.length === 0 ? null : (
        <ol className="vote-list">
          {versions.map((version) => (
            <li key={version.sequence} className="handoff-body">
              <p><strong>{t("handoffs.version", { number: version.sequence })}</strong> · {t(entryKeys[version.state])}</p>
              <PlainText text={version.untrusted_data.text} />
              <Facts version={version} untrusted={version.untrusted_data} />
            </li>
          ))}
        </ol>
      )}
      {history.failure !== null ? <Refused error={history.failure.error} onRetry={history.retry} />
        : last === undefined ? <p className="state-panel" role="status">{t("handoffs.historyLoading")}</p>
        : last.next ? <button type="button" className="back-link" onClick={() => history.more(last.next!)}>{t("handoffs.older")}</button> : null}
    </section>
  );
}

interface ViewProps {
  repositoryId: string;
  noteId: string;
  heading: RefObject<HTMLHeadingElement | null>;
  onBack: () => void;
}

function HandoffView({ repositoryId, noteId, heading, onBack }: ViewProps) {
  const { t } = useTranslation();
  const reading = useNotePages(useCallback(
    (_before: string | undefined, signal: AbortSignal) => readHandoff({ repository_id: repositoryId, note_id: noteId }, signal),
    [repositoryId, noteId],
  ));
  // A refresh reads the history again too, from its first page.
  const [round, setRound] = useState(0);
  const [handoff] = reading.pages;
  return (
    <>
      <button type="button" className="back-link" onClick={onBack}>{t("handoffs.back")}</button>
      <section aria-label={t("handoffs.one")} aria-busy={reading.busy}>
        <div className="panel-heading">
          <h2 ref={heading} tabIndex={-1}>{handoff === undefined ? t("handoffs.one") : <bdi>{handoff.untrusted_data.task}</bdi>}</h2>
          <button type="button" className="secondary-button" onClick={() => { reading.refresh(); setRound((count) => count + 1); }}>{t("handoffs.refresh")}</button>
        </div>
        {reading.failure !== null ? <Refused error={reading.failure.error} onRetry={reading.retry} />
          : handoff === undefined ? <p className="state-panel" role="status">{t("handoffs.opening")}</p> : (
            <div className="handoff-body">
              <p>{t("handoffs.unchecked")}</p>
              <PlainText text={handoff.untrusted_data.text} />
              <Facts version={handoff.version} untrusted={handoff.untrusted_data}>
                <dt>{t("handoffs.state")}</dt><dd>{t(stateKeys[handoff.state])}</dd>
                <dt>{t("handoffs.earliest")}</dt><dd><When at={handoff.earliest} /></dd>
                <dt>{t("handoffs.latest")}</dt><dd><When at={handoff.latest} /></dd>
              </Facts>
            </div>
          )}
      </section>
      {handoff === undefined ? null : <HandoffHistory key={round} repositoryId={repositoryId} noteId={noteId} />}
    </>
  );
}

/** The handoffs of one repository (ADR 057). They are read when the page opens and on request, never live. */
export function HandoffsPanel({ repositories, target, onNavigate }: Props) {
  const { t } = useTranslation();
  const { repositoryId, noteId } = target;
  const panel = useRef<HTMLDivElement>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  const shownNote = useRef(noteId);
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
  return (
    <div ref={panel} className="panel handoffs-panel">
      <label className="handoff-picker">
        {t("operator.repository")}
        <select id="iris-handoffs-repository" name="handoffs_repository" value={repositoryId ?? ""} onChange={(event) => onNavigate(event.target.value === "" ? {} : { repositoryId: event.target.value })}>
          <option value="">{t("handoffs.choose")}</option>
          {/* An address can name a repository that this account can't see. The hub then says so. */}
          {repositoryId !== undefined && chosen === undefined ? <option value={repositoryId}>{repositoryId}</option> : null}
          {choices.map(({ id, name }) => <option key={id} value={id}>{name}</option>)}
        </select>
      </label>
      {repositoryId === undefined ? <p className="state-panel">{t("handoffs.chooseHint")}</p>
        : noteId === undefined ? <HandoffList key={repositoryId} repositoryId={repositoryId} name={chosen?.name ?? repositoryId} heading={heading} onOpen={(id) => onNavigate({ repositoryId, noteId: id })} />
        : <HandoffView key={`${repositoryId} ${noteId}`} repositoryId={repositoryId} noteId={noteId} heading={heading} onBack={() => onNavigate({ repositoryId })} />}
    </div>
  );
}
