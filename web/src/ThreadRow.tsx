import { Fragment, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { AgentName } from "./AgentName";
import type { Repository, ThreadSummary } from "./api";
import { formatWhen, formatWhenShort } from "./i18n";
import { personName } from "./people";
import { recordChoice } from "./recordName";
import { Isolated, SharedAuthor } from "./SharedAuthor";

/** The most names on a row. The conversation itself names everyone. */
const shownNames = 2;

interface Props {
  item: ThreadSummary;
  repositories: Repository[];
  /** The repository that the whole list is about, or "". */
  repositoryId: string;
  /** The participant that the whole list is about, or "". */
  participant: string;
  selected: boolean;
  onOpen: (trigger: HTMLButtonElement) => void;
}

/**
 * Who takes part besides whom the row or its list already names: people first, then agents. The
 * shared human address is left out where a person wrote, because their mail goes out under it.
 */
function others(item: ThreadSummary, participant: string): [key: string, name: ReactNode][] {
  const last = item.last_message;
  const people = new Map<string, ReactNode>();
  const add = (account: string | undefined, name: string) => {
    if (account !== last?.sender_account_id) {
      people.set(JSON.stringify([account, name]), name);
    }
  };
  for (const author of item.authors ?? []) {
    add(author.sender_account_id, author.sender_display_name || author.sender_username!);
  }
  for (const person of item.people ?? []) {
    add(person.id, personName(person));
  }
  const personWrote = (item.authors ?? []).length > 0;
  const agents = item.participants.filter((name) => name !== participant && name !== last?.sender && !(name === "human" && personWrote));
  return [...people, ...agents.map((name): [string, ReactNode] => [name, <AgentName name={name} label={item.participant_labels?.[name]} />])];
}

/** One conversation in the list of mail. */
export function ThreadRow({ item, repositories, repositoryId, participant, selected, onOpen }: Props) {
  const { t, i18n } = useTranslation();
  const repository = repositories.find((candidate) => candidate.id === item.repository_id);
  // A conversation of another project is in this one's list if a message was sent from here or to here.
  const related = repository === undefined || repository.id === repositoryId ? undefined : repositories.find((candidate) => candidate.id === repositoryId);
  const last = item.last_message;
  const names = others(item, participant);
  const hidden = names.length - shownNames;
  const unreadToYou = item.to_you?.unread ?? 0;
  return (
    <button
      type="button"
      className="thread-row"
      aria-current={selected ? "true" : undefined}
      data-unread={item.unread > 0 || unreadToYou > 0 ? "yes" : "no"}
      onClick={(event) => onOpen(event.currentTarget)}
    >
      <span className="thread-row-top"><strong><bdi>{item.subject}</bdi></strong><time dateTime={item.last_at} title={formatWhen(item.last_at, i18n.language)}>{formatWhenShort(item.last_at, i18n.language)}</time></span>
      <span className="thread-origin">
        {repository === undefined ? null : <bdi className="thread-repository">{recordChoice(repository, repositories, t)}</bdi>}
        <span>{t("inbox.count", { count: item.count })}</span>
        {last === undefined ? null : (
          <span className="thread-last"><Isolated
            text={(slots) => t("operator.lastFrom", slots)}
            values={{ name: last.sender_account_id === undefined ? <AgentName name={last.sender} label={last.label} />
              : last.sender_connector === undefined ? last.sender_display_name || last.sender_username
                : <SharedAuthor person={last.sender_display_name || last.sender_username} sender={last.sender_connector} locale={undefined} /> }}
          /></span>
        )}
      </span>
      {item.match !== undefined ? (
        <span className="thread-match">
          <span className="thread-match-meta">
            <span>{item.match.sender_account_id ? <SharedAuthor person={item.match.sender_display_name || item.match.sender_username} sender={item.match.sender_connector ?? item.match.sender} locale={item.match.sender_correspondence_locale} /> : <AgentName name={item.match.sender} label={item.participant_labels?.[item.match.sender]} />}</span>
            <time dateTime={item.match.created_at}>{formatWhen(item.match.created_at, i18n.language)}</time>
          </span>
          <span className="message-search-snippet" dir="auto">{item.match.snippet}</span>
        </span>
      ) : null}
      {names.length === 0 && related === undefined && item.to_you === undefined && item.unread === 0 ? null : (
        <span className="thread-row-bottom">
          {names.length === 0 ? null : (
            <span className="thread-participants">
              <span>{names.slice(0, shownNames).map(([key, name], index) => <Fragment key={key}>{index > 0 ? ", " : null}<bdi>{name}</bdi></Fragment>)}</span>
              {hidden > 0 ? <span dir="ltr">{`+${hidden}`}</span> : null}
            </span>
          )}
          {related === undefined ? null : (
            <span className="thread-related"><Isolated text={(slots) => t("operator.alsoRelated", slots)} values={{ repository: recordChoice(related, repositories, t) }} /></span>
          )}
          {item.to_you === undefined ? null : (
            <span className="thread-to-you" data-unread={unreadToYou > 0 ? "yes" : "no"}>
              {t("people.toYou")}{unreadToYou > 0 ? `: ${t("operator.unread", { count: unreadToYou })}` : null}
            </span>
          )}
          {item.unread > 0 ? <span data-unread="yes">{t("operator.unread", { count: item.unread })}</span> : null}
        </span>
      )}
      <span className="sr-only">{t("operator.openThread", { subject: item.subject })}</span>
    </button>
  );
}
