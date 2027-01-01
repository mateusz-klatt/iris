import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { HttpResponse } from "msw";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { formatWhen } from "./i18n";
import { asked, fact, held, hub, installHub, list, one, open, openOne, refusal, said } from "./test/handoffHub";
import { handoffDetail, handoffsPage } from "./test/server";

const button = (name: string) => screen.getByRole("button", { name });
const text = () => screen.getByRole("textbox", { name: "Text" });
const from = () => screen.getByLabelText("From");
const until = () => screen.getByLabelText("Until (optional)");
const check = () => within(screen.getByRole("region", { name: "Check before you save" }));
const set = (input: HTMLElement, value: string) => fireEvent.change(input, { target: { value } });
const group = (name: string) => within(screen.getByRole("group", { name }));
const unsure = "Iris did not confirm this change. It may have been made. Check before you try again.";
const newer = "There is a newer version of this handoff. Read it before you go on.";
const unavailable = "Iris can't show handoffs at the moment. Try again in a minute.";
/** The refusals that can mean that the person may no longer read, and the text of each on a handoff's page. */
const losses = [
  ["not_found", 404, {}, "Iris doesn't know this handoff, or you may not read its repository."],
  ["scope_closed", 409, { reason: "isolated" }, "The hub was restored from a backup, so the handoffs of this repository are closed. This version of Iris can't open them again. An operator can delete them all, and then new ones can be written."],
] as const;
const head = { repository_id: "rp_iris", stream: "st_1", note_id: "nt_42", expected_head: 7 };
const zone = process.env.TZ;

beforeEach(() => {
  installHub();
  // No summer time, and an offset with minutes: a time sent without conversion would show.
  process.env.TZ = "Asia/Kolkata";
  // Only the date is fixed: an hour before the time of the hub's answers. Timers run.
  vi.useFakeTimers({ toFake: ["Date"], now: new Date("2027-01-01T09:00:00.000Z") });
});
afterEach(() => {
  vi.useRealTimers();
  if (zone === undefined) delete process.env.TZ;
  else process.env.TZ = zone;
});

async function start(tool: string) {
  const view = openOne();
  await view.user.click(await screen.findByRole("button", { name: tool }));
  return view;
}

it("gives the tools of an operator to nobody else", async () => {
  hub.list = () => ({ ...handoffsPage, can_manage: false, sharing_review: true });
  const { user } = open(undefined, { isOperator: false });
  await screen.findByRole("button", { name: "issue-42" });
  expect(screen.queryByRole("button", { name: "Delete all" })).toBeNull();
  expect(screen.queryByRole("form", { name: "Sharing" })).toBeNull();
  expect(screen.queryByText(/Sharing was turned off/)).toBeNull();
  await user.click(button("issue-42"));
  await screen.findByText("The parser tests passed.");
  for (const name of ["Correct the past", "Withdraw", "Delete"]) {
    expect(screen.queryByRole("button", { name })).toBeNull();
  }
});

describe("a correction of the past", () => {
  it("shows the times in UTC before it sends them", async () => {
    const { user } = await start("Correct the past");
    expect(screen.getByText(/What was known before stays in the history/)).toBeVisible();
    expect(screen.getByText(/Don't write passwords, keys, tokens/)).toBeVisible();
    expect(from()).toHaveFocus();
    expect(text()).toHaveValue("");
    await user.type(text(), "It had failed.");
    expect(button("Review")).toBeDisabled();
    set(from(), "2026-12-30T08:00");
    set(until(), "2026-12-31T09:30:15");
    await user.click(button("Review"));
    expect(fact(check(), "Time")).toHaveTextContent("Times are sent in UTC: 2026-12-30T02:30:00.000Z to 2026-12-31T04:00:15.000Z.");
    expect(fact(check(), "Text")).toHaveTextContent("It had failed.");
    await user.click(button("Save"));
    await screen.findByText("Saved as version 8.");
    expect(asked.correct).toEqual([{ ...head, valid_from: "2026-12-30T02:30:00.000Z", valid_until: "2026-12-31T04:00:15.000Z", text: "It had failed." }]);
  });

  it("can have no end, and shows a hostile text as text", async () => {
    const hostile = "<img src=x onerror=alert(1)> [x](https://example.test)";
    const { container, user } = await start("Correct the past");
    set(from(), "2026-12-30T08:00");
    await user.click(text());
    await user.paste(hostile);
    await user.click(button("Review"));
    expect(fact(check(), "Time")).toHaveTextContent("Times are sent in UTC: from 2026-12-30T02:30:00.000Z.");
    expect(check().getByText(hostile).tagName).toBe("BDI");
    expect(container.querySelector("img, a")).toBeNull();
    await user.click(button("Save"));
    await screen.findByText("Saved as version 8.");
    expect(asked.correct).toEqual([{ ...head, valid_from: "2026-12-30T02:30:00.000Z", text: hostile }]);
  });

  it("stops times that the hub would refuse", async () => {
    const { user } = await start("Correct the past");
    await user.type(text(), "It had failed.");
    // The bounds are 2 December 05:30 and 1 January 15:30 in this zone.
    const early = `The start can't be before ${formatWhen(handoffDetail.earliest, "en")}.`.replace(/\s/g, " ");
    for (const [start, end, problem] of [
      ["2026-12-02T05:29", "", early],
      ["2026-12-02T05:30", "", ""],
      ["2027-01-01T15:31", "", "A time in the future isn't possible."],
      ["12027-01-01T00:00", "", "A time in the future isn't possible."],
      ["2026-12-30T08:00", "2027-01-01T15:31", "A time in the future isn't possible."],
      ["2026-12-30T08:00", "2027-01-01T15:30", ""],
      ["2026-12-30T08:00", "2026-12-30T08:00", "The end has to be after the start."],
      ["2026-12-30T08:00", "2026-12-30T07:00", "The end has to be after the start."],
    ] as const) {
      set(from(), start);
      set(until(), end);
      const note = document.getElementById("iris-handoff-interval-note")!;
      expect(note.textContent!.replace(/\s/g, " "), `${start} ${end}`).toBe(problem);
      if (problem === "") expect(button("Review")).toBeEnabled();
      else expect(button("Review")).toBeDisabled();
    }
  });

  it("takes a time that has passed since the handoff was read", async () => {
    const { user } = await start("Correct the past");
    vi.setSystemTime(new Date("2027-01-01T11:00:00.000Z"));
    await user.type(text(), "It had failed.");
    set(from(), "2027-01-01T16:31");
    expect(button("Review")).toBeDisabled();
    set(from(), "2027-01-01T16:00");
    await user.click(button("Review"));
    await user.click(button("Save"));
    await waitFor(() => expect(asked.correct).toEqual([expect.objectContaining({ valid_from: "2027-01-01T10:30:00.000Z" })]));
  });

  it.each([
    [{ earliest: "2026-12-31T00:00:00.000Z" }, `The start can't be before ${formatWhen("2026-12-31T00:00:00.000Z", "en")}.`],
    [{}, "Iris did not accept this change. Check what you entered."],
  ])("says from when it would fit when it would expire itself (%j)", async (details, message) => {
    hub.correct = () => refusal(410, "history_expired", details);
    const { user } = await start("Correct the past");
    await user.type(text(), "It had failed.");
    set(from(), "2026-12-30T08:00");
    await user.click(button("Review"));
    await user.click(button("Save"));
    const expected = "earliest" in details ? `The start can't be before ${formatWhen("2026-12-31T00:00:00.000Z", "en")}.` : message;
    expect(await screen.findByRole("alert")).toHaveTextContent(expected.replace(/\s/g, " "));
    await user.click(button("Back"));
    expect(text()).toHaveValue("It had failed.");
    expect(from()).toHaveValue("2026-12-30T08:00");
  });
});

describe("a withdrawal", () => {
  it("counts from now on unless the person says otherwise", async () => {
    const { user } = await start("Withdraw");
    expect(screen.getByText(/its task name stays taken/)).toBeVisible();
    expect(screen.getByRole("radio", { name: "From now on" })).toBeChecked();
    expect(screen.queryByLabelText("From")).toBeNull();
    await user.click(button("Review"));
    expect(fact(check(), "Task")!.innerHTML).toBe("<bdi>issue-42</bdi>");
    expect(fact(check(), "Time")).toHaveTextContent("From now on");
    await user.click(button("Save"));
    await screen.findByText("Saved as version 8.");
    expect(asked.withdraw).toEqual([head]);
  });

  it("can be for a time in the past, or not after all", async () => {
    const { user } = await start("Withdraw");
    await user.click(screen.getByRole("radio", { name: "For a time in the past" }));
    expect(button("Review")).toBeDisabled();
    await user.click(screen.getByRole("radio", { name: "From now on" }));
    expect(button("Review")).toBeEnabled();
    await user.click(screen.getByRole("radio", { name: "For a time in the past" }));
    set(from(), "2026-12-30T08:00");
    await user.click(button("Review"));
    await user.click(button("Save"));
    await screen.findByText("Saved as version 8.");
    expect(asked.withdraw).toEqual([{ ...head, valid_from: "2026-12-30T02:30:00.000Z" }]);
  });

  it("is checked again after a conflict", async () => {
    hub.withdraw = () => refusal(409, "conflict", { note_id: "nt_42", head_sequence: 8 });
    const { user } = await start("Withdraw");
    await user.click(button("Review"));
    hub.read = () => ({ ...handoffDetail, head_sequence: 8 });
    await user.click(button("Save"));
    expect(await screen.findByText(newer)).toBeVisible();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    expect(asked.withdraw).toHaveLength(1);
  });
});

describe.each(losses)("a change refused with %s", (code, status, details, message) => {
  const lose = () => {
    hub.read = () => refusal(status, code, details);
    return refusal(status, code, details);
  };
  const expectGone = async () => {
    await waitFor(() => expect(screen.queryByRole("region", { name: "History" })).toBeNull());
    expect(screen.queryByText("The parser tests passed.")).toBeNull();
    expect(screen.queryByText("issue-42")).toBeNull();
    expect(screen.queryByRole("form")).toBeNull();
    expect(screen.queryByRole("group")).toBeNull();
    expect(screen.getByRole("alert")).toHaveTextContent(message);
  };

  it("takes the handoff away after a correction", async () => {
    hub.correct = lose;
    const { user } = await start("Correct the past");
    await user.type(text(), "It had failed.");
    set(from(), "2026-12-30T08:00");
    await user.click(button("Review"));
    await user.click(button("Save"));
    await expectGone();
  });

  it("takes the handoff away after a withdrawal", async () => {
    hub.withdraw = lose;
    const { user } = await start("Withdraw");
    await user.click(button("Review"));
    await user.click(button("Save"));
    await expectGone();
  });

  it("takes the handoff away also when the read after it fails in a way that will pass", async () => {
    hub.withdraw = () => {
      hub.read = () => refusal(503, "temporarily_unavailable");
      return refusal(status, code, details);
    };
    const { user } = await start("Withdraw");
    await user.click(button("Review"));
    await user.click(button("Save"));
    await waitFor(() => expect(screen.queryByRole("region", { name: "History" })).toBeNull());
    expect(screen.queryByText("The parser tests passed.")).toBeNull();
    expect(screen.queryByText("issue-42")).toBeNull();
    expect(screen.queryByRole("form")).toBeNull();
    expect(screen.getByRole("alert")).toHaveTextContent(unavailable);
  });

  it("takes the handoff away after the preview of a deletion", async () => {
    hub["delete/preview"] = lose;
    await start("Delete");
    await expectGone();
  });

  it("takes the handoff away after a deletion", async () => {
    hub.delete = lose;
    const { user } = await start("Delete");
    await user.click(await screen.findByRole("button", { name: "Delete for good" }));
    await expectGone();
  });
});

describe("the deletion of a handoff", () => {
  it("names the task, sends what the preview said, and goes back to the list", async () => {
    const answer = held();
    hub.delete = async () => { await answer.waiting; return { stream: "st_1", creation_generation: "gen_2" }; };
    const hostile = "<b>x</b>";
    hub.read = () => ({ ...handoffDetail, untrusted_data: { ...handoffDetail.untrusted_data, task: hostile } });
    const { container, onNavigate, user } = await start("Delete");
    expect(await screen.findByText("Delete this handoff and its whole history? This can't be undone. The task name becomes free again. Backups of the hub can still hold a copy.")).toBeVisible();
    expect(fact(group("Delete"), "Task")!.firstElementChild!.tagName).toBe("BDI");
    expect(fact(group("Delete"), "Task")).toHaveTextContent(hostile);
    expect(container.querySelector("b")).toBeNull();
    expect(button("Cancel")).toHaveFocus();
    expect(asked["delete/preview"]).toEqual([{ repository_id: "rp_iris", note_id: "nt_42" }]);

    await user.click(button("Delete for good"));
    expect(button("Delete for good")).toBeDisabled();
    answer.release();
    await waitFor(() => expect(onNavigate).toHaveBeenLastCalledWith({ repositoryId: "rp_iris" }));
    expect(screen.getByRole("heading", { name: "iris" })).toHaveFocus();
    expect(asked.delete).toEqual([head]);
  });

  it("does nothing after Cancel, and gives the focus back", async () => {
    hub.delete = () => HttpResponse.error();
    const { user } = await start("Delete");
    await user.click(await screen.findByRole("button", { name: "Delete for good" }));
    expect(await screen.findByText(unsure)).toBeVisible();
    await user.click(button("Cancel"));
    expect(screen.queryByRole("alert")).toBeNull();
    expect(button("Delete")).toHaveFocus();
    expect(asked.delete).toHaveLength(1);
  });

  it.each([{ head_sequence: 8 }, { stream: "st_2" }])("first shows a version that the person hasn't seen (%j)", async (change) => {
    hub["delete/preview"] = () => ({ stream: "st_1", creation_generation: "gen_1", note_id: "nt_42", head_sequence: 7, ...change });
    hub.read = () => asked.read.length === 1 ? handoffDetail
      : { ...handoffDetail, ...change, untrusted_data: { ...handoffDetail.untrusted_data, text: "Somebody else's text." } };
    const { user } = await start("Delete");
    expect(await screen.findByText(newer)).toBeVisible();
    expect(one().getByText("Somebody else's text.")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Delete for good" })).toBeNull();
    expect(asked.delete).toEqual([]);

    // The person has read it now, so the notice doesn't come back after the question.
    await user.click(button("Delete"));
    await user.click(await screen.findByRole("button", { name: "Cancel" }));
    expect(screen.queryByText(newer)).toBeNull();
    await user.click(button("Delete"));
    await user.click(await screen.findByRole("button", { name: "Delete for good" }));
    await waitFor(() => expect(asked.delete).toEqual([{ ...head, stream: "st_1", expected_head: 7, ...("stream" in change ? change : { expected_head: 8 }) }]));
  });

  it("asks again when somebody saved after the preview", async () => {
    hub.delete = () => refusal(409, "conflict", { note_id: "nt_42", head_sequence: 8 });
    const { user } = await start("Delete");
    await screen.findByRole("button", { name: "Delete for good" });
    hub.read = () => ({ ...handoffDetail, head_sequence: 8, untrusted_data: { ...handoffDetail.untrusted_data, text: "Somebody else's text." } });
    await user.click(button("Delete for good"));
    expect(await screen.findByText(newer)).toBeVisible();
    expect(one().getByText("Somebody else's text.")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Delete for good" })).toBeNull();
    expect(asked.delete).toHaveLength(1);
  });

  it("says that there is a newer version only once the page shows it", async () => {
    const { user } = openOne();
    await screen.findByRole("button", { name: "Delete" });
    hub.read = () => ({ ...handoffDetail, head_sequence: 8, untrusted_data: { ...handoffDetail.untrusted_data, text: "Version eight." } });
    await user.click(button("Refresh"));
    await screen.findByText("Version eight.");
    hub["delete/preview"] = () => ({ stream: "st_1", creation_generation: "gen_1", note_id: "nt_42", head_sequence: 9 });
    hub.read = () => refusal(503, "temporarily_unavailable");
    await user.click(button("Delete"));
    await one().findByRole("button", { name: "Try again" });
    expect(one().getAllByRole("alert")).toHaveLength(1);
    expect(one().getByRole("alert")).toHaveTextContent(unavailable);
    expect(one().getByText("Version eight.")).toBeVisible();
    hub.read = () => ({ ...handoffDetail, head_sequence: 9 });
    await user.click(one().getByRole("button", { name: "Try again" }));
    expect(await screen.findByText(newer)).toBeVisible();
  });

  it("lets nothing take its answer away while it runs", async () => {
    hub.read = () => asked.read.length === 1 ? handoffDetail : refusal(503, "temporarily_unavailable");
    const answer = held();
    hub.delete = async () => { await answer.waiting; return HttpResponse.error(); };
    const { user } = openOne();
    await screen.findByRole("button", { name: "Delete" });
    await user.click(button("Refresh"));
    await one().findByRole("button", { name: "Try again" });
    await user.click(button("Delete"));
    await user.click(await screen.findByRole("button", { name: "Delete for good" }));
    const others = ["Update", "Correct the past", "Withdraw", "Refresh", "Try again"];
    for (const name of others) expect(one().getByRole("button", { name }), name).toBeDisabled();
    await user.click(button("Update"));
    expect(screen.queryByRole("form")).toBeNull();
    answer.release();
    expect(await screen.findByText(unsure)).toBeVisible();
    await waitFor(() => { for (const name of others) expect(one().getByRole("button", { name }), name).toBeEnabled(); });
  });

  it("asks for a new preview after a restore of the hub", async () => {
    hub.delete = () => refusal(409, "stale_stream");
    const { user } = await start("Delete");
    await user.click(await screen.findByRole("button", { name: "Delete for good" }));
    expect(await screen.findByText("The hub was restored from a backup, so nothing was changed. Press Refresh above and check again before you go on.")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Delete for good" })).toBeNull();
    expect(button("Delete")).toHaveFocus();
    await user.click(button("Delete"));
    await screen.findByRole("button", { name: "Delete for good" });
    expect(asked["delete/preview"]).toHaveLength(2);
    expect(asked.delete).toHaveLength(1);
  });

  it("says that it can't save when the hub pauses", async () => {
    hub.delete = () => refusal(503, "temporarily_unavailable");
    const { user } = await start("Delete");
    await user.click(await screen.findByRole("button", { name: "Delete for good" }));
    expect(await screen.findByText("Iris can't make changes at the moment. Nothing was changed. Try again in a minute.")).toBeVisible();
  });

  it("says why there is no preview", async () => {
    hub["delete/preview"] = () => refusal(404, "not_found");
    await start("Delete");
    expect(await screen.findByText("Iris doesn't know this handoff, or you may not read its repository.")).toBeVisible();
    expect(button("Delete")).toBeEnabled();
  });
});

describe("sharing", () => {
  const sharing = () => within(screen.getByRole("form", { name: "Sharing" }));
  const choice = (name: string) => sharing().getByRole("radio", { name });

  it("shows the hub's value, and sends another one once", async () => {
    const { user } = open();
    await screen.findByRole("button", { name: "issue-42" });
    expect(choice("Read and update")).toBeChecked();
    expect(button("Save sharing")).toBeDisabled();
    expect(screen.queryByText(/Sharing was turned off/)).toBeNull();
    await user.click(choice("Read only"));
    hub.list = () => ({ ...handoffsPage, sharing: "read" });
    await user.click(button("Save sharing"));
    expect(await screen.findByText("Sharing is saved.")).toBeVisible();
    await waitFor(() => expect(asked.list).toHaveLength(2));
    await waitFor(() => expect(list().getByText("The handoffs are loaded.")).toBeVisible());
    expect(choice("Read only")).toBeChecked();
    expect(button("Save sharing")).toBeDisabled();
    expect(asked.sharing).toEqual([{ repository_id: "rp_iris", stream: "st_1", sharing: "read" }]);
    await user.click(choice("Nothing"));
    expect(screen.queryByText("Sharing is saved.")).toBeNull();
  });

  it("asks for a review when Iris turned it off, and lets the operator confirm that nothing is shared", async () => {
    hub.list = () => ({ ...handoffsPage, sharing: "off", sharing_review: true });
    const { user } = open();
    expect(await screen.findByText("Sharing was turned off after a merge, a restore or a start of an older version of Iris. Check who has access to this repository, then choose again.")).toBeVisible();
    expect(choice("Nothing")).toBeChecked();
    hub.list = () => ({ ...handoffsPage, sharing: "off" });
    await user.click(button("Save sharing"));
    await waitFor(() => expect(screen.queryByText(/Sharing was turned off/)).toBeNull());
    expect(asked.sharing).toEqual([{ repository_id: "rp_iris", stream: "st_1", sharing: "off" }]);
  });

  it("keeps the choice after a refusal", async () => {
    hub.sharing = () => refusal(409, "stale_stream");
    const { user } = open();
    await screen.findByRole("button", { name: "issue-42" });
    await user.click(choice("Nothing"));
    await user.click(button("Save sharing"));
    expect(await screen.findByText("The hub was restored from a backup, so nothing was changed. Press Refresh above and check again before you go on.")).toBeVisible();
    expect(choice("Nothing")).toBeChecked();
    expect(asked.sharing).toHaveLength(1);
    expect(asked.list).toHaveLength(1);
  });

  it("can't be saved while the list is read, and then shows the hub's value again", async () => {
    const { user } = open();
    await screen.findByRole("button", { name: "issue-42" });
    await user.click(choice("Nothing"));
    expect(button("Save sharing")).toBeEnabled();
    const answer = held();
    hub.list = async () => { await answer.waiting; return { ...handoffsPage, sharing: "read" }; };
    await user.click(button("Refresh"));
    expect(button("Save sharing")).toBeDisabled();
    answer.release();
    await waitFor(() => expect(choice("Read only")).toBeChecked());
    expect(button("Save sharing")).toBeDisabled();
  });
});

describe("the end of sharing beside a list that the hub doesn't show", () => {
  const paused = () => refusal(503, "temporarily_unavailable");
  const stopped = "Sharing is turned off.";

  it("sends the stream that the preview of a deletion names, once, and then says so", async () => {
    hub.list = paused;
    hub["purge/preview"] = () => ({ stream: "st_9", creation_generation: "gen_4", count: 3 });
    const answer = held();
    hub.sharing = async () => { await answer.waiting; return {}; };
    const { user } = open();
    expect(await screen.findByText("You can still turn sharing off. Agents and assistants can't read or update the handoffs of this repository then.")).toBeVisible();
    expect(screen.queryByRole("form", { name: "Sharing" })).toBeNull();
    await user.click(button("Turn sharing off"));
    await waitFor(() => expect(asked.sharing).toEqual([{ repository_id: "rp_iris", stream: "st_9", sharing: "off" }]));
    expect(button("Turn sharing off")).toBeDisabled();
    expect(screen.queryByText(stopped)).toBeNull();
    answer.release();
    expect(await screen.findByText(stopped)).toBeVisible();
    expect(asked["purge/preview"]).toEqual([{ repository_id: "rp_iris" }]);
    expect(asked.purge).toHaveLength(0);
  });

  it("is there beside a list that was read before the hub stopped showing it, for an operator only", async () => {
    const { user } = open();
    await screen.findByRole("button", { name: "issue-42" });
    expect(screen.queryByRole("button", { name: "Turn sharing off" })).toBeNull();
    hub.list = paused;
    await user.click(button("Refresh"));
    await screen.findByRole("button", { name: "Turn sharing off" });
    // What was read stays, and its form can't be saved.
    expect(button("issue-42")).toBeVisible();
    expect(button("Save sharing")).toBeDisabled();

    hub.list = () => ({ ...handoffsPage, can_manage: false });
    await user.click(button("Refresh"));
    await waitFor(() => expect(screen.queryByRole("form", { name: "Sharing" })).toBeNull());
    hub.list = paused;
    await user.click(button("Refresh"));
    await screen.findByRole("alert");
    expect(screen.queryByRole("button", { name: "Turn sharing off" })).toBeNull();
  });

  it.each([
    ["the preview", "purge/preview"],
    ["the change", "sharing"],
  ] as const)("says what is wrong when %s is refused, and sends nothing again by itself", async (_what, route) => {
    hub.list = paused;
    hub[route] = () => refusal(403, "forbidden");
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Turn sharing off" }));
    expect(await screen.findByText("You may read these handoffs but not change them.")).toBeVisible();
    expect(screen.queryByText(stopped)).toBeNull();
    expect(asked["purge/preview"]).toHaveLength(1);
    expect(asked.sharing).toHaveLength(route === "sharing" ? 1 : 0);

    // A second attempt takes the old refusal away first.
    hub[route] = route === "sharing" ? () => ({}) : () => ({ stream: "st_1", creation_generation: "gen_1", count: 3 });
    await user.click(button("Turn sharing off"));
    expect(await screen.findByText(stopped)).toBeVisible();
    expect(screen.queryByText("You may read these handoffs but not change them.")).toBeNull();
  });

  it("goes with the list when the hub no longer knows the repository", async () => {
    hub.list = paused;
    hub.sharing = () => {
      hub.list = () => refusal(404, "not_found");
      return refusal(404, "not_found");
    };
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Turn sharing off" }));
    await waitFor(() => expect(screen.queryByRole("button", { name: "Turn sharing off" })).toBeNull());
    expect(screen.getByRole("alert")).toHaveTextContent("Iris doesn't know this repository, or you may not read it.");
    expect(screen.queryByRole("button", { name: "Delete all" })).toBeNull();
  });
});

describe("the list", () => {
  const loss = [404, "not_found"] as const;
  const expectGone = async () => {
    await waitFor(() => expect(screen.queryByRole("button", { name: "issue-42" })).toBeNull());
    expect(screen.queryByRole("form", { name: "Sharing" })).toBeNull();
    expect(screen.queryByRole("group")).toBeNull();
    expect(screen.getByRole("alert")).toHaveTextContent("Iris doesn't know this repository, or you may not read it.");
    expect(button("Try again")).toBeVisible();
  };
  const lose = () => {
    hub.list = () => refusal(...loss);
    return refusal(...loss);
  };

  it("goes when a change of the sharing finds no repository, and leaves a form its draft", async () => {
    hub.sharing = lose;
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "New handoff" }));
    await user.click(text());
    await user.paste("My draft.");
    await user.click(screen.getByRole("radio", { name: "Nothing" }));
    await user.click(button("Save sharing"));
    await expectGone();
    expect(text()).toHaveValue("My draft.");
  });

  it("goes also when the read after such a refusal fails in a way that will pass", async () => {
    hub.sharing = () => {
      hub.list = () => refusal(503, "temporarily_unavailable");
      return refusal(...loss);
    };
    const { user } = open();
    await user.click(await screen.findByRole("radio", { name: "Nothing" }));
    await user.click(button("Save sharing"));
    await waitFor(() => expect(screen.queryByRole("button", { name: "issue-42" })).toBeNull());
    expect(screen.getByRole("alert")).toHaveTextContent(unavailable);
    // An ordinary refresh that fails in the same way keeps what is shown.
    hub.list = () => handoffsPage;
    await user.click(button("Try again"));
    await screen.findByRole("button", { name: "issue-42" });
    hub.list = () => refusal(503, "temporarily_unavailable");
    await user.click(button("Refresh"));
    expect(await screen.findByRole("alert")).toHaveTextContent(unavailable);
    expect(button("issue-42")).toBeVisible();
  });

  it("goes when the preview of a deletion finds no repository", async () => {
    hub["purge/preview"] = lose;
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Delete all" }));
    await expectGone();
  });

  it("goes when the deletion finds no repository", async () => {
    hub.purge = lose;
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Delete all" }));
    await user.click(await screen.findByRole("button", { name: "Delete all for good" }));
    await expectGone();
  });
});

describe("the deletion of all handoffs", () => {
  const question = "Delete all handoffs of this repository with their history? This can't be undone. Backups of the hub can still hold a copy. Number of handoffs: 3.";

  it("names the repository and the count, and then says that Iris is deleting", async () => {
    const hostile = "<i>iris</i>";
    const { container, user } = open(undefined, { repositories: [{ id: "rp_iris", name: hostile }] });
    await user.click(await screen.findByRole("button", { name: "Delete all" }));
    expect(await screen.findByText(question)).toBeVisible();
    expect(fact(group("Delete all"), "Repository")!.firstElementChild!.tagName).toBe("BDI");
    expect(fact(group("Delete all"), "Repository")).toHaveTextContent(hostile);
    expect(container.querySelector("i")).toBeNull();
    hub.list = () => refusal(409, "scope_closed", { reason: "purge" });
    await user.click(button("Delete all for good"));
    expect(await screen.findByText("Iris is deleting these handoffs. Try again in a minute.")).toBeVisible();
    expect(screen.queryByRole("button", { name: "issue-42" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Delete all" })).toBeNull();
    expect(asked["purge/preview"]).toEqual([{ repository_id: "rp_iris" }]);
    expect(asked.purge).toEqual([{ repository_id: "rp_iris", stream: "st_1", creation_generation: "gen_1" }]);
  });

  it("asks again when the handoffs changed after the preview", async () => {
    hub.purge = () => refusal(409, "stale_generation");
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Delete all" }));
    await user.click(await screen.findByRole("button", { name: "Delete all for good" }));
    expect(await screen.findByText("The handoffs of this repository changed. Check the number again before you delete them.")).toBeVisible();
    expect(screen.queryByText(question)).toBeNull();
    expect(asked.purge).toHaveLength(1);

    // A new question has the new number, so the notice doesn't come back after it.
    await user.click(button("Delete all"));
    await user.click(await screen.findByRole("button", { name: "Cancel" }));
    expect(screen.queryByText(/The handoffs of this repository changed/)).toBeNull();
  });

  // An isolated repository is shared with nobody already, so only the deletion is offered there.
  it.each([
    [409, "scope_closed", { reason: "isolated" }, true, true, false],
    [409, "scope_closed", { reason: "recovery_pending" }, true, true, true],
    [503, "temporarily_unavailable", {}, true, true, true],
    [409, "scope_closed", { reason: "isolated" }, false, false, false],
    [503, "temporarily_unavailable", {}, false, false, false],
    [409, "scope_closed", { reason: "purge" }, true, false, false],
    [404, "not_found", {}, true, false, false],
  ])("is offered beside a refused list only where the hub allows it (%i %s %j, operator: %s)", async (status, code, details, isOperator, offered, sharing) => {
    hub.list = () => refusal(status, code, details);
    open(undefined, { isOperator });
    await screen.findByRole("alert");
    expect(screen.queryByRole("button", { name: "Delete all" }) !== null).toBe(offered);
    expect(screen.queryByRole("button", { name: "Turn sharing off" }) !== null).toBe(sharing);
  });

  it("keeps its question while a refused list is read again, also when another read replaces that one", async () => {
    const isolated = () => refusal(409, "scope_closed", { reason: "isolated" });
    hub.list = isolated;
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Delete all" }));
    await screen.findByText(question);
    const answer = held();
    hub.list = async () => { await answer.waiting; return isolated(); };
    await user.click(button("Try again"));
    await waitFor(() => expect(asked.list).toHaveLength(2));
    expect(screen.getByText(question)).toBeVisible();
    await user.click(button("Refresh"));
    await waitFor(() => expect(asked.list).toHaveLength(3));
    // Time for the replaced read to fail, which must change nothing.
    await act(() => new Promise((resolve) => { setTimeout(resolve, 20); }));
    expect(screen.getByText(question)).toBeVisible();
    expect(said(list())).toHaveTextContent("Loading handoffs…");
    answer.release();
    await screen.findByRole("button", { name: "Try again" });
    expect(screen.getByText(question)).toBeVisible();
  });

  it("lets nothing take its answer away while it runs", async () => {
    hub.list = () => refusal(503, "temporarily_unavailable");
    const answer = held();
    hub.purge = async () => { await answer.waiting; return HttpResponse.error(); };
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Delete all" }));
    await user.click(await screen.findByRole("button", { name: "Delete all for good" }));
    expect(button("Refresh")).toBeDisabled();
    expect(button("Try again")).toBeDisabled();
    answer.release();
    expect(await screen.findByText(unsure)).toBeVisible();
    await waitFor(() => expect(button("Refresh")).toBeEnabled());
    expect(button("Try again")).toBeEnabled();
    expect(asked.list).toHaveLength(1);
  });

  it("asks for a new preview after a restore of the hub, and sends what that one said", async () => {
    hub.purge = ({ stream }) => stream === "st_1" ? refusal(409, "stale_stream") : { stream };
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Delete all" }));
    await user.click(await screen.findByRole("button", { name: "Delete all for good" }));
    expect(await screen.findByText("The hub was restored from a backup, so nothing was changed. Press Refresh above and check again before you go on.")).toBeVisible();
    expect(screen.queryByText(question)).toBeNull();
    hub["purge/preview"] = () => ({ stream: "st_2", creation_generation: "gen_5", count: 3 });
    await user.click(button("Delete all"));
    await user.click(await screen.findByRole("button", { name: "Delete all for good" }));
    await waitFor(() => expect(asked.purge).toHaveLength(2));
    expect(asked.purge[1]).toEqual({ repository_id: "rp_iris", stream: "st_2", creation_generation: "gen_5" });
  });

  it("says why it is refused where handoffs are turned off", async () => {
    hub["purge/preview"] = () => refusal(404, "not_found");
    const { user } = open(undefined, { served: false });
    await user.click(button("Delete all"));
    expect(await screen.findByText("Iris doesn't know this repository, or you may not read it.")).toBeVisible();
    expect(button("Delete all")).toBeEnabled();
    expect(asked.list).toEqual([]);
  });

  it("is the only tool where handoffs are turned off", async () => {
    const { user } = open({ repositoryId: "rp_iris", noteId: "nt_42" }, { served: false });
    expect(screen.getByText("Handoffs are turned off on this hub. You can still delete all handoffs of a repository.")).toBeVisible();
    await user.click(button("Delete all"));
    await user.click(await screen.findByRole("button", { name: "Delete all for good" }));
    expect(await screen.findByText("Iris is deleting these handoffs.")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Delete all" })).toBeNull();
    expect(screen.getByRole("heading", { name: "iris" })).toHaveFocus();
    await user.selectOptions(screen.getByRole("combobox"), "Choose a repository");
    expect(screen.queryByText("Choose a repository to see its handoffs.")).toBeNull();
    expect([asked.list, asked.read, asked.history]).toEqual([[], [], []]);
  });
});
