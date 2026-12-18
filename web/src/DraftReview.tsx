import { useEffect, useId, useLayoutEffect, useRef, useState, type KeyboardEvent } from "react";
import { useTranslation } from "react-i18next";

import { applyMarkdownFormat, type MarkdownFormat } from "./markdownFormat";
import { MessageBody } from "./MessageBody";
import { personName } from "./people";
import type { Person } from "./api";
import type { Review } from "./review";

const wideEditorQuery = "(min-width: 900px)";

function useWideEditor(): boolean {
  const [wide, setWide] = useState(() => window.matchMedia(wideEditorQuery).matches);
  useEffect(() => {
    const media = window.matchMedia(wideEditorQuery);
    const sync = () => setWide(media.matches);
    sync();
    media.addEventListener("change", sync);
    return () => media.removeEventListener("change", sync);
  }, []);
  return wide;
}

const formatButtons: readonly {
  format: MarkdownFormat;
  labelKey: `markdown.${"heading" | "bold" | "italic" | "inlineCode" | "link" | "bulletedList" | "codeBlock"}`;
}[] = [
  { format: "heading", labelKey: "markdown.heading" },
  { format: "bold", labelKey: "markdown.bold" },
  { format: "italic", labelKey: "markdown.italic" },
  { format: "inlineCode", labelKey: "markdown.inlineCode" },
  { format: "link", labelKey: "markdown.link" },
  { format: "bulletedList", labelKey: "markdown.bulletedList" },
  { format: "codeBlock", labelKey: "markdown.codeBlock" },
];

/**
 * DraftBody is the message field with Markdown formatting buttons and the same safe renderer the
 * thread uses. Wide screens show edit and preview side by side; narrow screens keep Edit and
 * Preview tabs. Ctrl+Enter or Command+Enter submits the form, which opens the review.
 */
export function DraftBody({ value, onChange }: { value: string; onChange: (value: string) => void }) {
  const { t } = useTranslation();
  const wide = useWideEditor();
  const [previewing, setPreviewing] = useState(false);
  const field = useId();
  const hint = useId();
  const textareaRef = useRef<HTMLTextAreaElement>(null);
  const pendingSelection = useRef<{ start: number; end: number } | null>(null);

  useLayoutEffect(() => {
    const pending = pendingSelection.current;
    if (pending !== null) {
      pendingSelection.current = null;
      const box = textareaRef.current!;
      box.focus();
      box.setSelectionRange(pending.start, pending.end);
    }
  }, [value]);

  const applyFormat = (format: MarkdownFormat) => {
    const box = textareaRef.current!;
    const formatted = applyMarkdownFormat(value, box.selectionStart, box.selectionEnd, format);
    pendingSelection.current = { start: formatted.selectionStart, end: formatted.selectionEnd };
    onChange(formatted.value);
  };

  const onKeyDown = (event: KeyboardEvent<HTMLTextAreaElement>) => {
    if (event.key === "Enter" && (event.ctrlKey || event.metaKey)) {
      event.preventDefault();
      event.currentTarget.form?.requestSubmit();
    }
  };
  return (
    <div className="draft-body">
      {!wide ? (
        <div className="draft-mode" role="group" aria-label={t("markdown.mode")}>
          <button type="button" aria-pressed={!previewing} onClick={() => setPreviewing(false)}>
            {t("markdown.edit")}
          </button>
          <button type="button" aria-pressed={previewing} onClick={() => setPreviewing(true)}>
            {t("markdown.preview")}
          </button>
        </div>
      ) : null}
      <div className={wide ? "draft-panes draft-panes-split" : "draft-panes"}>
        {wide || !previewing ? (
          <div className="draft-editor-pane">
            <div className="markdown-toolbar" role="toolbar" aria-label={t("markdown.formatting")}>
              {formatButtons.map(({ format, labelKey }) => (
                <button key={format} type="button" onClick={() => applyFormat(format)}>
                  {t(labelKey)}
                </button>
              ))}
            </div>
            <label>
              {t("operator.body")}
              <textarea ref={textareaRef} id={field} name="body" value={value} aria-describedby={hint} onChange={(event) => onChange(event.target.value)} onKeyDown={onKeyDown} />
            </label>
          </div>
        ) : null}
        {wide || previewing ? (
          <div className="draft-preview" role="region" aria-label={t("markdown.preview")}>
            {value.trim().length > 0 ? <MessageBody body={value} /> : <p>{t("markdown.emptyPreview")}</p>}
          </div>
        ) : null}
      </div>
      <small id={hint}>{t("markdown.shortcutHint")}</small>
    </div>
  );
}

interface DraftReviewProps {
  review: Review;
  recipients: string[];
  /** The people it names. They are no sessions, so nothing wakes for them. */
  people?: Person[];
  /** The repository it is sent from, when the console chose it. */
  from?: string;
  subject: string;
  body: string;
  /** Whether the hub can take the draft as it is; the caller keeps the byte limits. */
  sendable: boolean;
  /** The id of the alert that says why the draft cannot be reviewed, if one is shown. */
  blockedBy?: string;
  sending: boolean;
  sendLabel: string;
  onSend: () => void;
}

/**
 * DraftReview is the form's last step. Closed, it is the submit button that opens the review.
 * Open, it shows each recipient, the subject and the rendered body, and only then offers Send.
 */
export function DraftReview({ review, recipients, people = [], from, subject, body, sendable, blockedBy, sending, sendLabel, onSend }: DraftReviewProps) {
  const { t } = useTranslation();
  const send = useRef<HTMLButtonElement>(null);
  const title = useId();
  useEffect(() => {
    if (review.open) {
      send.current?.focus();
    }
  }, [review.open]);
  if (!review.open) {
    return (
      <button type="submit" className="primary-button" disabled={sending || !sendable} aria-describedby={blockedBy}>
        {t("operator.review")}
      </button>
    );
  }
  const sessionCount = recipients.filter((recipient) => recipient !== "human" && !recipient.startsWith("human:")).length;
  return (
    <section className="draft-review" aria-labelledby={title}>
      <h4 id={title}>{t("operator.reviewTitle")}</h4>
      <dl>
        <dt>{t("operator.recipients")}</dt>
        <dd>
          <ul>
            {recipients.map((name) => (
              <li key={name}>{name}</li>
            ))}
            {people.map((person) => (
              <li key={`person ${person.id}`}><bdi>{personName(person)}</bdi> (<bdi>{person.username}</bdi>)</li>
            ))}
          </ul>
        </dd>
        {from === undefined ? null : <>
          <dt>{t("console.composeRepository")}</dt>
          <dd>{from}</dd>
        </>}
        <dt>{t("operator.subject")}</dt>
        <dd>{subject}</dd>
      </dl>
      {sessionCount > 0 ? <p className="draft-review-wake">{t("operator.reviewWakeNotice", { count: sessionCount })}</p> : null}
      <MessageBody body={body} />
      <div className="draft-review-actions">
        <button ref={send} type="button" className="primary-button" disabled={sending || !sendable} onClick={onSend}>
          {sendLabel}
        </button>
        <button type="button" onClick={review.stop}>
          {t("operator.reviewBack")}
        </button>
      </div>
    </section>
  );
}
