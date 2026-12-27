import { useCallback, useState } from "react";
import { useTranslation } from "react-i18next";

import { listVotes, type ListedVote, type Repository } from "./api";
import { formatWhen, formatWhenShort } from "./i18n";
import { recordChoice } from "./recordName";
import { useSteadyRead } from "./useSteadyRead";

interface Props {
  /** Whether the page is shown. Nothing is read while it is not. */
  active: boolean;
  repositories: Repository[];
  /** Changes whenever the hub reports a change, so the list is read again. */
  revision: number;
  onOpenThread: (id: string, trigger: HTMLButtonElement) => void;
}

/** The votes among agents (ADR 052), open ones first. People only read them. */
export function VotesPanel({ active, repositories, revision, onOpenThread }: Props) {
  const { t, i18n } = useTranslation();
  const [pages, setPages] = useState(1);
  const [list, setList] = useState<{ votes: ListedVote[]; more: boolean } | null>(null);
  const [failed, setFailed] = useState(false);
  const read = useCallback(async (signal: AbortSignal) => {
    try {
      // Every read walks all the opened pages from the start, because a vote moves when it closes. One
      // that closes between two pages is on both, and the later page has its newer state and place.
      const votes = new Map<string, ListedVote>();
      let before = "";
      for (let page = 0; page < pages && (page === 0 || before !== ""); page++) {
        const answer = await listVotes({ before }, signal);
        for (const vote of answer.votes) {
          votes.delete(vote.vote_id);
          votes.set(vote.vote_id, vote);
        }
        before = answer.next;
      }
      setList({ votes: [...votes.values()], more: before !== "" });
      setFailed(false);
    } catch {
      if (!signal.aborted) {
        setFailed(true);
      }
    }
  }, [pages]);
  const readAgain = useSteadyRead(active ? read : null, revision);

  return (
    <section className="panel votes-panel" aria-label={t("vote.list")}>
      {failed ? (
        <div className="state-panel state-error" role="alert">
          <p>{t("operator.loadError")}</p>
          <button type="button" className="primary-button" onClick={readAgain}>{t("operator.retry")}</button>
        </div>
      ) : null}
      {list === null ? (failed ? null : <p className="state-panel" role="status">{t("vote.loading")}</p>) : (
        <>
          {list.votes.length === 0 ? <p className="state-panel">{t("vote.empty")}</p> : (
            <ul className="vote-list">
              {list.votes.map((vote) => {
                const repository = repositories.find((item) => item.id === vote.repository_id);
                return (
                  <li key={vote.vote_id} className="vote-row" data-closed={vote.closed ? "yes" : "no"}>
                    <div>
                      <button type="button" className="vote-question" onClick={(event) => onOpenThread(vote.thread_id, event.currentTarget)}>
                        <bdi>{vote.subject || vote.vote_id}</bdi>
                      </button>
                      <time dateTime={vote.asked_at} title={formatWhen(vote.asked_at, i18n.language)}>{formatWhenShort(vote.asked_at, i18n.language)}</time>
                    </div>
                    <p>
                      <strong>{vote.closed ? t("vote.closed") : t("vote.open", { date: formatWhen(vote.closes_at, i18n.language) })}</strong>
                      <span>{t("vote.voted", { voted: vote.voted, voters: vote.voters })}</span>
                      {repository === undefined ? null : <bdi>{recordChoice(repository, repositories, t)}</bdi>}
                    </p>
                    <ol>
                      {vote.options.map((option, index) => (
                        <li key={option}>
                          <bdi>{option}</bdi> <strong>{t("vote.count", { number: vote.counts[index] })}</strong>
                          {vote.leading?.includes(index + 1) ? <> · {t("vote.leading")}</> : null}
                        </li>
                      ))}
                    </ol>
                    {vote.partial ? <p>{t("vote.partial")}</p> : null}
                  </li>
                );
              })}
            </ul>
          )}
          {list.more ? <button type="button" className="back-link" onClick={() => setPages((opened) => opened + 1)}>{t("vote.older")}</button> : null}
        </>
      )}
    </section>
  );
}
