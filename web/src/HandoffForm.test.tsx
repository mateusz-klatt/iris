import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent, { type UserEvent } from "@testing-library/user-event";
import { HttpResponse } from "msw";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { UpdateHandoff } from "./HandoffForm";
import { HandoffsPanel } from "./HandoffsPanel";
import type { Handoff } from "./notesApi";
import { asked, fact, held, hub, installHub, list, one, open, openOne, refusal, repositories, said, silences, type Body } from "./test/handoffHub";
import { handoffDetail, handoffsPage } from "./test/server";
import { drainRequests } from "./test/setup";

const commit = "9f312ba49f312ba49f312ba49f312ba49f312ba4";
const hostile = "# Done\n<img src=x onerror=alert(1)> [x](https://example.test)";
const button = (name: string) => screen.getByRole("button", { name });
const task = () => screen.getByRole("textbox", { name: "Task name" });
const text = () => screen.getByRole("textbox", { name: "Text" });
const source = () => screen.getByRole("textbox", { name: "Source commit (optional)" });
const check = () => within(screen.getByRole("region", { name: "Check before you save" }));
const unsure = "Iris did not confirm this change. It may have been made. Check before you try again.";
const newerDraft = "There is a newer version of this handoff. Read it before you save. Your text is still in the form.";

beforeEach(installHub);

async function startCreate() {
  const view = open();
  await view.user.click(await screen.findByRole("button", { name: "New handoff" }));
  return view;
}

async function reviewCreate(user: UserEvent, name = "issue-7", body = "My draft.") {
  await user.type(task(), name);
  await user.click(text());
  await user.paste(body);
  await user.click(button("Review"));
}

async function startUpdate() {
  const view = openOne();
  await view.user.click(await screen.findByRole("button", { name: "Update" }));
  return view;
}

async function reviewUpdate(user: UserEvent, body = "My draft.") {
  await user.clear(text());
  await user.click(text());
  await user.paste(body);
  await user.click(button("Review"));
}

describe("the right to write", () => {
  it("decides whether the buttons exist", async () => {
    hub.list = () => ({ ...handoffsPage, can_record: false, creation_generation: undefined, can_manage: false });
    hub.read = () => ({ ...handoffDetail, can_record: false });
    const { user } = open(undefined, { isOperator: false });
    await user.click(await screen.findByRole("button", { name: "issue-42" }));
    await screen.findByText("The parser tests passed.");
    expect(screen.queryByRole("button", { name: "Update" })).toBeNull();
    await user.click(button("Back to the list"));
    await screen.findByRole("button", { name: "issue-42" });
    expect(screen.queryByRole("button", { name: "New handoff" })).toBeNull();
  });
});

describe("the form", () => {
  it("counts bytes, not characters, and stops a text that is too long", async () => {
    const { user } = await startCreate();
    expect(task()).toHaveFocus();
    expect(screen.getByText(/Don't write passwords, keys, tokens/)).toBeVisible();
    await user.type(task(), "issue-7");
    expect(button("Review")).toBeDisabled();
    await user.click(text());
    await user.paste("żółw");
    expect(screen.getByText("7 of 4096 bytes")).toBeVisible();
    expect(button("Review")).toBeEnabled();

    await user.clear(text());
    await user.click(text());
    await user.paste("ż".repeat(2048));
    expect(screen.getByText("4096 of 4096 bytes")).toBeVisible();
    expect(text()).toHaveAttribute("aria-invalid", "false");
    expect(button("Review")).toBeEnabled();
    await user.paste("a");
    expect(screen.getByText("4097 of 4096 bytes")).toHaveAttribute("data-state", "error");
    expect(text()).toHaveAttribute("aria-invalid", "true");
    expect(button("Review")).toBeDisabled();
  });

  it("opens the check with the focus on its heading, so that holding Enter saves nothing", async () => {
    const { user } = await startCreate();
    await user.click(text());
    await user.paste("My draft.");
    await user.type(task(), "issue-7{Enter}");
    await user.keyboard("{Enter}");
    expect(screen.getByRole("heading", { name: "Check before you save" })).toHaveFocus();
    await act(() => drainRequests());
    expect(asked.record).toEqual([]);
    expect(button("Save")).toBeEnabled();
  });

  it.each(["Issue-7", "issue 7", "zażółć", "a".repeat(65)])("does not take the task name %s", async (name) => {
    const { user } = await startCreate();
    expect(task()).toHaveAttribute("aria-invalid", "false");
    await user.type(text(), "Done.");
    await user.type(task(), name);
    expect(task()).toHaveAttribute("aria-invalid", "true");
    expect(button("Review")).toBeDisabled();
  });

  it("takes a whole commit in small letters only", async () => {
    const { user } = await startUpdate();
    for (const [value, valid] of [["9f312ba", false], [commit.toUpperCase(), false], [commit, true], [commit + commit.slice(0, 24), true], [`${commit}00`, false]] as const) {
      await user.clear(source());
      await user.type(source(), value);
      expect(source()).toHaveAttribute("aria-invalid", String(!valid));
      if (valid) expect(button("Review")).toBeEnabled();
      else expect(button("Review")).toBeDisabled();
    }
  });
});

describe("a new handoff", () => {
  it("is checked as it will be sent, saved once, and then shown", async () => {
    const answer = held();
    hub.record = async () => { await answer.waiting; return { stream: "st_1", note_id: "nt_7", head_sequence: 1, recorded_at: "2027-01-01T10:01:00.000Z", creation_generation: "gen_2" }; };
    hub.read = ({ note_id }) => note_id === "nt_7" ? { ...handoffDetail, note_id, head_sequence: 1 } : handoffDetail;
    const { container, onNavigate, user } = await startCreate();
    await user.type(source(), commit);
    await reviewCreate(user, "issue-7", hostile);
    expect(fact(check(), "Repository")!.innerHTML).toBe("<bdi>iris</bdi>");
    expect(fact(check(), "Task")!.innerHTML).toBe("<bdi>issue-7</bdi>");
    expect(fact(check(), "Text")!.textContent).toBe(hostile);
    expect(fact(check(), "Text")!.querySelector("bdi")).not.toBeNull();
    expect(fact(check(), "Source commit")!.innerHTML).toBe(`<bdi>${commit}</bdi>`);
    expect(container.querySelector("img, a")).toBeNull();
    expect(screen.getByText(/Don't write passwords, keys, tokens/)).toBeVisible();
    expect(asked.record).toEqual([]);

    await user.click(button("Save"));
    expect(button("Save")).toBeDisabled();
    expect(button("Back")).toBeDisabled();
    await user.click(button("Save"));
    answer.release();
    await waitFor(() => expect(onNavigate).toHaveBeenLastCalledWith({ repositoryId: "rp_iris", noteId: "nt_7" }));
    await screen.findByText("The parser tests passed.", { selector: ".handoff-body > .handoff-text > bdi" });
    expect(said(one())).toHaveTextContent("Saved as version 1.");
    expect(asked.record).toEqual([{ repository_id: "rp_iris", stream: "st_1", task: "issue-7", creation_generation: "gen_1", text: hostile, source_commit: commit }]);

    // The line is about the save, so a later visit doesn't repeat it.
    await user.click(button("Back to the list"));
    await user.click(await screen.findByRole("button", { name: "issue-42" }));
    expect(await screen.findByText("The handoff is loaded.")).toBeVisible();
  });

  it("goes back from the check to the same draft, and away with Cancel", async () => {
    const { user } = await startCreate();
    await reviewCreate(user);
    expect(check().queryByText("Source commit")).toBeNull();
    await user.click(button("Back"));
    expect(task()).toHaveValue("issue-7");
    expect(task()).toHaveFocus();
    expect(text()).toHaveValue("My draft.");
    expect(screen.queryByRole("button", { name: "New handoff" })).toBeNull();
    await user.click(button("Cancel"));
    expect(screen.queryByRole("textbox")).toBeNull();
    expect(screen.getByRole("heading", { name: "iris" })).toHaveFocus();
    expect(asked.record).toEqual([]);
  });

  it("leads to the handoff that has its name already, and says so for that name only", async () => {
    hub.record = () => refusal(409, "conflict", { note_id: "nt_taken", head_sequence: 3 });
    const { onNavigate, user } = await startCreate();
    await reviewCreate(user);
    await user.click(button("Save"));
    expect(await screen.findByText("A handoff with this task name exists already. Copy your text first, then open it and update it there.")).toBeVisible();
    expect(asked.record).toHaveLength(1);
    await user.click(button("Back"));
    expect(text()).toHaveValue("My draft.");
    await user.type(task(), "1");
    expect(screen.queryByRole("button", { name: "Open it" })).toBeNull();
    await user.type(task(), "{Backspace}");
    await user.click(button("Open it"));
    expect(onNavigate).toHaveBeenLastCalledWith({ repositoryId: "rp_iris", noteId: "nt_taken" });
    expect(await screen.findByText("The handoff is loaded.")).toBeVisible();
  });

  it("looks the task up when the list has changed, and leaves the second save to the person", async () => {
    hub.record = ({ creation_generation }) => creation_generation === "gen_1" ? refusal(409, "stale_generation")
      : { stream: "st_1", note_id: "nt_7", head_sequence: 1, recorded_at: "2027-01-01T10:01:00.000Z", creation_generation: "gen_3" };
    hub.read = ({ task: name }) => name === undefined ? handoffDetail : refusal(404, "not_found");
    const { onNavigate, user } = await startCreate();
    hub.list = () => ({ ...handoffsPage, stream: "st_2", creation_generation: "gen_2" });
    await reviewCreate(user);
    await user.click(button("Save"));
    expect(await screen.findByText("The list of handoffs changed while you wrote. Nobody has created this task. Save again if you still want to.")).toBeVisible();
    expect(asked.read).toEqual([{ repository_id: "rp_iris", task: "issue-7" }]);
    expect(asked.list).toHaveLength(2);
    expect(asked.record).toHaveLength(1);
    expect(fact(check(), "Text")).toHaveTextContent("My draft.");

    await user.click(button("Save"));
    await waitFor(() => expect(onNavigate).toHaveBeenLastCalledWith({ repositoryId: "rp_iris", noteId: "nt_7" }));
    expect(asked.record).toHaveLength(2);
    expect(asked.record[1]).toMatchObject({ stream: "st_2", creation_generation: "gen_2", task: "issue-7" });
  });

  it("finds that somebody created the task when the list has changed", async () => {
    hub.record = () => refusal(409, "stale_generation");
    hub.read = ({ task: name }) => ({ ...handoffDetail, note_id: name === undefined ? "nt_other" : "nt_found" });
    const { onNavigate, user } = await startCreate();
    await reviewCreate(user);
    await user.click(button("Save"));
    await user.click(await screen.findByRole("button", { name: "Open it" }));
    expect(onNavigate).toHaveBeenLastCalledWith({ repositoryId: "rp_iris", noteId: "nt_found" });
    expect(asked.record).toHaveLength(1);
  });

  it.each([
    ["the list", "list", () => HttpResponse.error()],
    ["the list", "list", () => refusal(503, "temporarily_unavailable")],
    ["the task", "read", () => HttpResponse.text("bad gateway", { status: 502 })],
  ] as const)("says that nothing was saved when the list has changed and %s can't be read (%s)", async (_name, route, failure) => {
    hub.record = () => refusal(409, "stale_generation");
    const { user } = await startCreate();
    await reviewCreate(user);
    hub[route] = failure;
    await user.click(button("Save"));
    expect(await screen.findByText("The list of handoffs changed while you wrote, and Iris could not read it again. Nothing was saved. Try again.")).toBeVisible();
    expect(screen.queryByText(unsure)).toBeNull();
    expect(asked.record).toHaveLength(1);
    await user.click(button("Back"));
    expect(text()).toHaveValue("My draft.");
  });

  it("uses a page of the list that is newer than the one it read itself", async () => {
    hub.record = ({ creation_generation }) => creation_generation === "gen_1" ? refusal(409, "stale_generation") : refusal(403, "forbidden");
    hub.read = () => refusal(404, "not_found");
    const { user } = await startCreate();
    await reviewCreate(user);
    hub.list = () => ({ ...handoffsPage, creation_generation: "gen_2" });
    await user.click(button("Save"));
    await screen.findByText(/Nobody has created this task/);
    hub.list = () => ({ ...handoffsPage, creation_generation: "gen_3" });
    await user.click(button("Refresh"));
    await waitFor(() => expect(asked.list).toHaveLength(3));
    await waitFor(() => expect(button("Save")).toBeEnabled());
    await user.click(button("Save"));
    await waitFor(() => expect(asked.record.map(({ creation_generation }) => creation_generation)).toEqual(["gen_1", "gen_3"]));
  });

  // The form holds only what the person typed, so it stays. The list is the hub's text.
  it.each([
    ["not_found", 404, {}, () => refusal(404, "not_found"), "Iris doesn't know this repository, or you may not read it.", 2],
    ["notes_off", 403, {}, () => refusal(403, "notes_off"), "Handoffs are turned off on this hub.", 2],
    ["scope_closed", 409, { reason: "isolated" }, () => refusal(503, "temporarily_unavailable"), "Iris can't show handoffs at the moment. Try again in a minute.", 1],
  ] as const)("keeps its draft when the hub answers %s, and the list goes unless the hub answers the new read", async (code, status, details, listAnswer, listText, times) => {
    hub.record = () => refusal(status, code, details);
    const { user } = await startCreate();
    await reviewCreate(user);
    hub.list = listAnswer;
    await user.click(button("Save"));
    // Also a failure that will pass keeps nothing of the list.
    await waitFor(() => expect(screen.queryByRole("button", { name: "issue-42" })).toBeNull());
    await waitFor(() => expect(screen.getAllByText(listText)).toHaveLength(times));
    expect(check().getByText("My draft.")).toBeVisible();
    expect(button("Save")).toBeDisabled();
    expect(asked.record).toHaveLength(1);
  });

  it.each([
    ["not_found", 404, "Iris doesn't know this repository, or you may not read it."],
    ["notes_off", 403, "Handoffs are turned off on this hub."],
  ])("keeps its draft when the hub answers %s while it looks for the task, and the list goes", async (code, status, message) => {
    hub.record = () => refusal(409, "stale_generation");
    const { user } = await startCreate();
    await reviewCreate(user);
    hub.list = () => refusal(status, code);
    await user.click(button("Save"));
    await waitFor(() => expect(screen.queryByRole("button", { name: "issue-42" })).toBeNull());
    await waitFor(() => expect(screen.getAllByText(message)).toHaveLength(2));
    expect(check().getByText("My draft.")).toBeVisible();
    expect(button("Save")).toBeDisabled();
  });

  it("says that it is saved also when the new handoff can't be read", async () => {
    hub.read = () => refusal(503, "temporarily_unavailable");
    const { user } = await startCreate();
    await reviewCreate(user);
    await user.click(button("Save"));
    const region = within(await screen.findByRole("region", { name: "Handoff" }));
    expect(await region.findByRole("alert")).toHaveTextContent("Iris can't show handoffs at the moment.");
    expect(said(region)).toHaveTextContent("Saved as version 8.");
  });

  it("takes an old refusal away while it saves again, and can't be saved beside a list that failed", async () => {
    hub.record = () => refusal(403, "forbidden");
    const { user } = await startCreate();
    await reviewCreate(user);
    await user.click(button("Save"));
    await screen.findByText("You may read these handoffs but not change them.");
    const answer = held();
    hub.record = async () => { await answer.waiting; return refusal(403, "forbidden"); };
    await user.click(button("Save"));
    await waitFor(() => expect(asked.record).toHaveLength(2));
    expect(screen.queryByRole("alert")).toBeNull();
    answer.release();
    await screen.findByText("You may read these handoffs but not change them.");

    hub.list = () => refusal(503, "temporarily_unavailable");
    await user.click(button("Refresh"));
    await screen.findByRole("button", { name: "Try again" });
    expect(button("issue-42")).toBeVisible();
    expect(button("Save")).toBeDisabled();
  });

  it.each([
    [413, "too_large", { limit: "note_text_limit", max: 4096 }, "The text is too long. At most 4096 bytes fit."],
    [413, "too_large", { limit: "note_count_limit", max: 64 }, "This repository has 64 handoffs already. An operator has to delete one before a new task fits."],
    [403, "forbidden", {}, "You may read these handoffs but not change them."],
    [404, "not_found", {}, "Iris doesn't know this repository, or you may not read it."],
    [403, "notes_off", {}, "Handoffs are turned off on this hub."],
    [409, "scope_closed", { reason: "recovery_pending" }, "The hub was restored, and an operator has to finish the recovery. Until then, its handoffs are closed."],
    [409, "stale_stream", {}, "The hub was restored from a backup, so nothing was changed. Press Refresh above and check again before you go on."],
    [503, "temporarily_unavailable", {}, "Iris can't make changes at the moment. Nothing was changed. Try again in a minute."],
    [409, "conflict", {}, "Iris did not accept this change. Check what you entered."],
    [400, "bad_request", {}, "Iris did not accept this change. Check what you entered."],
  ])("keeps its draft after %i %s %j, and sends nothing again", async (status, code, details, message) => {
    hub.record = () => refusal(status, code, details);
    const { user } = await startCreate();
    await reviewCreate(user);
    await user.click(button("Save"));
    expect(await screen.findByText(message)).toBeVisible();
    await waitFor(() => expect(button("Save")).toBeEnabled());
    await user.click(button("Back"));
    expect(task()).toHaveValue("issue-7");
    expect(text()).toHaveValue("My draft.");
    expect(asked.record).toHaveLength(1);
  });

  it("doesn't say that nothing was saved when the connection fails, and gives the message the lost focus", async () => {
    const answer = held();
    hub.record = async () => { await answer.waiting; return HttpResponse.error(); };
    const { user } = await startCreate();
    await reviewCreate(user);
    hub.list = () => HttpResponse.error();
    await user.click(button("Save"));
    await waitFor(() => expect(asked.record).toHaveLength(1));
    act(() => button("Save").blur());
    answer.release();
    const message = await screen.findByText(unsure);
    await waitFor(() => expect(message).toHaveFocus());
    await user.click(button("Back"));
    expect(text()).toHaveValue("My draft.");
  });

  it("survives a refresh, and follows the newest page of the list", async () => {
    const { user } = await startCreate();
    await reviewCreate(user);
    hub.list = () => refusal(403, "notes_off");
    await user.click(button("Refresh"));
    await screen.findByRole("alert");
    expect(button("Save")).toBeDisabled();
    expect(fact(check(), "Text")).toHaveTextContent("My draft.");

    hub.list = () => ({ ...handoffsPage, can_record: false, creation_generation: undefined });
    await user.click(button("Try again"));
    expect(await screen.findByText("You may read these handoffs but not change them.")).toBeVisible();
    expect(button("Save")).toBeDisabled();

    hub.list = () => ({ ...handoffsPage, stream: "st_3", creation_generation: "gen_9" });
    await user.click(button("Refresh"));
    await waitFor(() => expect(button("Save")).toBeEnabled());
    await user.click(button("Save"));
    await waitFor(() => expect(asked.record).toEqual([expect.objectContaining({ stream: "st_3", creation_generation: "gen_9" })]));
    await screen.findByText("Saved as version 8.");
  });

  it("doesn't take the person back when the answer arrives on another page", async () => {
    const answer = held();
    hub.record = async () => { await answer.waiting; return { stream: "st_1", note_id: "nt_7", head_sequence: 1, recorded_at: "2027-01-01T10:01:00.000Z" }; };
    const { onNavigate, user } = await startCreate();
    await reviewCreate(user);
    await user.click(button("Save"));
    await waitFor(() => expect(asked.record).toHaveLength(1));
    await user.click(button("issue-42"));
    await screen.findByText("The history is loaded.");
    answer.release();
    await act(() => drainRequests());
    expect(onNavigate).toHaveBeenCalledOnce();
    expect(one().getByText("The parser tests passed.")).toBeVisible();
  });
});

describe("a new handoff that got no answer", () => {
  const stillFree = "The list of handoffs changed while you wrote. Nobody has created this task. Save again if you still want to.";
  /** No answer to the first create. The next one is made. */
  const silentOnce = (silence: () => unknown = () => HttpResponse.error()) => () => asked.record.length === 1 ? silence()
    : { stream: "st_1", note_id: "nt_7", head_sequence: 1, recorded_at: "2027-01-01T10:01:00.000Z", creation_generation: "gen_9" };
  const nobodyHas = ({ task: name }: Body) => name === undefined ? handoffDetail : refusal(404, "not_found");
  const nextTask = async (user: UserEvent, name: string) => {
    await user.click(button("Back"));
    await user.clear(task());
    await user.type(task(), name);
    await user.click(button("Review"));
  };

  it.each(silences)("is looked for after %s, and can be opened when it is there", async (_name, silence) => {
    hub.record = silentOnce(silence);
    hub.read = ({ task: name }) => ({ ...handoffDetail, note_id: name === undefined ? "nt_other" : "nt_found" });
    const { onNavigate, user } = await startCreate();
    await reviewCreate(user);
    await user.click(button("Save"));
    expect(await screen.findByText("A handoff with this task name exists already. Copy your text first, then open it and update it there.")).toBeVisible();
    expect(screen.queryByText(unsure)).toBeNull();
    expect(asked.read).toEqual([{ repository_id: "rp_iris", task: "issue-7" }]);
    await user.click(button("Open it"));
    expect(onNavigate).toHaveBeenLastCalledWith({ repositoryId: "rp_iris", noteId: "nt_found" });
    expect(asked.record).toHaveLength(1);
  });

  // The request can still wait inside the hub, so a task that is free now proves nothing.
  it("may still be created while the list is the same, and is sent again only when the person saves", async () => {
    hub.record = silentOnce();
    hub.read = nobodyHas;
    const { onNavigate, user } = await startCreate();
    await reviewCreate(user);
    await user.click(button("Save"));
    expect(await screen.findByText(unsure)).toBeVisible();
    expect(screen.queryByText(stillFree)).toBeNull();
    expect([asked.record.length, asked.list.length, asked.read.length]).toEqual([1, 2, 1]);
    expect(fact(check(), "Text")).toHaveTextContent("My draft.");

    await user.click(button("Save"));
    await waitFor(() => expect(onNavigate).toHaveBeenLastCalledWith({ repositoryId: "rp_iris", noteId: "nt_7" }));
    expect(asked.record).toHaveLength(2);
    expect(asked.record[1]).toEqual(asked.record[0]);
  });

  it.each([{ creation_generation: "gen_2" }, { stream: "st_2" }])("was not created when the task is free in a list that has changed, and the next save is for that list (%j)", async (change) => {
    hub.record = silentOnce();
    hub.read = nobodyHas;
    const { onNavigate, user } = await startCreate();
    await reviewCreate(user);
    hub.list = () => ({ ...handoffsPage, ...change });
    await user.click(button("Save"));
    expect(await screen.findByText(stillFree)).toBeVisible();
    expect(screen.queryByText(unsure)).toBeNull();
    expect(asked.record).toHaveLength(1);

    await user.click(button("Save"));
    await waitFor(() => expect(onNavigate).toHaveBeenLastCalledWith({ repositoryId: "rp_iris", noteId: "nt_7" }));
    expect(asked.record).toHaveLength(2);
    expect(asked.record[1]).toEqual({ ...asked.record[0], ...change });
  });

  it.each([
    ["the list", "list", () => HttpResponse.error()],
    ["the list", "list", () => refusal(503, "temporarily_unavailable")],
    ["the task", "read", () => HttpResponse.text("bad gateway", { status: 502 })],
  ] as const)("is not sent again before the hub has said whether it is there, when %s can't be read (%s)", async (_name, route, failure) => {
    hub.record = silentOnce();
    const { user } = await startCreate();
    await reviewCreate(user);
    hub[route] = failure;
    await user.click(button("Save"));
    expect(await screen.findByText(unsure)).toBeVisible();
    expect(screen.queryByText(/Nothing was saved/)).toBeNull();
    expect(fact(check(), "Text")).toHaveTextContent("My draft.");

    // The next save only looks again, and so does the one after it.
    await user.click(button("Save"));
    await waitFor(() => expect(asked.list).toHaveLength(3));
    expect(await screen.findByText(unsure)).toBeVisible();
    hub.list = () => handoffsPage;
    hub.read = () => handoffDetail;
    await user.click(button("Save"));
    expect(await screen.findByRole("button", { name: "Open it" })).toBeVisible();
    expect(asked.record).toHaveLength(1);
  });

  it("is looked for also after access was lost for a while, and the list that it was sent for decides what that means", async () => {
    hub.record = silentOnce();
    hub.read = nobodyHas;
    const { onNavigate, user } = await startCreate();
    await reviewCreate(user);
    hub.list = () => refusal(404, "not_found");
    await user.click(button("Save"));
    await waitFor(() => expect(screen.getAllByText("Iris doesn't know this repository, or you may not read it.")).toHaveLength(2));
    hub.list = () => ({ ...handoffsPage, creation_generation: "gen_5" });
    await user.click(button("Try again"));
    await waitFor(() => expect(button("Save")).toBeEnabled());

    // The page shows the changed list already. Only what was sent is older.
    await user.click(button("Save"));
    expect(await screen.findByText(stillFree)).toBeVisible();
    expect(asked.record).toHaveLength(1);
    await user.click(button("Save"));
    await waitFor(() => expect(onNavigate).toHaveBeenLastCalledWith({ repositoryId: "rp_iris", noteId: "nt_7" }));
    expect(asked.record.map(({ creation_generation }) => creation_generation)).toEqual(["gen_1", "gen_5"]);
  });

  it("doesn't stop a create for another task, and each of the two is looked for on its own", async () => {
    hub.record = () => HttpResponse.error();
    hub.read = nobodyHas;
    const { user } = await startCreate();
    await reviewCreate(user);
    hub.list = () => HttpResponse.error();
    await user.click(button("Save"));
    await screen.findByText(unsure);
    await nextTask(user, "issue-8");
    expect(screen.queryByText(unsure)).toBeNull();
    await user.click(button("Save"));
    await screen.findByText(unsure);
    expect(asked.record.map(({ task: name }) => name)).toEqual(["issue-7", "issue-8"]);

    // The hub answers for the second one. That says nothing about the first.
    hub.list = () => ({ ...handoffsPage, creation_generation: "gen_2" });
    await user.click(button("Save"));
    await screen.findByText(stillFree);
    await nextTask(user, "issue-7");
    await user.click(button("Save"));
    await screen.findByText(stillFree);
    expect(asked.read.map(({ task: name }) => name)).toEqual(["issue-8", "issue-7"]);
    expect(asked.record).toHaveLength(2);
  });
});

describe("an update", () => {
  it("starts with the current text, and shows the new version after the save", async () => {
    const { user } = await startUpdate();
    expect(text()).toHaveValue("The parser tests passed.");
    expect(text()).toHaveFocus();
    await user.type(text(), " All of them.");
    await user.click(button("Review"));
    expect(fact(check(), "Repository")).toHaveTextContent("iris");
    expect(fact(check(), "Task")).toHaveTextContent("issue-42");
    hub.read = () => ({ ...handoffDetail, head_sequence: 8, untrusted_data: { ...handoffDetail.untrusted_data, text: "The new text." } });
    await user.click(button("Save"));
    expect(await one().findByText("The new text.")).toBeVisible();
    expect(said(one())).toHaveTextContent("Saved as version 8.");
    expect(screen.queryByRole("textbox")).toBeNull();
    expect(screen.getByRole("heading", { name: "issue-42" })).toHaveFocus();
    await waitFor(() => expect(asked.history).toHaveLength(2));
    expect(asked.record).toEqual([{ repository_id: "rp_iris", stream: "st_1", note_id: "nt_42", expected_head: 7, text: "The parser tests passed. All of them." }]);
  });

  it("starts empty when the handoff was withdrawn", async () => {
    hub.read = () => ({ ...handoffDetail, state: "withdrawn", untrusted_data: { task: "issue-42", author_name: "Anna" } });
    await startUpdate();
    expect(text()).toHaveValue("");
    expect(button("Review")).toBeDisabled();
  });

  it("shows the newest version after a conflict, and needs a new check before it saves over it", async () => {
    hub.record = ({ expected_head }) => expected_head === 8 ? { stream: "st_1", note_id: "nt_42", head_sequence: 9, recorded_at: "2027-01-01T10:02:00.000Z" } : refusal(409, "conflict", { note_id: "nt_42", head_sequence: 8 });
    const { user } = await startUpdate();
    await reviewUpdate(user);
    hub.read = () => ({ ...handoffDetail, head_sequence: 8, untrusted_data: { ...handoffDetail.untrusted_data, text: "Somebody else's text." } });
    await user.click(button("Save"));
    expect(await screen.findByText(newerDraft)).toBeVisible();
    expect(one().getByText("Somebody else's text.")).toBeVisible();
    expect(text()).toHaveValue("My draft.");
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    expect(asked.record).toHaveLength(1);

    await user.click(button("Review"));
    await user.click(button("Save"));
    await screen.findByText("Saved as version 9.");
    expect(asked.record.map(({ expected_head }) => expected_head)).toEqual([7, 8]);
  });

  it("keeps its draft when the newest version can't be read for a while after a conflict", async () => {
    hub.record = () => refusal(409, "conflict", { note_id: "nt_42", head_sequence: 8 });
    const { user } = await startUpdate();
    await reviewUpdate(user);
    hub.read = () => refusal(503, "temporarily_unavailable");
    await user.click(button("Save"));
    expect(await one().findByText("Iris can't show handoffs at the moment. Try again in a minute.")).toBeVisible();
    expect(screen.queryByText(newerDraft)).toBeNull();
    expect(button("Save")).toBeDisabled();
    await user.click(button("Back"));
    expect(text()).toHaveValue("My draft.");
    await user.click(button("Cancel"));
    expect(screen.getByRole("heading", { name: "issue-42" })).toHaveFocus();
  });

  it("closes when the handoff turns out to be gone after a conflict, and doesn't come back", async () => {
    hub.record = () => refusal(409, "conflict", { note_id: "nt_42", head_sequence: 8 });
    const { user } = await startUpdate();
    await reviewUpdate(user);
    hub.read = () => refusal(404, "not_found");
    await user.click(button("Save"));
    expect(await one().findByText("Iris doesn't know this handoff, or you may not read its repository.")).toBeVisible();
    expect(screen.queryByRole("form")).toBeNull();
    await waitFor(() => expect(button("Try again")).toHaveFocus());
    hub.read = () => handoffDetail;
    await user.click(button("Try again"));
    expect(await screen.findByRole("button", { name: "Update" })).toBeVisible();
    expect(screen.queryByRole("form")).toBeNull();
  });

  it("can't be saved while the handoff is read again", async () => {
    const answer = held();
    const { user } = await startUpdate();
    await reviewUpdate(user);
    hub.read = async () => { await answer.waiting; return handoffDetail; };
    await user.click(button("Refresh"));
    expect(button("Save")).toBeDisabled();
    answer.release();
    await waitFor(() => expect(button("Save")).toBeEnabled());
  });

  it("needs a new check when the hub was restored and its version has the same number", async () => {
    hub.record = ({ stream }) => stream === "st_1" ? refusal(409, "stale_stream") : { stream, note_id: "nt_42", head_sequence: 8, recorded_at: "2027-01-01T10:02:00.000Z" };
    const { user } = await startUpdate();
    await reviewUpdate(user);
    await user.click(button("Save"));
    await screen.findByText("The hub was restored from a backup, so nothing was changed. Press Refresh above and check again before you go on.");
    hub.read = () => ({ ...handoffDetail, stream: "st_2", untrusted_data: { ...handoffDetail.untrusted_data, text: "The restored text." } });
    await user.click(button("Refresh"));
    expect(await screen.findByText(newerDraft)).toBeVisible();
    expect(one().getByText("The restored text.")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    expect(text()).toHaveValue("My draft.");

    await user.click(button("Review"));
    await user.click(button("Save"));
    await screen.findByText("Saved as version 8.");
    expect(asked.record.map(({ stream }) => stream)).toEqual(["st_1", "st_2"]);
  });

  it.each(silences)("is checked again after %s, once the handoff was read again", async (_name, silence) => {
    hub.record = () => asked.record.length < 3 ? silence() : { stream: "st_1", note_id: "nt_42", head_sequence: 8, recorded_at: "2027-01-01T10:02:00.000Z" };
    const { user } = await startUpdate();
    await reviewUpdate(user);
    const answer = held();
    hub.read = async () => { await answer.waiting; return handoffDetail; };
    await user.click(button("Save"));
    expect(await screen.findByText(unsure)).toBeVisible();
    await waitFor(() => expect(asked.read).toHaveLength(2));
    expect(text()).toHaveValue("My draft.");
    expect(text()).toHaveFocus();
    expect(button("Review")).toBeDisabled();
    answer.release();
    await waitFor(() => expect(button("Review")).toBeEnabled());
    expect(screen.queryByText(newerDraft)).toBeNull();

    // The line stays until the next attempt. When that gets no answer either, the check closes again.
    await user.click(button("Review"));
    expect(screen.getByText(unsure)).toBeVisible();
    await user.click(button("Save"));
    await waitFor(() => expect(asked.read).toHaveLength(3));
    expect(screen.getByText(unsure)).toBeVisible();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    await waitFor(() => expect(button("Review")).toBeEnabled());
    expect(asked.record).toHaveLength(2);

    await user.click(button("Review"));
    await user.click(button("Save"));
    await screen.findByText("Saved as version 8.");
    expect(screen.queryByText(unsure)).toBeNull();
    expect(asked.record.map(({ expected_head }) => expected_head)).toEqual([7, 7, 7]);
  });

  it("shows that it was made after all when it got no answer and the handoff has a newer version", async () => {
    hub.record = ({ expected_head }) => expected_head === 8 ? { stream: "st_1", note_id: "nt_42", head_sequence: 9, recorded_at: "2027-01-01T10:02:00.000Z" } : HttpResponse.error();
    const { user } = await startUpdate();
    await reviewUpdate(user);
    hub.read = () => ({ ...handoffDetail, head_sequence: 8, untrusted_data: { ...handoffDetail.untrusted_data, text: "The text that was saved." } });
    await user.click(button("Save"));
    expect(await screen.findByText(newerDraft)).toBeVisible();
    expect(screen.getByText(unsure)).toBeVisible();
    expect(one().getByText("The text that was saved.")).toBeVisible();
    expect(text()).toHaveValue("My draft.");
    await user.click(button("Review"));
    await user.click(button("Save"));
    await screen.findByText("Saved as version 9.");
    expect(asked.record.map(({ expected_head }) => expected_head)).toEqual([7, 8]);
  });

  it.each([
    ["a pause of the hub", () => refusal(503, "temporarily_unavailable")],
    ["a lost connection", () => HttpResponse.error()],
  ])("can't be checked again while the handoff can't be read because of %s", async (_name, failure) => {
    hub.record = () => HttpResponse.error();
    const { user } = await startUpdate();
    await reviewUpdate(user);
    hub.read = failure;
    await user.click(button("Save"));
    await one().findByRole("button", { name: "Try again" });
    expect(screen.getByText(unsure)).toBeVisible();
    expect(text()).toHaveValue("My draft.");
    expect(button("Review")).toBeDisabled();
    hub.read = () => handoffDetail;
    await user.click(button("Try again"));
    await waitFor(() => expect(button("Review")).toBeEnabled());
    expect(text()).toHaveValue("My draft.");
    expect(asked.record).toHaveLength(1);
  });

  it("waits for a handoff that was read after the failure, and not only after the save", async () => {
    const answer = held();
    hub.record = async () => { await answer.waiting; return HttpResponse.error(); };
    const onReread = vi.fn();
    const form = (handoff: Handoff) => (
      <UpdateHandoff
        handoff={handoff} scope={{ kind: "handoffs", repositoryId: "rp_iris" }} repository="iris" current newer={false}
        onSaved={() => {}} onReread={onReread} onLost={() => {}} onCancel={() => {}}
      />
    );
    const user = userEvent.setup();
    const { rerender } = render(form(handoffDetail));
    await user.click(button("Review"));
    await user.click(button("Save"));
    await waitFor(() => expect(asked.record).toHaveLength(1));
    const meanwhile = { ...handoffDetail };
    rerender(form(meanwhile));
    expect(onReread).not.toHaveBeenCalled();
    answer.release();
    await screen.findByText(unsure);
    expect(onReread).toHaveBeenCalledOnce();
    rerender(form(meanwhile));
    expect(button("Review")).toBeDisabled();
    rerender(form({ ...handoffDetail }));
    expect(button("Review")).toBeEnabled();
  });

  it.each([
    ["too_large", () => refusal(413, "too_large", { limit: "note_text_limit", max: 4096 }), "The text is too long. At most 4096 bytes fit."],
    ["forbidden", () => refusal(403, "forbidden"), "You may read these handoffs but not change them."],
    ["bad_request", () => refusal(400, "bad_request"), "Iris did not accept this change. Check what you entered."],
    ["temporarily_unavailable", () => refusal(503, "temporarily_unavailable"), "Iris can't make changes at the moment. Nothing was changed. Try again in a minute."],
  ])("keeps its draft and the handoff after %s", async (_name, answer, message) => {
    hub.record = answer;
    const { user } = await startUpdate();
    await reviewUpdate(user);
    await user.click(button("Save"));
    expect(await screen.findByText(message)).toBeVisible();
    expect(one().getByText("The parser tests passed.")).toBeVisible();
    await user.click(button("Back"));
    expect(text()).toHaveValue("My draft.");
    expect(asked.record).toHaveLength(1);
    expect(asked.read).toHaveLength(1);
  });

  it.each([
    ["not_found", 404, {}, "Iris doesn't know this handoff, or you may not read its repository."],
    ["notes_off", 403, {}, "Handoffs are turned off on this hub."],
    ["scope_closed", 409, { reason: "isolated" }, "The hub was restored from a backup, so the handoffs of this repository are closed. This version of Iris can't open them again. An operator can delete them all, and then new ones can be written."],
  ])("goes with the handoff and its history when the hub answers %s", async (code, status, details, message) => {
    hub.record = () => refusal(status, code, details);
    const { container, user } = await startUpdate();
    await user.type(text(), " All of them.");
    await user.click(button("Review"));
    hub.read = () => refusal(status, code, details);
    await user.click(button("Save"));
    await waitFor(() => expect(screen.queryByRole("region", { name: "History" })).toBeNull());
    expect(container).not.toHaveTextContent("The parser tests passed.");
    expect(screen.queryByRole("heading", { name: "issue-42" })).toBeNull();
    expect(screen.queryByRole("form")).toBeNull();
    expect(screen.getByRole("alert")).toHaveTextContent(message);
    expect(asked.record).toHaveLength(1);
  });
});

describe("the line about a save", () => {
  const save = async (user: UserEvent) => {
    await reviewUpdate(user);
    await user.click(button("Save"));
  };

  it.each([
    ["a pause of the hub", () => refusal(503, "temporarily_unavailable")],
    ["a lost connection", () => HttpResponse.error()],
  ])("stays while the handoff is read again, and after %s", async (_name, failure) => {
    const answer = held();
    const { user } = await startUpdate();
    hub.read = async () => { await answer.waiting; return failure(); };
    await save(user);
    await waitFor(() => expect(asked.read).toHaveLength(2));
    expect(said(one())).toHaveTextContent("Saved as version 8.");
    answer.release();
    await one().findByRole("alert");
    expect(said(one())).toHaveTextContent("Saved as version 8.");
  });

  it.each([{ head_sequence: 9 }, { stream: "st_2", head_sequence: 8 }])("goes for good when the page shows another version (%j)", async (other) => {
    const { user } = await startUpdate();
    hub.read = () => ({ ...handoffDetail, head_sequence: 8 });
    await save(user);
    await waitFor(() => expect(asked.read).toHaveLength(2));
    await waitFor(() => expect(one().getByText("Saved as version 8.")).toBeVisible());
    hub.read = () => ({ ...handoffDetail, ...other });
    await user.click(button("Refresh"));
    await waitFor(() => expect(said(one())).toHaveTextContent("The handoff is loaded."));

    hub.read = () => refusal(404, "not_found");
    await user.click(button("Refresh"));
    await one().findByRole("alert");
    expect(said(one())).toBeEmptyDOMElement();
  });

  it("isn't shown on another handoff that the address leads to", async () => {
    const page = (noteId: string) => <HandoffsPanel repositories={repositories} served isOperator target={{ repositoryId: "rp_iris", noteId }} onNavigate={() => {}} />;
    const view = render(page("nt_42"));
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Update" }));
    await save(user);
    await screen.findByText("Saved as version 8.");
    view.rerender(page("nt_43"));
    await waitFor(() => expect(said(one())).toHaveTextContent("The handoff is loaded."));
    expect(screen.queryByText("Saved as version 8.")).toBeNull();
  });
});

it("lists nothing again after a save until the list is opened", async () => {
  const { user } = await startUpdate();
  await reviewUpdate(user);
  await user.click(button("Save"));
  await screen.findByText("Saved as version 8.");
  expect(asked.list).toEqual([]);
  await user.click(button("Back to the list"));
  await waitFor(() => expect(said(list())).toHaveTextContent("The handoffs are loaded."));
  expect(asked.list).toHaveLength(1);
});
