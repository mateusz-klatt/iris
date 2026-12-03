import { useId } from "react";
import { useTranslation } from "react-i18next";

import type { MessageSearchHit } from "./api";
import { formatWhen } from "./i18n";

interface Props {
  results: readonly MessageSearchHit[];
  selectedMessageId?: string | null;
  onOpenMessage: (hit: MessageSearchHit, trigger: HTMLButtonElement) => void;
}

export function MessageSearchResults({ results, selectedMessageId, onOpenMessage }: Props) {
  const { t, i18n } = useTranslation();
  const listId = useId();
  if (results.length === 0) {
    return <div className="thread-empty"><h3>{t("operator.emptyMessageSearch")}</h3></div>;
  }
  return (
    <ul className="message-list">
      {results.map((hit) => {
        const snippetId = `${listId}-${hit.message_id}-snippet`;
        const dateId = `${listId}-${hit.message_id}-date`;
        return (
          <li key={hit.message_id}>
            <button type="button" className="thread-row"
              aria-current={hit.message_id === selectedMessageId ? "true" : undefined}
              aria-label={t("operator.openMessageResult", { subject: hit.subject })}
              aria-describedby={`${snippetId} ${dateId}`}
              onClick={(event) => onOpenMessage(hit, event.currentTarget)}>
              <span className="thread-row-top">
                <strong dir="auto">{hit.subject}</strong>
                <time id={dateId} dateTime={hit.created_at}>{formatWhen(hit.created_at, i18n.language)}</time>
              </span>
              <span id={snippetId} className="message-search-snippet" dir="auto">{hit.snippet}</span>
            </button>
          </li>
        );
      })}
    </ul>
  );
}
