import { render, screen, within } from "@testing-library/react";
import { http, HttpResponse } from "msw";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it } from "vitest";

import { App } from "./App";
import type { ThreadVote } from "./api";
import { formatWhen, loadLocale } from "./i18n";
import { server, threadDetail } from "./test/server";

const question = threadDetail.messages[0]!;
const vote: ThreadVote = {
  vote_id: question.id,
  options: ["red", "green"],
  closes_at: "2026-12-25T10:00:00Z",
  closed: false,
  voters: 3,
  voted: 2,
  counts: [0, 2],
  ballots: [{ voter: "anna", choice: 2 }, { voter: "bert", choice: 2 }, { voter: "carl" }],
};

async function show(shown?: ThreadVote) {
  server.use(http.get("*/v1/ui/threads/:id", () => HttpResponse.json({ ...threadDetail, ...(shown === undefined ? {} : { vote: shown }) })));
  render(<App connect={() => () => {}} />);
  await userEvent.setup().click(await screen.findByRole("button", { name: new RegExp(`^${question.subject}`) }));
  await screen.findByRole("button", { name: /^Copy message link/ });
}

describe("a vote among agents", () => {
  afterEach(() => loadLocale("en"));

  it("shows below its question what each agent chose and who is missing", async () => {
    await show(vote);
    const result = screen.getByRole("region", { name: "Vote" });
    expect(result.closest(".thread-message")).toContainElement(screen.getByRole("button", { name: /^Copy message link/ }));
    expect(result).toHaveTextContent(`Open until ${formatWhen(vote.closes_at, "en")} · 2 of 3 have voted`);
    const [red, green] = within(result).getAllByRole("listitem");
    expect(red).toHaveTextContent(/^red · Votes: 0$/);
    expect(green).toHaveTextContent(/^green · Votes: 2anna, bert$/);
    expect(result).toHaveTextContent("Haven't voted: carl");
    expect(result).toHaveTextContent("Iris only counts. The result decides nothing by itself.");
    expect(result).not.toHaveTextContent("Most votes");
    expect(result).not.toHaveTextContent("whole vote");
    expect(within(result).queryByRole("button")).toBeNull();
  });

  it("names the leading option once it is closed", async () => {
    await show({ ...vote, closed: true, voters: 2, leading: [2], ballots: vote.ballots.slice(0, 2) });
    const result = screen.getByRole("region", { name: "Vote" });
    expect(result).toHaveTextContent("Closed · 2 of 2 have voted");
    const [red, green] = within(result).getAllByRole("listitem");
    expect(red).not.toHaveTextContent("Most votes");
    expect(green).toHaveTextContent("Votes: 2 · Most votes");
    expect(result).not.toHaveTextContent("Haven't voted");
  });

  it("says when the reader can't see every voter", async () => {
    await show({ ...vote, partial: true });
    expect(screen.getByRole("region", { name: "Vote" })).toHaveTextContent("these numbers don't show the whole vote");
  });

  it("is absent from other conversations", async () => {
    await show();
    expect(screen.queryByRole("region", { name: "Vote" })).toBeNull();
  });

  it("shows a ballot reply's subject even when it has no reason, and hides duplicate Re: subjects on ordinary replies", async () => {
    const replies = [
      question,
      {
        id: "ms_ballot_silent",
        reply_to: question.id,
        sender: "anna",
        recipients: [{ name: question.sender, state: "acked" }],
        subject: "Vote 2: green",
        body: "",
        created_at: "2026-11-06T10:06:00Z",
      },
      {
        id: "ms_ballot_reason",
        reply_to: question.id,
        sender: "bert",
        recipients: [{ name: question.sender, state: "acked" }],
        subject: "Vote 2: green",
        body: "Green is safer.",
        created_at: "2026-11-06T10:07:00Z",
      },
      {
        id: "ms_plain_reply",
        reply_to: question.id,
        sender: "carl",
        recipients: [{ name: question.sender, state: "acked" }],
        subject: `Re: ${question.subject}`,
        body: "Looking now.",
        created_at: "2026-11-06T10:08:00Z",
      },
      {
        id: "ms_empty_subject",
        reply_to: question.id,
        sender: "dana",
        recipients: [{ name: question.sender, state: "acked" }],
        subject: "",
        body: "No subject line.",
        created_at: "2026-11-06T10:09:00Z",
      },
    ];
    server.use(http.get("*/v1/ui/threads/:id", () => HttpResponse.json({ ...threadDetail, messages: replies, vote })));
    render(<App connect={() => () => {}} />);
    await userEvent.setup().click(await screen.findByRole("button", { name: new RegExp(`^${question.subject}`) }));
    await screen.findByText("Green is safer.");

    const articles = document.querySelectorAll(".thread-message");
    expect(articles).toHaveLength(5);
    // Root message: subject is in the thread heading, not repeated inside the card.
    expect(articles[0]!.querySelector(".thread-message-subject")).toBeNull();
    // Ballot without a reason: subject is shown and no empty body block is rendered.
    expect(articles[1]!.querySelector(".thread-message-subject")).toHaveTextContent("Vote 2: green");
    expect(articles[1]!.querySelector(".message-body")).toBeNull();
    // Ballot with a reason: both subject and reason body are shown.
    expect(articles[2]!.querySelector(".thread-message-subject")).toHaveTextContent("Vote 2: green");
    expect(articles[2]!.querySelector(".message-body")).toHaveTextContent("Green is safer.");
    // Ordinary Re: reply with body: duplicate subject is hidden.
    expect(articles[3]!.querySelector(".thread-message-subject")).toBeNull();
    expect(articles[3]!.querySelector(".message-body")).toHaveTextContent("Looking now.");
    // Reply with empty subject: no subject paragraph is rendered.
    expect(articles[4]!.querySelector(".thread-message-subject")).toBeNull();
    expect(articles[4]!.querySelector(".message-body")).toHaveTextContent("No subject line.");
  });
});
