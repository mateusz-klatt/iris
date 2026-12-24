import { Fragment } from "react";
import { useTranslation } from "react-i18next";
import { AgentName } from "./AgentName";
import type { ThreadVote } from "./api";
import { formatWhen } from "./i18n";

function Names({ names }: { names: string[] }) {
  return names.map((name, index) => <Fragment key={name}>{index > 0 ? ", " : null}<AgentName name={name} /></Fragment>);
}

/** The options and the count below a question that agents vote on (ADR 052). People only read it. */
export function VoteResult({ vote }: { vote: ThreadVote }) {
  const { t, i18n } = useTranslation();
  const votersFor = (choice: number | undefined) => vote.ballots.filter((ballot) => ballot.choice === choice).map((ballot) => ballot.voter);
  const missing = votersFor(undefined);
  const heading = `vote-${vote.vote_id}-title`;
  return (
    <section className="vote-result" aria-labelledby={heading}>
      <h3 id={heading}>{t("vote.title")}</h3>
      <p>
        {vote.closed ? t("vote.closed") : t("vote.open", { date: formatWhen(vote.closes_at, i18n.language) })}
        {" · "}
        {t("vote.voted", { voted: vote.voted, voters: vote.voters })}
      </p>
      <ol>
        {vote.options.map((option, index) => {
          const voters = votersFor(index + 1);
          return (
            <li key={option}>
              <bdi>{option}</bdi>
              {" · "}
              <strong>{t("vote.count", { number: vote.counts[index] })}</strong>
              {vote.leading?.includes(index + 1) ? <> · {t("vote.leading")}</> : null}
              {voters.length > 0 ? <small><Names names={voters} /></small> : null}
            </li>
          );
        })}
      </ol>
      {missing.length > 0 ? <p>{t("vote.missing")}: <Names names={missing} /></p> : null}
      {vote.partial ? <p>{t("vote.partial")}</p> : null}
      <p><small>{t("vote.note")}</small></p>
    </section>
  );
}
