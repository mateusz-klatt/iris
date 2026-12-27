import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { ListedVote, Repository, VotesPage } from "./api";
import { formatWhen, formatWhenShort } from "./i18n";
import { server } from "./test/server";
import { VotesPanel } from "./VotesPanel";

const iris: Repository = { id: "rp_iris", name: "iris", aliases: [] };
const open: ListedVote = {
  vote_id: "ms_open", thread_id: "ms_open", subject: "Release tonight?", asked_at: "2026-11-06T10:00:00Z", repository_id: "rp_iris",
  options: ["Tonight", "Tomorrow"], counts: [2, 1], ballots: [], voted: 3, voters: 4, closed: false, closes_at: "2026-11-06T12:00:00Z",
};
const closed: ListedVote = {
  ...open, vote_id: "ms_closed", thread_id: "ms_closed", subject: "Who reviews?", asked_at: "2026-11-05T10:00:00Z", closed: true, voted: 4, counts: [2, 2], leading: [1, 2],
};

// What the hub answers for each `before`, and every one that it was asked for.
let pages: Record<string, VotesPage>;
let asked: string[];
let refuse: boolean;

beforeEach(() => {
  pages = { "": { votes: [open, closed], next: "" } };
  asked = [];
  refuse = false;
  server.use(http.get("*/v1/ui/votes", ({ request }) => {
    const before = new URL(request.url).searchParams.get("before") ?? "";
    asked.push(before);
    return refuse ? HttpResponse.json({}, { status: 500 }) : HttpResponse.json(pages[before]);
  }));
});

function panel(props: Partial<Parameters<typeof VotesPanel>[0]> = {}) {
  return <VotesPanel active repositories={[iris]} revision={0} onOpenThread={() => {}} {...props} />;
}

const questions = () => screen.getAllByRole("button").map((button) => button.textContent);

describe("the list of votes", () => {
  it("shows each question with its state, its numbers and the way to its thread", async () => {
    const onOpenThread = vi.fn();
    render(panel({ onOpenThread }));
    expect(screen.getByRole("status")).toHaveTextContent("Loading votes…");
    const question = await screen.findByRole("button", { name: "Release tonight?" });
    expect(screen.queryByRole("status")).toBeNull();
    expect(questions()).toEqual(["Release tonight?", "Who reviews?"]);

    const row = question.closest<HTMLElement>(".vote-row")!;
    expect(row).toHaveTextContent(`Open until ${formatWhen(open.closes_at, "en")}`);
    expect(row).toHaveTextContent("3 of 4 have voted");
    expect(within(row).getByText("iris")).toBeVisible();
    expect(within(row).getByText(formatWhenShort(open.asked_at, "en"))).toHaveAttribute("title", formatWhen(open.asked_at, "en"));
    expect(within(row).getAllByRole("listitem").map((item) => item.textContent)).toEqual(["Tonight Votes: 2", "Tomorrow Votes: 1"]);

    const ended = screen.getByRole("button", { name: "Who reviews?" }).closest<HTMLElement>(".vote-row")!;
    expect(ended).toHaveTextContent("Closed");
    expect(within(ended).getAllByRole("listitem").map((item) => item.textContent)).toEqual(["Tonight Votes: 2 · Most votes", "Tomorrow Votes: 2 · Most votes"]);

    await userEvent.setup().click(question);
    expect(onOpenThread).toHaveBeenCalledExactlyOnceWith("ms_open", question);
  });

  it("shows what it can of a vote that the reader sees only in part", async () => {
    pages[""] = { votes: [{ ...open, subject: "", repository_id: undefined, partial: true }], next: "" };
    render(panel());
    const row = (await screen.findByRole("button", { name: "ms_open" })).closest<HTMLElement>(".vote-row")!;
    expect(row).toHaveTextContent("these numbers don't show the whole vote");
    expect(within(row).queryByText("iris")).toBeNull();
  });

  it("tells projects of the same name apart", async () => {
    render(panel({ repositories: [iris, { ...iris, id: "rp_fork" }] }));
    expect(await screen.findAllByText("iris · rp_iris")).toHaveLength(2);
  });

  it("says that there are none", async () => {
    pages[""] = { votes: [], next: "" };
    render(panel());
    expect(await screen.findByText("No votes yet.")).toBeVisible();
  });

  it("asks the hub only while it is shown, and again when something changed", async () => {
    const view = render(panel({ active: false }));
    view.rerender(panel({ active: false, revision: 1 }));
    expect(asked).toEqual([]);
    view.rerender(panel({ revision: 1 }));
    await screen.findByRole("button", { name: "Release tonight?" });
    expect(asked).toEqual([""]);
    pages[""] = { votes: [{ ...open, closed: true, leading: [1] }], next: "" };
    view.rerender(panel({ revision: 2 }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Release tonight?" }).closest(".vote-row")).toHaveTextContent("Closed"));
    expect(asked).toEqual(["", ""]);
  });

  it("adds older votes, and shows one that closed between two pages once, as it is now", async () => {
    const older = { ...closed, vote_id: "ms_older", thread_id: "ms_older", subject: "Which name?" };
    pages = { "": { votes: [open], next: "two" }, two: { votes: [{ ...open, closed: true, leading: [1] }, older], next: "three" }, three: { votes: [closed], next: "" } };
    const user = userEvent.setup();
    const view = render(panel());
    await user.click(await screen.findByRole("button", { name: "Older votes" }));
    await screen.findByRole("button", { name: "Which name?" });
    expect(questions()).toEqual(["Release tonight?", "Which name?", "Older votes"]);
    expect(screen.getByRole("button", { name: "Release tonight?" }).closest(".vote-row")).toHaveTextContent("Closed");
    await user.click(screen.getByRole("button", { name: "Older votes" }));
    await screen.findByRole("button", { name: "Who reviews?" });
    expect(screen.queryByRole("button", { name: "Older votes" })).toBeNull();

    // The one that closed is behind those that are still open, as on the hub.
    pages = { "": { votes: [open, { ...open, vote_id: "ms_two", subject: "Still open?" }], next: "two" }, two: { votes: [{ ...open, closed: true }, older], next: "" } };
    view.rerender(panel({ revision: 1 }));
    await waitFor(() => expect(questions()).toEqual(["Still open?", "Release tonight?", "Which name?"]));

    // Fewer pages than were opened: it stops at the last one.
    pages = { "": { votes: [older], next: "" } };
    asked = [];
    view.rerender(panel({ revision: 2 }));
    await waitFor(() => expect(questions()).toEqual(["Which name?"]));
    expect(asked).toEqual([""]);
  });

  it("offers to try again, and keeps what it has when a later read fails", async () => {
    refuse = true;
    const user = userEvent.setup();
    const view = render(panel());
    const alert = await screen.findByRole("alert");
    expect(screen.queryByRole("status")).toBeNull();
    refuse = false;
    await user.click(within(alert).getByRole("button", { name: "Try again" }));
    await screen.findByRole("button", { name: "Release tonight?" });
    expect(screen.queryByRole("alert")).toBeNull();
    refuse = true;
    view.rerender(panel({ revision: 1 }));
    expect(await screen.findByRole("alert")).toBeVisible();
    expect(screen.getByRole("button", { name: "Release tonight?" })).toBeVisible();
  });

  it("does not call a read that it gave up a failure", async () => {
    let answer = () => {};
    const waiting = new Promise<void>((resolve) => { answer = resolve; });
    server.use(http.get("*/v1/ui/votes", async () => { await waiting; return HttpResponse.json(pages[""]); }));
    const view = render(panel());
    await screen.findByRole("status");
    view.rerender(panel({ active: false }));
    answer();
    await waitFor(() => expect(screen.getByRole("status")).toBeVisible());
    expect(screen.queryByRole("alert")).toBeNull();
  });
});
