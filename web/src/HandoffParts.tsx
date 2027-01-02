import { useEffect, useRef, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { focusLost } from "./focusLost";
import { changeText, refusalText, type Subject } from "./handoffRefusals";
import { formatWhen } from "./i18n";
import type { NoteState, NoteUntrusted, NoteVersion } from "./notesApi";

const stateKeys = {
  fact: "handoffs.applies",
  withdrawn: "handoffs.withdrawn",
  no_fact: "handoffs.nothingApplies",
} as const;

const authorKeys = {
  agent: "handoffs.agent",
  person: "handoffs.person",
  assistant: "handoffs.assistant",
} as const;

export function Refused({ error, subject, disabled, onRetry }: { error: unknown; subject: Subject; disabled?: boolean; onRetry: () => void }) {
  const { t } = useTranslation();
  return (
    <div className="state-panel state-error" role="alert">
      <p>{refusalText(error, subject, t)}</p>
      <button type="button" data-retry className="primary-button" disabled={disabled} onClick={onRetry}>{t("operator.retry")}</button>
    </div>
  );
}

/** What stands in the way of a change. It takes the focus if the button that was pressed lost it. */
export function Notice({ children }: { children: ReactNode }) {
  const box = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (focusLost(box.current!)) {
      box.current!.focus();
    }
  }, []);
  return <div ref={box} className="readonly-notice" role="alert" tabIndex={-1}>{children}</div>;
}

export function Unsaved({ error, subject }: { error: unknown; subject: Subject }) {
  const { t, i18n } = useTranslation();
  return <Notice>{changeText(error, subject, t, i18n.language)}</Notice>;
}

/** Stays on the page, so that a screen reader hears each new text. */
export function Status({ children }: { children: string }) {
  return <p className="form-status handoff-status" role="status">{children}</p>;
}

/** Whether a handoff applies now. */
export function State({ of }: { of: NoteState }) {
  const { t } = useTranslation();
  return t(stateKeys[of]);
}

export function When({ at }: { at: string }) {
  const { i18n } = useTranslation();
  return <time dateTime={at}>{formatWhen(at, i18n.language)}</time>;
}

/** The kind of the author, then the names that the hub knows. It may know none, as of a person who has set no name. */
export function Author({ version, untrusted }: { version: NoteVersion; untrusted: NoteUntrusted }) {
  const { t } = useTranslation();
  return <>
    {t(authorKeys[version.author.kind])}
    {untrusted.author_name ? <> · <bdi>{untrusted.author_name}</bdi></> : null}
    {untrusted.connector ? <> · <bdi>{untrusted.connector}</bdi></> : null}
  </>;
}

/** What is known about one version, with the rows of `children` after it. */
export function Facts({ version, untrusted, children }: { version: NoteVersion | undefined; untrusted: NoteUntrusted; children?: ReactNode }) {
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

/** A text exactly as it was written. It is never Markdown, and nothing in it becomes a link. */
export function PlainText({ text }: { text: string }) {
  return <pre className="handoff-text"><bdi>{text}</bdi></pre>;
}
