import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent, { type UserEvent } from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { beforeEach, describe, expect, it } from "vitest";

import { App } from "./App";
import OwnNotes from "./OwnNotes";
import { asked, fact, held, history, hub, installOwnHub, list, one, refusal, said } from "./test/handoffHub";
import { operatorSession, preferenceDetail, preferenceHistory, preferencesPage, server } from "./test/server";
import { drainRequests } from "./test/setup";

const words = "Short answers, please.";
const head = { stream: "st_1", note_id: "nt_42", expected_head: 7 };
const newerDraft = "There is a newer version of this note. Read it before you save. Your text is still in the form.";
const newer = "There is a newer version of this note. Read it before you go on.";
const unavailable = "Iris can't show your notes at the moment. Try again in a minute.";
const warning = "Only you can read this note, here in the console. People who administer the database or its backups can see stored text, so don't write passwords, keys or tokens.";
const question = "Delete all your notes with their history? This can't be undone. Backups of the hub can still hold a copy. Number of notes: 3.";

const button = (name: string) => screen.getByRole("button", { name });
const find = (name: string) => screen.findByRole("button", { name });
const names = (role: "button" | "textbox" | "heading") => screen.getAllByRole(role).map((element) => element.textContent);
const name = () => screen.getByRole("textbox", { name: "Note name" });
const text = () => screen.getByRole("textbox", { name: "Text" });
const check = () => screen.getByRole("region", { name: "Check before you save" });
/** The names of the facts that a check or a question shows. */
const facts = (shown: HTMLElement) => Array.from(shown.querySelectorAll("dt"), (term) => term.textContent);

beforeEach(installOwnHub);

const open = (served: boolean | undefined = true) => ({ user: userEvent.setup(), ...render(<OwnNotes served={served} />) });

async function openNote() {
  const view = open();
  await view.user.click(await find("review-style"));
  await one().findByText(words);
  return view;
}

async function start(tool: string) {
  const view = await openNote();
  await view.user.click(button(tool));
  return view;
}

async function write(user: UserEvent, value: string) {
  await user.clear(text());
  await user.click(text());
  await user.paste(value);
}

async function reviewNew() {
  const view = open();
  await view.user.click(await find("New note"));
  await view.user.type(name(), "tone");
  await write(view.user, "Be direct.");
  await view.user.click(button("Review"));
  return view;
}

describe("the list of a person's own notes", () => {
  it("has its own heading, and under it what the notes are for and who can read them", async () => {
    open();
    expect(said(list())).toHaveTextContent("Loading your notes…");
    await find("review-style");
    expect(said(list())).toHaveTextContent("Your notes are loaded.");
    const heading = list().getByRole("heading", { level: 2, name: "Your notes" });
    expect(heading.closest(".panel-heading")!.nextElementSibling).toHaveTextContent("Short notes about how you like to work. Only you can read them, here in the console. Agents and assistants can't read them in this version of Iris. People who administer the database or its backups can see stored text.");
    expect(Array.from(list().getByRole("listitem").querySelectorAll("p > *"), (part) => part.textContent)).toEqual(["Applies now", "Person · Anna", "Version 7", "Bytes: 22"]);
    expect(asked.list).toEqual([{}]);
  });

  it("gives the person every tool, but nothing to share the notes with", async () => {
    const { user } = open();
    await find("review-style");
    expect(names("button")).toEqual(["New note", "Refresh", "review-style", "Delete all"]);
    expect(screen.queryByRole("form")).toBeNull();
    await user.click(button("review-style"));
    await one().findByText(words);
    expect(names("button")).toEqual(["Back to the list", "Refresh", "Update", "Correct the past", "Withdraw", "Delete"]);
  });

  it("says that there are none", async () => {
    hub.list = () => ({ ...preferencesPage, preferences: [] });
    open();
    expect(await screen.findByText("You have no notes.")).toBeVisible();
    expect(names("button")).toEqual(["New note", "Refresh", "Delete all"]);
  });

  it("adds more of them on request", async () => {
    const [item] = preferencesPage.preferences;
    hub.list = ({ before }) => before === undefined ? { ...preferencesPage, next: "cur_2" }
      : { ...preferencesPage, preferences: [{ ...item, note_id: "nt_43", untrusted_data: { name: "tone", author_name: "Anna" } }] };
    const { user } = open();
    await user.click(await find("Show more"));
    await waitFor(() => expect(button("tone")).toHaveFocus());
    expect(said(list())).toHaveTextContent("More notes are shown.");
    expect(button("review-style")).toBeVisible();
    expect(asked.list).toEqual([{}, { before: "cur_2" }]);
  });
});

describe("an open note", () => {
  it("takes the place of the list until the person goes back", async () => {
    const answer = held();
    hub.read = async () => { await answer.waiting; return preferenceDetail; };
    const { user } = open();
    await user.click(await find("review-style"));
    expect(said(one())).toHaveTextContent("Loading the note…");
    expect(screen.getByRole("heading", { level: 2, name: "Note" })).toHaveFocus();
    expect(screen.queryByRole("region", { name: "List of your notes" })).toBeNull();
    answer.release();
    const heading = await screen.findByRole("heading", { level: 2, name: "review-style" });
    expect(heading.innerHTML).toBe("<bdi>review-style</bdi>");
    expect(heading).toHaveFocus();
    expect(said(one())).toHaveTextContent("The note is loaded.");
    await waitFor(() => expect(asked.history).toEqual([{ note_id: "nt_42" }]));
    expect(asked.read).toEqual([{ note_id: "nt_42" }]);

    await user.click(button("Back to the list"));
    expect(screen.getByRole("heading", { name: "Your notes" })).toHaveFocus();
    expect(await find("review-style")).toBeVisible();
    expect(screen.queryByRole("region", { name: "Note" })).toBeNull();
  });

  it("is the person's own text, so nothing says that Iris doesn't check who wrote it", async () => {
    await openNote();
    expect(one().getByText(words).tagName).toBe("BDI");
    expect(screen.queryByText(/wrote this text/)).toBeNull();
    expect(fact(one(), "Author")).toHaveTextContent("Person · Anna");
  });

  it("shows a source commit that the hub has, here and in the history", async () => {
    const source_commit = "9f312ba49f312ba49f312ba49f312ba49f312ba4";
    hub.read = () => ({ ...preferenceDetail, untrusted_data: { ...preferenceDetail.untrusted_data, source_commit } });
    hub.history = () => ({ ...preferenceHistory, versions: [{ ...preferenceHistory.versions[0]!, untrusted_data: { text: words, source_commit } }] });
    await openNote();
    expect(fact(one(), "Source commit")).toHaveTextContent(source_commit);
    await history().findByRole("listitem");
    expect(fact(history(), "Source commit")).toHaveTextContent(source_commit);
  });

  it("can have no version left", async () => {
    hub.history = () => ({ ...preferenceHistory, versions: [] });
    await openNote();
    expect(await screen.findByText("Iris keeps no version of this note.")).toBeVisible();
  });

  it("goes when the hub refuses its history, and stays away until the hub shows it again", async () => {
    hub.history = () => refusal(404, "not_found");
    const { user } = open();
    await user.click(await find("review-style"));
    expect(await one().findByRole("alert")).toHaveTextContent("Iris doesn't know this note.");
    expect(screen.queryByText(words)).toBeNull();

    const answer = held();
    hub.read = async () => { await answer.waiting; return refusal(503, "temporarily_unavailable"); };
    await user.click(button("Refresh"));
    await waitFor(() => expect(asked.read).toHaveLength(2));
    expect(said(one())).toHaveTextContent("Loading the note…");
    expect(screen.queryByText(words)).toBeNull();
    expect(screen.queryByText("review-style")).toBeNull();
    answer.release();
    expect(await one().findByRole("alert")).toHaveTextContent(unavailable);
    expect(screen.queryByText(words)).toBeNull();
    expect(names("button")).toEqual(["Back to the list", "Refresh", "Try again"]);
    expect(screen.queryByRole("region", { name: "History" })).toBeNull();

    hub.read = () => preferenceDetail;
    hub.history = () => preferenceHistory;
    await user.click(button("Try again"));
    expect(await one().findByText(words)).toBeVisible();
    expect(await history().findByText(words)).toBeVisible();
  });
});

describe("a new note", () => {
  it("has a name and a text and nothing else, in the form, in the check and in the request", async () => {
    hub.record = () => ({ stream: "st_1", note_id: "nt_7", head_sequence: 1, recorded_at: "2027-01-01T10:01:00.000Z", creation_generation: "gen_2" });
    hub.read = () => ({ ...preferenceDetail, note_id: "nt_7", head_sequence: 1, untrusted_data: { name: "tone", text: "Be direct." } });
    const { user } = open();
    await user.click(await find("New note"));
    const form = within(screen.getByRole("form", { name: "New note" }));
    expect(form.getByRole("heading", { level: 3, name: "New note" })).toBeVisible();
    expect(form.getByText(warning)).toBeVisible();
    expect(form.getAllByRole("textbox")).toEqual([name(), text()]);
    await user.type(name(), "tone");
    await write(user, "Be direct.");
    await user.click(button("Review"));

    expect(screen.getByRole("heading", { level: 4, name: "Check before you save" })).toHaveFocus();
    expect(facts(check())).toEqual(["Name", "Text"]);
    expect(fact(within(check()), "Name")!.innerHTML).toBe("<bdi>tone</bdi>");
    expect(fact(within(check()), "Text")).toHaveTextContent("Be direct.");
    await user.click(button("Save"));
    expect(await screen.findByText("Saved as version 1.")).toBeVisible();
    const heading = await screen.findByRole("heading", { level: 2, name: "tone" });
    await waitFor(() => expect(heading).toHaveFocus());
    expect(asked.record).toEqual([{ stream: "st_1", name: "tone", creation_generation: "gen_1", text: "Be direct." }]);
    expect(asked.read).toEqual([{ note_id: "nt_7" }]);
  });

  it("holds 1,024 bytes at most", async () => {
    const { user } = open();
    await user.click(await find("New note"));
    await user.type(name(), "tone");
    await write(user, "ż".repeat(512));
    expect(screen.getByText("1024 of 1024 bytes")).not.toHaveAttribute("data-state");
    expect(text()).toHaveAttribute("aria-invalid", "false");
    expect(button("Review")).toBeEnabled();
    await user.paste("a");
    expect(screen.getByText("1025 of 1024 bytes")).toHaveAttribute("data-state", "error");
    expect(text()).toHaveAttribute("aria-invalid", "true");
    expect(button("Review")).toBeDisabled();
  });

  it("leads to the note that has the name already", async () => {
    hub.record = () => refusal(409, "conflict", { note_id: "nt_42", head_sequence: 7 });
    const { user } = await reviewNew();
    await user.click(button("Save"));
    expect(await screen.findByText("A note with this name exists already. Copy your text first, then open it and update it there.")).toBeVisible();
    await user.click(button("Open it"));
    expect(await one().findByText(words)).toBeVisible();
    expect(asked.record).toHaveLength(1);
  });

  it("is looked up by its name when the list has changed, and saved again only by the person", async () => {
    hub.record = ({ creation_generation }) => creation_generation === "gen_1" ? refusal(409, "stale_generation")
      : { stream: "st_1", note_id: "nt_42", head_sequence: 7, recorded_at: "2027-01-01T10:01:00.000Z" };
    hub.read = ({ name: wanted }) => wanted === undefined ? preferenceDetail : refusal(404, "not_found");
    const { user } = await reviewNew();
    hub.list = () => ({ ...preferencesPage, creation_generation: "gen_2" });
    await user.click(button("Save"));
    expect(await screen.findByText("Your list of notes changed while you wrote. No note has this name. Save again if you still want to.")).toBeVisible();
    expect(asked.list).toEqual([{}, {}]);
    expect(asked.read).toEqual([{ name: "tone" }]);
    expect(asked.record).toHaveLength(1);
    await user.click(button("Save"));
    expect(await screen.findByRole("heading", { level: 2, name: "review-style" })).toBeVisible();
    expect(asked.record[1]).toEqual({ stream: "st_1", name: "tone", creation_generation: "gen_2", text: "Be direct." });
  });

  it("says that nothing was saved when the list has changed and can't be read", async () => {
    hub.record = () => refusal(409, "stale_generation");
    const { user } = await reviewNew();
    hub.list = () => HttpResponse.error();
    await user.click(button("Save"));
    expect(await screen.findByText("Your list of notes changed while you wrote, and Iris could not read it again. Nothing was saved. Try again.")).toBeVisible();
    expect(asked.record).toHaveLength(1);
  });

  it.each([
    [413, "too_large", { limit: "note_count_limit", max: 16 }, "You have 16 notes already. Delete one before you add another."],
    [413, "too_large", { limit: "note_text_limit", max: 1024 }, "The text is too long. At most 1024 bytes fit."],
    [403, "notes_off", {}, "Notes are turned off on this hub."],
    [503, "temporarily_unavailable", {}, "Iris can't make changes at the moment. Nothing was changed. Try again in a minute."],
    // Nobody gives a person rights to their own notes, so a hub that forbids it has another reason.
    [403, "forbidden", {}, "Iris did not accept this change. Check what you entered."],
    // The hub knows everybody who is signed in, so this isn't about what they may read.
    [404, "not_found", {}, "Iris did not accept this change. Check what you entered."],
  ])("says why the hub doesn't save it (%i %s %j)", async (status, code, details, message) => {
    hub.record = () => refusal(status, code, details);
    const { user } = await reviewNew();
    await user.click(button("Save"));
    expect(await screen.findByText(message)).toBeVisible();
    expect(within(check()).getByText("Be direct.")).toBeVisible();
  });

  it("can't be saved when the hub takes no notes, and doesn't speak of rights then either", async () => {
    const { user } = await reviewNew();
    hub.list = () => ({ ...preferencesPage, can_record: false });
    await user.click(button("Refresh"));
    expect(await screen.findByText("Iris did not accept this change. Check what you entered.")).toBeVisible();
    expect(button("Save")).toBeDisabled();
  });
});

describe("a change of one's own note", () => {
  it("updates the text, and asks for a new check after a conflict", async () => {
    hub.record = ({ expected_head }) => expected_head === 7 ? refusal(409, "conflict", { note_id: "nt_42", head_sequence: 8 })
      : { stream: "st_1", note_id: "nt_42", head_sequence: 9, recorded_at: "2027-01-01T10:01:00.000Z" };
    const { user } = await start("Update");
    expect(screen.getByText(warning)).toBeVisible();
    expect(screen.getAllByRole("textbox")).toEqual([text()]);
    expect(screen.getByText("22 of 1024 bytes")).toBeVisible();
    await write(user, "Long answers.");
    await user.click(button("Review"));
    expect(facts(check())).toEqual(["Name", "Text"]);
    hub.read = () => ({ ...preferenceDetail, head_sequence: 8 });
    await user.click(button("Save"));
    expect(await screen.findByText(newerDraft)).toBeVisible();
    expect(text()).toHaveValue("Long answers.");
    await waitFor(() => expect(button("Review")).toBeEnabled());
    await user.click(button("Review"));
    await user.click(button("Save"));
    expect(await screen.findByText("Saved as version 9.")).toBeVisible();
    expect(asked.record).toEqual([{ ...head, text: "Long answers." }, { ...head, expected_head: 8, text: "Long answers." }]);
  });

  it("can't make the text longer than 1,024 bytes", async () => {
    const { user } = await start("Update");
    await write(user, "a".repeat(1025));
    expect(button("Review")).toBeDisabled();
  });

  it("corrects the past", async () => {
    hub.correct = () => refusal(409, "conflict", { note_id: "nt_42", head_sequence: 8 });
    const { user } = await start("Correct the past");
    expect(screen.getByText(warning)).toBeVisible();
    fireEvent.change(screen.getByLabelText("From"), { target: { value: "2026-12-30T08:00" } });
    await write(user, "a".repeat(1025));
    expect(button("Review")).toBeDisabled();
    await write(user, "Long answers.");
    await user.click(button("Review"));
    expect(facts(check())).toEqual(["Name", "Time", "Text"]);
    hub.read = () => ({ ...preferenceDetail, head_sequence: 8 });
    await user.click(button("Save"));
    expect(await screen.findByText(newerDraft)).toBeVisible();
    expect(asked.correct).toEqual([{ ...head, valid_from: new Date("2026-12-30T08:00").toISOString(), text: "Long answers." }]);
  });

  it("withdraws the note", async () => {
    hub.withdraw = () => refusal(409, "conflict", { note_id: "nt_42", head_sequence: 8 });
    const { user } = await start("Withdraw");
    expect(screen.getByText("A withdrawn note stays in the list with its history, and its name stays taken. The list says that it no longer applies.")).toBeVisible();
    await user.click(button("Review"));
    expect(facts(check())).toEqual(["Name", "Time"]);
    hub.read = () => ({ ...preferenceDetail, head_sequence: 8 });
    await user.click(button("Save"));
    expect(await screen.findByText(newer)).toBeVisible();
    expect(asked.withdraw).toEqual([head]);
  });

  it.each([
    ["not_found", 404, {}, "Iris doesn't know this note."],
    ["scope_closed", 409, { reason: "purge" }, "Iris is deleting your notes. Try again in a minute."],
  ])("takes the text away when the hub answers %s", async (code, status, details, message) => {
    const { user } = await start("Update");
    await user.click(button("Review"));
    hub.record = () => refusal(status, code, details);
    hub.read = () => refusal(status, code, details);
    await user.click(button("Save"));
    await waitFor(() => expect(screen.queryByText(words)).toBeNull());
    expect(await screen.findByRole("alert")).toHaveTextContent(message);
    expect(screen.queryByRole("form")).toBeNull();
  });

  it("deletes the note after a question that names it, and shows the list again", async () => {
    const { user } = await start("Delete");
    expect(await screen.findByText("Delete this note and its whole history? This can't be undone. The name becomes free again. Backups of the hub can still hold a copy.")).toBeVisible();
    const asks = screen.getByRole("group", { name: "Delete" });
    expect(facts(asks)).toEqual(["Name"]);
    expect(fact(within(asks), "Name")!.innerHTML).toBe("<bdi>review-style</bdi>");
    await waitFor(() => expect(button("Cancel")).toHaveFocus());
    for (const choice of ["Cancel", "Delete for good"]) {
      expect(button(choice), choice).toHaveAccessibleDescription("Delete this note and its whole history? This can't be undone. The name becomes free again. Backups of the hub can still hold a copy. Name review-style");
    }
    await user.click(button("Delete for good"));
    expect(await find("review-style")).toBeVisible();
    await waitFor(() => expect(screen.getByRole("heading", { name: "Your notes" })).toHaveFocus());
    expect(asked["delete/preview"]).toEqual([{ note_id: "nt_42" }]);
    expect(asked.delete).toEqual([head]);
  });

  it("first shows a version that the person hasn't seen", async () => {
    hub["delete/preview"] = () => ({ stream: "st_1", creation_generation: "gen_1", note_id: "nt_42", head_sequence: 8 });
    hub.read = () => ({ ...preferenceDetail, head_sequence: 6 + asked.read.length });
    await start("Delete");
    expect(await screen.findByText(newer)).toBeVisible();
    expect(asked.delete).toEqual([]);
  });
});

describe("the deletion of all one's own notes", () => {
  it("asks with the number of notes, which says all that there is to say", async () => {
    const { user } = open();
    await user.click(await find("Delete all"));
    expect(await screen.findByText(question)).toBeVisible();
    expect(screen.getByRole("group", { name: "Delete all" }).querySelector("dl")).toBeNull();
    for (const choice of ["Cancel", "Delete all for good"]) {
      expect(button(choice), choice).toHaveAccessibleDescription(question);
      expect(button(choice).getAttribute("aria-describedby")).not.toContain(" ");
    }
    hub.list = () => refusal(409, "scope_closed", { reason: "purge" });
    await user.click(button("Delete all for good"));
    expect(await screen.findByText("Iris is deleting your notes. Try again in a minute.")).toBeVisible();
    expect(screen.queryByRole("button", { name: "review-style" })).toBeNull();
    expect(asked["purge/preview"]).toEqual([{}]);
    expect(asked.purge).toEqual([{ stream: "st_1", creation_generation: "gen_1" }]);
  });

  it("asks again when the notes changed after the question", async () => {
    hub.purge = () => refusal(409, "stale_generation");
    const { user } = open();
    await user.click(await find("Delete all"));
    await user.click(await find("Delete all for good"));
    expect(await screen.findByText("Your notes changed. Check the number again before you delete them.")).toBeVisible();
    expect(screen.queryByText(question)).toBeNull();
    expect(asked.purge).toHaveLength(1);
  });
});

describe("a hub that doesn't show the notes", () => {
  it.each([
    [409, "scope_closed", { reason: "isolated" }, "The hub was restored from a backup, so your notes are closed. This version of Iris can't open them again. You can delete them all and write new ones.", true],
    [409, "scope_closed", { reason: "recovery_pending" }, "The hub was restored, and an operator has to finish the recovery. Until then, your notes are closed. Tell an operator.", true],
    [503, "temporarily_unavailable", {}, unavailable, true],
    [409, "scope_closed", { reason: "purge" }, "Iris is deleting your notes. Try again in a minute.", false],
    [403, "notes_off", {}, "Notes are turned off on this hub.", true],
    [404, "not_found", {}, "Iris could not load this. Try again.", false],
    [403, "forbidden", {}, "Iris could not load this. Try again.", false],
  ])("says why, and still deletes them all where it can (%i %s %j)", async (status, code, details, message, deletes) => {
    hub.list = () => refusal(status, code, details);
    open();
    expect(await screen.findByRole("alert")).toHaveTextContent(message);
    expect(names("button")).toEqual(["Refresh", "Try again", ...(deletes ? ["Delete all"] : [])]);
  });
});

describe("a hub with notes turned off", () => {
  const off = "Notes are turned off on this hub. You can still delete all your notes.";
  const left = (count: number) => ({ stream: "st_1", creation_generation: "gen_1", count });

  it("asks once what is left, and shows nothing for nothing", async () => {
    const answer = held();
    hub["purge/preview"] = async () => { await answer.waiting; return left(0); };
    const { container, rerender } = open(false);
    await waitFor(() => expect(asked["purge/preview"]).toEqual([{}]));
    expect(container).toBeEmptyDOMElement();
    answer.release();
    await act(() => drainRequests());
    // The console gets its session again from time to time.
    rerender(<OwnNotes served={false} />);
    await act(() => drainRequests());
    expect(container).toBeEmptyDOMElement();
    expect(asked["purge/preview"]).toHaveLength(1);
  });

  it("lets the person delete what is left, and do nothing else", async () => {
    const answer = held();
    hub["purge/preview"] = async () => { await answer.waiting; return left(3); };
    const { container, user } = open(false);
    await waitFor(() => expect(asked["purge/preview"]).toHaveLength(1));
    expect(container).toBeEmptyDOMElement();
    answer.release();
    const region = await screen.findByRole("region", { name: "Your notes" });
    const heading = within(region).getByRole("heading", { level: 2, name: "Your notes" });
    expect(region.closest(".panel.handoffs-panel")).toBe(container.firstElementChild);
    expect(within(region).getByText(off)).toBeVisible();
    expect(names("button")).toEqual(["Delete all"]);
    expect(screen.queryByText(/Short notes/)).toBeNull();

    await user.click(button("Delete all"));
    expect(await screen.findByText(question)).toBeVisible();
    await user.click(button("Delete all for good"));
    expect(await screen.findByText("Iris is deleting your notes.")).toBeVisible();
    expect(heading).toHaveFocus();
    expect(screen.queryByText(off)).toBeNull();
    expect(screen.queryByRole("button")).toBeNull();
    expect(asked.purge).toEqual([{ stream: "st_1", creation_generation: "gen_1" }]);
    expect(asked.list).toEqual([]);
  });

  it.each([
    ["a refusal", () => refusal(503, "temporarily_unavailable"), unavailable],
    ["no answer", () => HttpResponse.error(), "Iris could not load this. Try again."],
  ])("offers the deletion also when it got %s, because something may be left", async (_what, failure, message) => {
    hub["purge/preview"] = failure;
    const { user } = open(false);
    expect(await screen.findByText(off)).toBeVisible();
    await user.click(button("Delete all"));
    expect(await screen.findByText(message)).toBeVisible();
    expect(button("Delete all")).toBeEnabled();
  });

  it("closes an open note when it turns them off", async () => {
    const { rerender } = await openNote();
    rerender(<OwnNotes served={false} />);
    expect(screen.queryByText(words)).toBeNull();
    expect(await screen.findByText(off)).toBeVisible();
    expect(names("button")).toEqual(["Delete all"]);
  });
});

describe("the account view", () => {
  function openAccount(session: { notes?: boolean }) {
    const member = { ...operatorSession, ...session, account: { ...operatorSession.account, role: "member" } };
    server.use(http.get("*/v1/ui/session", () => HttpResponse.json(member)));
    window.history.replaceState(null, "", "/#/account");
    return { user: userEvent.setup(), ...render(<App connect={() => () => {}} refreshGap={0} />) };
  }
  /** Everywhere that a page can leave something behind. */
  const leftBehind = () => JSON.stringify([
    Object.entries(localStorage), Object.entries(sessionStorage), document.cookie, window.location.href, document.title, window.history.state, window.history.length,
  ]);

  it("has the notes in a panel below its cards, inside the console's styles, with every tool for a member", async () => {
    const { container, user } = openAccount({ notes: true });
    await find("review-style");
    const panel = container.querySelector<HTMLElement>(".operator-console .settings-grid + .panel.handoffs-panel")!;
    expect(screen.getAllByRole("heading", { level: 1 }).map((heading) => heading.textContent)).toEqual(["Account"]);
    expect(within(panel).getAllByRole("heading").map((heading) => `${heading.tagName} ${heading.textContent}`)).toEqual(["H2 Your notes"]);
    expect(panel.nextElementSibling).toBeNull();
    await user.click(button("review-style"));
    await within(panel).findByText(words, { selector: "section[aria-label='Note'] bdi" });
    expect(within(panel).getAllByRole("button").map((tool) => tool.textContent)).toEqual(["Back to the list", "Refresh", "Update", "Correct the past", "Withdraw", "Delete"]);
  });

  it("leaves nothing of a note in the address, the title or the storage of the browser", async () => {
    const { user } = openAccount({ notes: true });
    await find("review-style");
    const before = leftBehind();
    await user.click(button("review-style"));
    await one().findByText(words);
    expect(leftBehind()).toBe(before);
    await user.click(button("Update"));
    await user.click(button("Review"));
    await user.click(button("Save"));
    await screen.findByText("Saved as version 8.");
    expect(leftBehind()).toBe(before);
    await user.click(button("Back to the list"));
    await find("review-style");
    expect(leftBehind()).toBe(before);
    expect(window.location.hash).toBe("#/account");
  });

  it("offers what is left on a hub with notes turned off", async () => {
    openAccount({ notes: false });
    expect(await screen.findByText("Notes are turned off on this hub. You can still delete all your notes.")).toBeVisible();
    expect(asked.list).toEqual([]);
  });

  it("has no notes and asks for none on an older hub", async () => {
    openAccount({});
    await screen.findByRole("heading", { level: 1, name: "Account" });
    await act(() => drainRequests());
    expect(screen.queryByRole("heading", { name: "Your notes" })).toBeNull();
    expect(Object.values(asked).flat()).toEqual([]);
  });
});
