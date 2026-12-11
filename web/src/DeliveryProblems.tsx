import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";

import { getDeliveryProblems, type DeliveryProblems as Problems } from "./api";
import { formatWhen } from "./i18n";

interface Props {
  /** The repository being viewed, or "" for the whole hub. */
  repositoryId: string;
  /** Changes whenever the hub reports a change, so the list is read again. */
  revision: number;
  onOpenThread: (id: string, trigger: HTMLButtonElement) => void;
}

/**
 * The human's own messages whose delivery is in trouble, as the hub judges them by the
 * thresholds it returns. Nothing here sends anything: a stored message stays queued for its
 * recipient, and sending it again would only make a second copy.
 */
export function DeliveryProblems({ repositoryId, revision, onOpenThread }: Props) {
  const { t, i18n } = useTranslation();
  const [problems, setProblems] = useState<Problems | null>(null);
  const [failed, setFailed] = useState(false);

  // A new revision does not abort a read in flight: the read can take longer than the hub
  // takes to change again, and aborting it each time meant the list never arrived. It reads
  // once more when it ends if the revision moved. Another repository or closing does abort.
  const latest = useRef(revision);
  // The repository's effect below sets this. On the first render it runs before that effect,
  // which then makes the first read itself, so there is nothing to read again yet.
  const readAgain = useRef(() => {});
  useEffect(() => {
    latest.current = revision;
    readAgain.current();
  }, [revision]);
  useEffect(() => {
    const controller = new AbortController();
    let running = false;
    const load = () => {
      running = true;
      const asked = latest.current;
      void getDeliveryProblems(repositoryId, controller.signal)
        .then(
          (value) => {
            setProblems(value);
            setFailed(false);
          },
          () => {
            if (!controller.signal.aborted) {
              setFailed(true);
            }
          },
        )
        .finally(() => {
          running = false;
          if (!controller.signal.aborted && latest.current !== asked) {
            load();
          }
        });
    };
    readAgain.current = () => {
      if (!running) {
        load();
      }
    };
    load();
    return () => controller.abort();
  }, [repositoryId]);

  if (failed) {
    return (
      <section id="delivery-problems" className="panel" aria-labelledby="delivery-problems-title">
        <div className="panel-heading">
          <h2 id="delivery-problems-title">{t("operator.deliveryTitle")}</h2>
        </div>
        <p role="alert">{t("operator.deliveryLoadError")}</p>
      </section>
    );
  }
  if (problems === null || problems.messages.length === 0) {
    return null;
  }
  const days = Math.round(problems.window_s / 86400);
  const minutes = Math.round(problems.wait_s / 60);
  return (
    <section id="delivery-problems" className="panel" aria-labelledby="delivery-problems-title">
      <details className="delivery-disclosure">
      <summary className="panel-heading">
        <h2 id="delivery-problems-title">{t("operator.deliveryTitle")}</h2>
        <span>{problems.messages.length}</span>
      </summary>
      <p>{t("operator.deliveryHint", { days, minutes })}</p>
      <ul className="message-list">
        {problems.messages.map((message) => (
          <li key={message.id}>
            <button type="button" className="message-row" onClick={(event) => onOpenThread(message.thread_id, event.currentTarget)}>
              <strong>{message.subject}</strong>
              {message.sender_account_id ? <span>{t("accountUi.sharedAuthor", { person: message.sender_display_name || message.sender_username, sender: message.sender_connector ?? "human" }) + (message.sender_correspondence_locale ? t("accountUi.correspondenceLabel", { locale: message.sender_correspondence_locale }) : "")}</span> : null}
              <small>
                <time dateTime={message.created_at}>{formatWhen(message.created_at, i18n.language)}</time>
              </small>
              <span className="sr-only">{t("operator.openThread", { subject: message.subject })}</span>
            </button>
            <ul>
              {message.recipients.map((recipient) => (
                <li key={recipient.name}>
                  {recipient.reason === "unreachable"
                    ? t("operator.deliveryUnreachable", { name: recipient.name, session: t(`operator.deliverySession.${sessionKey(recipient.execution)}`) })
                    : t("operator.deliveryWaiting", { name: recipient.name, minutes })}
                </li>
              ))}
            </ul>
          </li>
        ))}
      </ul>
      </details>
      {problems.more && <p>{t("operator.deliveryTruncated", { shown: problems.messages.length })}</p>}
    </section>
  );
}

function sessionKey(state: string): "lost" | "ended" | "none" {
  return state === "lost" || state === "ended" ? state : "none";
}
