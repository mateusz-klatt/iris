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
});
