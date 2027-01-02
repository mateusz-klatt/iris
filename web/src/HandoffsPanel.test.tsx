import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { HttpResponse } from "msw";
import { beforeEach, describe, expect, it } from "vitest";

import type { HandoffTarget } from "./consoleRoute";
import { HandoffsPanel } from "./HandoffsPanel";
import { formatWhen, formatWhenShort } from "./i18n";
import type { HandoffHistoryVersion, HandoffItem } from "./notesApi";
import { landFocus } from "./useNotePages";
import { asked, fact, held, history, hub, installHub, list, one, open, openOne, refusal, repositories, said } from "./test/handoffHub";
import { handoffDetail, handoffHistory, handoffsPage } from "./test/server";
import { drainRequests } from "./test/setup";

const item = handoffsPage.handoffs[0]!;
const version = item.version!;
const named = (task: string, change: Partial<HandoffItem> = {}): HandoffItem => ({
  ...item, note_id: `nt_${task}`, ...change, untrusted_data: { ...item.untrusted_data, ...change.untrusted_data, task },
});
const entry = (sequence: number, change: Partial<HandoffHistoryVersion> = {}): HandoffHistoryVersion => ({
  ...version, sequence, state: "fact", untrusted_data: { text: `Text ${sequence}`, author_name: "claude-host" }, ...change,
});

beforeEach(installHub);

describe("the choice of a repository", () => {
  it("reads nothing before one is chosen, and offers no context outside Git", async () => {
    const { onNavigate, user } = open({});
    const picker = screen.getByRole("combobox", { name: "Repository" });
    expect(screen.getByText("Choose a repository to see its handoffs.")).toBeVisible();
    expect(within(picker).getAllByRole("option").map((option) => option.textContent)).toEqual(["Choose a repository", "iris", "other"]);
    expect(asked.list).toEqual([]);

    await user.selectOptions(picker, "other");
    expect(onNavigate).toHaveBeenLastCalledWith({ repositoryId: "rp_other" });
    expect(await screen.findByRole("button", { name: "issue-42" })).toBeVisible();
    expect(screen.getByRole("heading", { name: "other" })).toBeVisible();
    expect(asked.list).toEqual([{ repository_id: "rp_other" }]);

    await user.selectOptions(picker, "Choose a repository");
    expect(onNavigate).toHaveBeenLastCalledWith({});
    expect(screen.queryByRole("button", { name: "issue-42" })).toBeNull();
  });

  it("keeps a repository that the account can't see, and shows the hub's refusal", async () => {
    hub.list = () => refusal(404, "not_found");
    open({ repositoryId: "rp_gone" });
    expect(screen.getByRole("combobox", { name: "Repository" })).toHaveValue("rp_gone");
    expect(screen.getByRole("heading", { name: "rp_gone" })).toBeVisible();
    expect(await screen.findByRole("alert")).toHaveTextContent("Iris doesn't know this repository, or you may not read it.");
  });

  it("shows the handoffs of the new one only, after a change", async () => {
    hub.list = ({ repository_id }) => repository_id === "rp_other" ? { ...handoffsPage, handoffs: [named("other-task")] } : handoffsPage;
    const { user } = open();
    await screen.findByRole("button", { name: "issue-42" });
    await user.selectOptions(screen.getByRole("combobox"), "other");
    expect(screen.queryByRole("button", { name: "issue-42" })).toBeNull();
    expect(await screen.findByRole("button", { name: "other-task" })).toBeVisible();
  });

  it("leaves nothing of the old one, not even a form, while the new one is loading", async () => {
    const answer = held();
    hub.list = async ({ repository_id }) => { if (repository_id === "rp_other") await answer.waiting; return handoffsPage; };
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "New handoff" }));
    await user.selectOptions(screen.getByRole("combobox"), "other");
    await waitFor(() => expect(asked.list).toHaveLength(2));
    expect(screen.queryByRole("button", { name: "issue-42" })).toBeNull();
    expect(screen.queryByRole("form")).toBeNull();
    answer.release();
    expect(await screen.findByRole("button", { name: "New handoff" })).toBeVisible();
    expect(screen.queryByRole("form", { name: "New handoff" })).toBeNull();
  });

  it("lets each name choose its own direction", () => {
    const name = "\u05d0\u05d9\u05e8\u05d9\u05e1 (1)";
    open({ repositoryId: "rp_gone" }, { repositories: [{ id: "rp_iris", name }] });
    expect(screen.getByRole("option", { name })).toHaveAttribute("dir", "auto");
    expect(screen.getByRole("option", { name: "rp_gone" })).toHaveAttribute("dir", "auto");
  });
});

describe("the list of handoffs", () => {
  it("shows the task, state, author, time, version and size of each", async () => {
    hub.list = () => ({ ...handoffsPage, handoffs: [
      item,
      named("person", { state: "withdrawn", bytes: undefined, version: { ...version, sequence: 3, author: { kind: "person", account_id: "ca_1" } }, untrusted_data: { task: "", author_name: "Anna" } }),
      named("assistant", { version: { ...version, author: { kind: "assistant", account_id: "ca_1" } }, untrusted_data: { task: "", author_name: "Anna", connector: "ChatGPT" } }),
      named("none", { state: "no_fact", bytes: undefined, version: undefined }),
      named("unnamed", { version: { ...version, author: { kind: "person", account_id: "ca_2" } }, untrusted_data: { task: "", author_name: "" } }),
    ] });
    open();
    expect(said(list())).toHaveTextContent("Loading handoffs…");
    await screen.findByRole("button", { name: "issue-42" });
    expect(said(list())).toHaveTextContent("The handoffs are loaded.");
    const rows = list().getAllByRole("listitem");
    const parts = (row: HTMLElement) => Array.from(row.querySelectorAll("p > *"), (part) => part.textContent);
    expect(parts(rows[0]!)).toEqual(["Applies now", "Agent · claude-host", "Version 7", "Bytes: 812"]);
    expect(parts(rows[1]!)).toEqual(["Withdrawn", "Person · Anna", "Version 3"]);
    expect(parts(rows[2]!)).toEqual(["Applies now", "Assistant · Anna · ChatGPT", "Version 7", "Bytes: 812"]);
    expect(parts(rows[3]!)).toEqual(["Nothing applies now"]);
    // An author whose name the hub doesn't know is shown by kind alone, without a separator.
    expect(parts(rows[4]!)).toEqual(["Applies now", "Person", "Version 7", "Bytes: 812"]);
    const time = rows[0]!.querySelector("time")!;
    expect(time).toHaveTextContent(formatWhenShort(version.recorded_at, "en").replace(/\s/g, " "));
    expect(time).toHaveAttribute("datetime", version.recorded_at);
    expect(time).toHaveAttribute("title", formatWhen(version.recorded_at, "en"));
    expect(rows[3]!.querySelector("time")).toBeNull();
  });

  it("shows a hostile name as isolated text", async () => {
    const hostile = "<img src=x onerror=alert(1)> [x](https://example.test)";
    hub.list = () => ({ ...handoffsPage, handoffs: [named("issue-42", { untrusted_data: { task: "", author_name: hostile, connector: "<b>ChatGPT</b>" } })] });
    const { container } = open();
    expect((await screen.findByText(hostile)).tagName).toBe("BDI");
    expect(screen.getByText("<b>ChatGPT</b>").tagName).toBe("BDI");
    expect(screen.getByText("issue-42").tagName).toBe("BDI");
    expect(screen.getByRole("heading", { name: "iris" }).innerHTML).toBe("<bdi>iris</bdi>");
    expect(container.querySelector("img, a, b")).toBeNull();
  });

  it("never shows the answer of a read that a refresh replaced", async () => {
    const late = held();
    hub.list = async () => {
      if (asked.list.length > 1) return { ...handoffsPage, handoffs: [named("new")] };
      await late.waiting;
      return { ...handoffsPage, handoffs: [named("old")] };
    };
    const { user } = open();
    await waitFor(() => expect(asked.list).toHaveLength(1));
    await user.click(screen.getByRole("button", { name: "Refresh" }));
    await screen.findByRole("button", { name: "new" });
    late.release();
    await act(() => drainRequests());
    expect(screen.queryByRole("button", { name: "old" })).toBeNull();
    expect(screen.getByRole("button", { name: "new" })).toBeVisible();
    expect(said(list())).toHaveTextContent("The handoffs are loaded.");
  });

  it("adds a page with the hub's cursor, and starts over on a refresh", async () => {
    hub.list = ({ before }) => before === "cur/2" ? { ...handoffsPage, handoffs: [named("second")] } : { ...handoffsPage, handoffs: [named("first")], next: "cur/2" };
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Show more" }));
    // The button has gone, so the first new row has the focus.
    const second = await screen.findByRole("button", { name: "second" });
    await waitFor(() => expect(second).toHaveFocus());
    expect(said(list())).toHaveTextContent("More handoffs are shown.");
    expect(screen.getByRole("button", { name: "first" })).toBeVisible();
    expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();

    await user.click(screen.getByRole("button", { name: "Refresh" }));
    expect(await screen.findByRole("button", { name: "Show more" })).toBeVisible();
    expect(screen.getByRole("button", { name: "Refresh" })).toHaveFocus();
    expect(screen.queryByRole("button", { name: "second" })).toBeNull();
    expect(asked.list).toEqual([{ repository_id: "rp_iris" }, { repository_id: "rp_iris", before: "cur/2" }, { repository_id: "rp_iris" }]);
  });

  it("focuses the heading when the last page turns out to be empty", async () => {
    hub.list = ({ before }) => before === undefined ? { ...handoffsPage, next: "cur_2" } : { ...handoffsPage, handoffs: [] };
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Show more" }));
    await waitFor(() => expect(screen.getByRole("heading", { name: "iris" })).toHaveFocus());
  });

  it("asks for one page at a time", async () => {
    const answer = held();
    hub.list = async ({ before }) => {
      if (before !== undefined) await answer.waiting;
      return before === undefined ? { ...handoffsPage, next: "cur_2" } : { ...handoffsPage, handoffs: [named("second")], next: "cur_3" };
    };
    const { user } = open();
    const more = await screen.findByRole("button", { name: "Show more" });
    await user.click(more);
    expect(more).toBeDisabled();
    answer.release();
    const second = await screen.findByRole("button", { name: "second" });
    await waitFor(() => expect(second).toHaveFocus());
    expect(more).toBeEnabled();
    expect(asked.list).toHaveLength(2);
    // WebKit blurs a disabled button on the next frame, after a fast local answer has enabled it again.
    more.focus();
    landFocus(screen.getByRole("region", { name: "List of handoffs" }));
    expect(second).toHaveFocus();
  });

  it("starts over when the next page comes from another stream", async () => {
    hub.list = ({ before }) => before === undefined
      ? asked.list.length === 1 ? { ...handoffsPage, next: "cur_2" } : { ...handoffsPage, stream: "st_2", handoffs: [named("restored")] }
      : { ...handoffsPage, stream: "st_2", handoffs: [named("second")] };
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Show more" }));
    expect(await screen.findByRole("button", { name: "restored" })).toBeVisible();
    expect(list().getAllByRole("listitem")).toHaveLength(1);
    expect(asked.list.map(({ before }) => before)).toEqual([undefined, "cur_2", undefined]);
  });

  it.each([
    ["a pause of the hub", () => refusal(503, "temporarily_unavailable"), "Iris can't show handoffs at the moment. Try again in a minute."],
    ["a broken gateway", () => HttpResponse.text("bad gateway", { status: 502 }), "Iris could not load this. Try again."],
    ["a lost connection", () => HttpResponse.error(), "Iris could not load this. Try again."],
  ])("keeps what it shows after %s, and asks for that page again", async (_name, failure, text) => {
    let broken = true;
    hub.list = ({ before }) => before === undefined ? { ...handoffsPage, next: "cur_2" } : broken ? failure() : { ...handoffsPage, handoffs: [named("second")] };
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Show more" }));
    const first = await screen.findByRole("alert");
    expect(first).toHaveTextContent(text);
    await waitFor(() => expect(screen.getByRole("button", { name: "Try again" })).toHaveFocus());
    expect(screen.getByRole("button", { name: "issue-42" })).toBeVisible();

    // A new element makes a screen reader say the same failure again.
    await user.click(screen.getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(asked.list).toHaveLength(3));
    await waitFor(() => expect(screen.getByRole("button", { name: "Try again" })).toHaveFocus());
    expect(screen.getByRole("alert")).not.toBe(first);

    broken = false;
    await user.click(screen.getByRole("button", { name: "Try again" }));
    const second = await screen.findByRole("button", { name: "second" });
    await waitFor(() => expect(second).toHaveFocus());
    expect(screen.queryByRole("alert")).toBeNull();
    expect(asked.list.map(({ before }) => before)).toEqual([undefined, "cur_2", "cur_2", "cur_2"]);
  });

  it("starts over when the note that the cursor names was deleted", async () => {
    hub.list = ({ before }) => before === undefined ? { ...handoffsPage, next: "nt_gone" } : refusal(400, "bad_request");
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Show more" }));
    await screen.findByRole("alert");
    await user.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("button", { name: "issue-42" })).toBeVisible();
    expect(asked.list.map(({ before }) => before)).toEqual([undefined, "nt_gone", undefined]);
  });

  it("takes the handoffs off the screen when a later page is refused", async () => {
    hub.list = ({ before }) => before === undefined ? { ...handoffsPage, next: "cur_2" } : refusal(404, "not_found");
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Show more" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Iris doesn't know this repository");
    expect(screen.queryByRole("button", { name: "issue-42" })).toBeNull();
    expect(said(list())).toBeEmptyDOMElement();
  });

  it("does not take a read that a refresh replaced for a failure", async () => {
    const answer = held();
    hub.list = async () => { await answer.waiting; return handoffsPage; };
    const { user } = open();
    await waitFor(() => expect(asked.list).toHaveLength(1));
    await user.click(screen.getByRole("button", { name: "Refresh" }));
    await waitFor(() => expect(asked.list).toHaveLength(2));
    expect(screen.queryByRole("alert")).toBeNull();
    expect(said(list())).toHaveTextContent("Loading handoffs…");
    answer.release();
    expect(await screen.findByRole("button", { name: "issue-42" })).toBeVisible();
  });

  // The same components show a person's own notes, which nobody else can read.
  it.each([[true, "List of handoffs"], [false, "Handoffs"]])("never calls the handoffs of a repository the reader's own (served: %s)", async (served, name) => {
    const { container } = open(undefined, { served });
    await within(screen.getByRole("region", { name })).findByRole("button", { name: "Delete all" });
    expect(container).not.toHaveTextContent(/only you|your notes/i);
  });

  it("says that an empty list proves little", async () => {
    hub.list = () => ({ ...handoffsPage, handoffs: [] });
    open();
    expect(await screen.findByText("There are no handoffs here. Somebody may still have begun a task.")).toBeVisible();
    expect(list().queryByRole("list")).toBeNull();
  });
});

describe("a refusal", () => {
  it.each([
    ["notes_off", 403, {}, "Handoffs are turned off on this hub."],
    ["not_found", 404, {}, "Iris doesn't know this repository, or you may not read it."],
    ["scope_closed", 409, { reason: "isolated" }, "The hub was restored from a backup, so the handoffs of this repository are closed. This version of Iris can't open them again. An operator can delete them all, and then new ones can be written."],
    ["scope_closed", 409, { reason: "purge" }, "Iris is deleting these handoffs. Try again in a minute."],
    // The hub doesn't know a repository that is being retired, so that reason has no text of its own.
    ["scope_closed", 409, { reason: "retirement" }, "Iris could not load this. Try again."],
    ["scope_closed", 409, { reason: "recovery_pending" }, "The hub was restored, and an operator has to finish the recovery. Until then, its handoffs are closed."],
    ["temporarily_unavailable", 503, {}, "Iris can't show handoffs at the moment. Try again in a minute."],
    ["scope_closed", 409, null, "Iris could not load this. Try again."],
    ["forbidden", 403, {}, "Iris could not load this. Try again."],
    ["new_code", 400, {}, "Iris could not load this. Try again."],
  ])("of %s (%i, %j) has its own text", async (code, status, details, text) => {
    hub.list = () => refusal(status, code, details);
    open();
    expect(await screen.findByText(text)).toBeVisible();
  });

  it("without the hub's words, or without an answer, has the general text", async () => {
    hub.list = () => HttpResponse.text("bad gateway", { status: 502 });
    const { user } = open();
    expect(await screen.findByText("Iris could not load this. Try again.")).toBeVisible();
    hub.list = () => HttpResponse.error();
    await user.click(screen.getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(asked.list).toHaveLength(2));
    expect(await screen.findByText("Iris could not load this. Try again.")).toBeVisible();
  });
});

describe("an open handoff", () => {
  it.each([
    "# Done\n\n- [link](https://example.test)\n  <img src=x onerror=alert(1)>\nhttps://example.test",
    "https://example.test",
  ])("shows the text as it was written, and never as Markdown or a link (%j)", async (text) => {
    hub.read = () => ({ ...handoffDetail, untrusted_data: { ...handoffDetail.untrusted_data, text } });
    hub.history = () => ({ ...handoffHistory, versions: [{ ...handoffHistory.versions[0]!, untrusted_data: { text } }] });
    const { container } = openOne();
    await screen.findByRole("region", { name: "History" });
    await waitFor(() => expect(container.querySelectorAll("pre")).toHaveLength(2));
    for (const shown of container.querySelectorAll("pre")) {
      expect(shown.textContent).toBe(text);
      expect(shown.firstElementChild!.tagName).toBe("BDI");
    }
    expect(container.querySelector("a, img, h1")).toBeNull();
    expect(one().getByText("A session, a person or an assistant wrote this text. Iris doesn't check it.")).toBeVisible();
  });

  it("shows when it applies, who wrote it, from what, and the times that Iris can answer for", async () => {
    const until = "2027-02-01T08:00:00.000Z";
    const commit = "9f312ba49f312ba49f312ba49f312ba49f312ba4";
    hub.read = () => ({ ...handoffDetail, version: { ...version, valid_until: until }, untrusted_data: { ...handoffDetail.untrusted_data, source_commit: commit } });
    openOne();
    expect(said(one())).toHaveTextContent("Loading the handoff…");
    expect(await screen.findByRole("heading", { name: "issue-42" })).toBeVisible();
    expect(said(one())).toHaveTextContent("The handoff is loaded.");
    expect(fact(one(), "State")).toHaveTextContent("Applies now");
    expect(fact(one(), "Author")).toHaveTextContent("Agent · claude-host");
    expect(screen.getByRole("heading", { name: "issue-42" }).innerHTML).toBe("<bdi>issue-42</bdi>");
    expect(fact(one(), "Client")!.innerHTML).toBe("<bdi>claude</bdi>");
    expect(fact(one(), "Source commit")!.innerHTML).toBe(`<bdi>${commit}</bdi>`);
    for (const [name, at] of [
      ["Applies from", version.valid_from], ["Applies until", until], ["Recorded", version.recorded_at],
    ] as const) {
      const time = fact(one(), name)!.querySelector("time")!;
      expect(time).toHaveAttribute("datetime", at);
      expect(time.textContent).toBe(formatWhen(at, "en"));
    }
    expect(one().getByText(/^Iris answers for times from/).textContent)
      .toBe(`Iris answers for times from ${formatWhen(handoffDetail.earliest, "en")} to ${formatWhen(handoffDetail.latest, "en")}.`);
    expect(asked.read).toEqual([{ repository_id: "rp_iris", note_id: "nt_42" }]);
  });

  it.each([
    { repositoryId: "rp_iris", noteId: "nt_43" },
    { repositoryId: "rp_other", noteId: "nt_42" },
  ])("leaves nothing of the one before it, not even a form (%j)", async (next) => {
    const answer = held();
    const page = (target: HandoffTarget) => <HandoffsPanel repositories={repositories} served isOperator target={target} onNavigate={() => {}} />;
    const view = render(page({ repositoryId: "rp_iris", noteId: "nt_42" }));
    fireEvent.click(await screen.findByRole("button", { name: "Update" }));
    hub.read = async () => { await answer.waiting; return { ...handoffDetail, untrusted_data: { ...handoffDetail.untrusted_data, text: "Another text." } }; };
    view.rerender(page(next));
    await waitFor(() => expect(asked.read).toHaveLength(2));
    expect(view.container).not.toHaveTextContent("The parser tests passed.");
    answer.release();
    await screen.findByText("Another text.");
    expect(screen.queryByRole("form")).toBeNull();
  });

  it("leaves out what the hub did not say", async () => {
    hub.read = () => ({ ...handoffDetail, untrusted_data: { task: "issue-42", text: "Done.", author_name: "Anna" } });
    openOne();
    await screen.findByText("Done.");
    expect(fact(one(), "Applies until")).toHaveTextContent("No end");
    expect(one().queryByText("Client")).toBeNull();
    expect(one().queryByText("Source commit")).toBeNull();
  });

  it("has no text and no author when nothing applies now", async () => {
    hub.read = () => ({ ...handoffDetail, state: "no_fact", version: undefined, untrusted_data: { task: "issue-42" } });
    openOne();
    expect(await screen.findByText("There is no text.")).toBeVisible();
    expect(one().queryByText(/Iris doesn't check it/)).toBeNull();
    expect(fact(one(), "State")).toHaveTextContent("Nothing applies now");
    expect(one().queryByText("Author")).toBeNull();
  });

  it("is read again with its history on a refresh, and goes with both when it was deleted", async () => {
    const { user } = openOne();
    await waitFor(() => expect(asked.history).toHaveLength(1));
    await user.click(screen.getByRole("button", { name: "Refresh" }));
    await waitFor(() => expect(asked.history).toHaveLength(2));
    await waitFor(() => expect(asked.read).toHaveLength(2));

    hub.read = () => refusal(404, "not_found");
    await user.click(screen.getByRole("button", { name: "Refresh" }));
    expect(await one().findByRole("alert")).toHaveTextContent("Iris doesn't know this handoff, or you may not read its repository.");
    expect(screen.queryByText("The parser tests passed.")).toBeNull();
    expect(screen.queryByRole("region", { name: "History" })).toBeNull();

    hub.read = () => handoffDetail;
    await user.click(screen.getByRole("button", { name: "Try again" }));
    const heading = await screen.findByRole("heading", { name: "issue-42" });
    await waitFor(() => expect(heading).toHaveFocus());
    expect(await screen.findByRole("region", { name: "History" })).toBeVisible();
  });
});

describe("the history of a handoff", () => {
  it("shows each version with its state, times, author and text, and adds older ones", async () => {
    const until = "2026-12-31T00:00:00.000Z";
    hub.history = ({ before }) => before === undefined
      ? { ...handoffHistory, versions: [
        entry(7, { state: "withdrawn", author: { kind: "person", account_id: "ca_1" }, untrusted_data: { author_name: "Anna" } }),
        entry(6, { valid_until: until }),
      ], next: "cur_6" }
      : { ...handoffHistory, versions: [entry(5)] };
    const { user } = openOne();
    const older = await screen.findByRole("button", { name: "Show older" });
    expect(said(history())).toHaveTextContent("The history is loaded.");
    await user.click(older);
    await screen.findByText("Text 5");
    expect(said(history())).toHaveTextContent("Older versions are shown.");
    const versions = history().getAllByRole("listitem");
    await waitFor(() => expect(versions[2]).toHaveFocus());
    expect(versions.map((row) => row.firstElementChild!.textContent)).toEqual(["Version 7 · Withdrawal", "Version 6 · Entry", "Version 5 · Entry"]);
    expect(within(versions[0]!).getByText("There is no text.")).toBeVisible();
    expect(fact(within(versions[0]!), "Author")).toHaveTextContent("Person · Anna");
    expect(within(versions[1]!).getByText("Text 6")).toBeVisible();
    expect(fact(within(versions[1]!), "Applies from")!.querySelector("time")).toHaveAttribute("datetime", version.valid_from);
    expect(fact(within(versions[1]!), "Applies until")!.querySelector("time")).toHaveAttribute("datetime", until);
    expect(fact(within(versions[1]!), "Recorded")!.querySelector("time")).toHaveAttribute("datetime", version.recorded_at);
    expect(screen.queryByRole("button", { name: "Show older" })).toBeNull();
    expect(asked.history).toEqual([{ repository_id: "rp_iris", note_id: "nt_42" }, { repository_id: "rp_iris", note_id: "nt_42", before: "cur_6" }]);
  });

  // The hub drops old versions when the time that it answers for moves on. An older page then says a later start.
  const later = "2026-12-03T00:00:00.000Z";

  it("starts over at once, and reads the handoff again, when an older page shows that versions have gone", async () => {
    const restart = held();
    hub.history = async ({ before }) => {
      if (before !== undefined) {
        // The older page can be empty and still say the later start.
        return { ...handoffHistory, earliest: later, versions: [] };
      }
      if (asked.history.length === 1) {
        return { ...handoffHistory, versions: [entry(7), entry(6), entry(5)], next: "cur_5" };
      }
      await restart.waiting;
      // Version 6 was recorded before the new start, and it is kept because it applies at that time.
      return { ...handoffHistory, earliest: later, versions: [entry(7), entry(6, { recorded_at: "2026-12-01T09:00:00.000Z" })] };
    };
    hub.read = () => asked.read.length === 1 ? handoffDetail : { ...handoffDetail, earliest: later };
    const { user } = openOne();
    await user.click(await screen.findByRole("button", { name: "Show older" }));

    // The versions from before go when the older page has come, not when the new first page has.
    await waitFor(() => expect(asked.history).toHaveLength(3));
    expect(screen.queryByText("Text 7")).toBeNull();
    expect(screen.queryByText("Text 5")).toBeNull();
    expect(said(history())).toHaveTextContent("Loading the history…");
    expect(history().getByRole("heading", { name: "History" })).toHaveFocus();
    restart.release();

    expect(await screen.findByText("Text 6")).toBeVisible();
    expect(history().getAllByRole("listitem").map((row) => row.firstElementChild!.textContent)).toEqual(["Version 7 · Entry", "Version 6 · Entry"]);
    expect(said(history())).toHaveTextContent("The history is loaded.");
    expect(history().getByRole("heading", { name: "History" })).toHaveFocus();
    expect(asked.history.map(({ before }) => before)).toEqual([undefined, "cur_5", undefined]);
    // The handoff above still said the old start, so it is read again. Its text stays meanwhile.
    const handoff = screen.getByRole("region", { name: "Handoff" });
    await waitFor(() => expect(handoff.querySelector(`time[datetime="${later}"]`)).not.toBeNull());
    expect(asked.read).toHaveLength(2);
    expect(one().getByText("The parser tests passed.")).toBeVisible();
  });

  it("shows nothing from before when that new reading fails for a while", async () => {
    hub.history = ({ before }) => before !== undefined ? { ...handoffHistory, earliest: later, versions: [] }
      : asked.history.length === 1 ? { ...handoffHistory, versions: [entry(7), entry(6)], next: "cur_6" }
      : asked.history.length === 3 ? refusal(503, "temporarily_unavailable")
      : { ...handoffHistory, earliest: later, versions: [entry(7)] };
    const { user } = openOne();
    await user.click(await screen.findByRole("button", { name: "Show older" }));
    expect(await history().findByRole("alert")).toHaveTextContent("Iris can't show handoffs at the moment. Try again in a minute.");
    expect(screen.queryByText("Text 7")).toBeNull();
    expect(screen.queryByText("Text 6")).toBeNull();
    await user.click(history().getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("Text 7")).toBeVisible();
    expect(screen.queryByText("Text 6")).toBeNull();
    expect(asked.history.map(({ before }) => before)).toEqual([undefined, "cur_6", undefined, undefined]);
  });

  it("can fail alone for a while, and be asked for again", async () => {
    hub.history = () => refusal(503, "temporarily_unavailable");
    const { user } = openOne();
    expect(await screen.findByText("Iris can't show handoffs at the moment. Try again in a minute.")).toBeVisible();
    expect(screen.getByText("The parser tests passed.")).toBeVisible();
    hub.history = () => ({ ...handoffHistory, versions: [] });
    await user.click(history().getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("Iris keeps no version of this handoff.")).toBeVisible();
  });

  it.each([
    [404, "not_found", {}, "Iris doesn't know this handoff, or you may not read its repository."],
    [403, "notes_off", {}, "Handoffs are turned off on this hub."],
    [409, "scope_closed", { reason: "purge" }, "Iris is deleting these handoffs. Try again in a minute."],
  ])("takes the handoff's text away as well after %i %s", async (status, code, details, text) => {
    hub.history = ({ before }) => before === undefined ? { ...handoffHistory, next: "cur_6" } : refusal(status, code, details);
    const { user } = openOne();
    const older = await screen.findByRole("button", { name: "Show older" });
    await user.click(older);
    expect(await one().findByRole("alert")).toHaveTextContent(text);
    expect(screen.queryByText("The parser tests passed.")).toBeNull();
    expect(screen.queryByRole("heading", { name: "issue-42" })).toBeNull();
    expect(screen.queryByRole("region", { name: "History" })).toBeNull();
    await waitFor(() => expect(screen.getByRole("button", { name: "Try again" })).toHaveFocus());

    // A new read that is slow, and then fails in a way that will pass, brings nothing back.
    const answer = held();
    hub.read = async () => { await answer.waiting; return refusal(503, "temporarily_unavailable"); };
    await user.click(screen.getByRole("button", { name: "Refresh" }));
    await waitFor(() => expect(asked.read).toHaveLength(2));
    expect(said(one())).toHaveTextContent("Loading the handoff…");
    expect(screen.queryByText("The parser tests passed.")).toBeNull();
    expect(screen.queryByRole("heading", { name: "issue-42" })).toBeNull();
    answer.release();
    expect(await one().findByRole("alert")).toHaveTextContent("Iris can't show handoffs at the moment. Try again in a minute.");
    expect(screen.queryByText("The parser tests passed.")).toBeNull();
    expect(screen.queryByRole("button", { name: "Update" })).toBeNull();
    expect(screen.queryByRole("region", { name: "History" })).toBeNull();

    // Everything is read again, and the history from its first page.
    hub.read = () => handoffDetail;
    await user.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("button", { name: "Show older" })).toBeVisible();
    expect(one().getByText("The parser tests passed.")).toBeVisible();
    expect(asked.history.map(({ before }) => before)).toEqual([undefined, "cur_6", undefined]);
  });

  it("keeps the text away when the answer to a refresh comes after the history was refused", async () => {
    const { user } = openOne();
    await within(await screen.findByRole("region", { name: "History" })).findByText("The parser tests passed.");
    const late = held();
    hub.read = async () => { await late.waiting; return handoffDetail; };
    hub.history = () => refusal(404, "not_found");
    await user.click(one().getByRole("button", { name: "Refresh" }));
    expect(await one().findByRole("alert")).toHaveTextContent("Iris doesn't know this handoff, or you may not read its repository.");
    expect(screen.queryByText("The parser tests passed.")).toBeNull();

    // The read was on its way when the history was refused. Its answer shows nothing, and asks for no history.
    late.release();
    await waitFor(() => expect(screen.getByRole("region", { name: "Handoff" })).toHaveAttribute("aria-busy", "false"));
    expect(screen.queryByText("The parser tests passed.")).toBeNull();
    expect(one().getAllByRole("alert")).toHaveLength(1);
    expect(asked.history).toHaveLength(2);

    // The next attempt doesn't show that answer either while it waits for its own.
    const next = held();
    hub.read = async () => { await next.waiting; return handoffDetail; };
    hub.history = () => handoffHistory;
    await user.click(screen.getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(asked.read).toHaveLength(3));
    expect(screen.queryByText("The parser tests passed.")).toBeNull();
    next.release();
    expect(await one().findByText("The parser tests passed.")).toBeVisible();
    expect(await screen.findByRole("region", { name: "History" })).toBeVisible();
  });

  it("leaves the handoff alone after a bad request, and starts over when it is asked again", async () => {
    hub.history = ({ before }) => before === undefined ? { ...handoffHistory, next: "gone" } : refusal(400, "bad_request");
    const { user } = openOne();
    await user.click(await screen.findByRole("button", { name: "Show older" }));
    expect(await history().findByRole("alert")).toHaveTextContent("Iris could not load this. Try again.");
    expect(one().getByText("The parser tests passed.")).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("button", { name: "Show older" })).toBeVisible();
    expect(asked.history.map(({ before }) => before)).toEqual([undefined, "gone", undefined]);
    expect(asked.read).toHaveLength(1);
  });

  it("says that it is loading, and asks for one page at a time", async () => {
    const answer = held();
    hub.history = async ({ before }) => {
      if (before !== undefined) await answer.waiting;
      return before === undefined ? { ...handoffHistory, next: "cur_6" } : { ...handoffHistory, versions: [entry(5)], next: "cur_5" };
    };
    const { user } = openOne();
    const older = await screen.findByRole("button", { name: "Show older" });
    await user.click(older);
    expect(older).toBeDisabled();
    expect(said(history())).toHaveTextContent("Loading the history…");
    answer.release();
    await screen.findByText("Text 5");
    await waitFor(() => expect(history().getAllByRole("listitem")[1]).toHaveFocus());
    expect(older).toBeEnabled();
    older.focus();
    landFocus(screen.getByRole("region", { name: "History" }));
    expect(history().getAllByRole("listitem")[1]).toHaveFocus();
  });
});

describe("the focus", () => {
  it("goes to the heading of an opened handoff, and back to that of the list", async () => {
    const { onNavigate, user } = open();
    await user.click(await screen.findByRole("button", { name: "issue-42" }));
    expect(onNavigate).toHaveBeenLastCalledWith({ repositoryId: "rp_iris", noteId: "nt_42" });
    expect(await screen.findByRole("heading", { name: "issue-42" })).toHaveFocus();
    await user.click(screen.getByRole("button", { name: "Back to the list" }));
    expect(onNavigate).toHaveBeenLastCalledWith({ repositoryId: "rp_iris" });
    expect(screen.getByRole("heading", { name: "iris" })).toHaveFocus();
  });

  it("stays on the picker when another repository is chosen beside an open handoff", async () => {
    const { user } = openOne();
    await screen.findByRole("heading", { name: "issue-42" });
    const picker = screen.getByRole("combobox");
    await user.selectOptions(picker, "other");
    expect(screen.getByRole("heading", { name: "other" })).toBeVisible();
    expect(picker).toHaveFocus();
  });

  it("is left alone by the first answer, and when the address no longer names a repository", async () => {
    const page = (target: HandoffTarget) => <HandoffsPanel repositories={repositories} served isOperator target={target} onNavigate={() => {}} />;
    const view = render(page({ repositoryId: "rp_iris", noteId: "nt_42" }));
    await screen.findByRole("heading", { name: "issue-42" });
    expect(document.body).toHaveFocus();
    view.rerender(page({}));
    expect(screen.getByText("Choose a repository to see its handoffs.")).toBeVisible();
    expect(document.body).toHaveFocus();
  });
});
