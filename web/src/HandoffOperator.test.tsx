import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { HttpResponse } from "msw";
import { afterEach, beforeEach, describe, expect, it } from "vitest";

import { formatWhen } from "./i18n";
import { asked, fact, held, hub, installHub, list, one, open, openOne, refusal } from "./test/handoffHub";
import { handoffDetail, handoffsPage } from "./test/server";

const button = (name: string) => screen.getByRole("button", { name });
const text = () => screen.getByRole("textbox", { name: "Text" });
const from = () => screen.getByLabelText("From");
const until = () => screen.getByLabelText("Until (optional)");
const check = () => within(screen.getByRole("region", { name: "Check before you save" }));
const set = (input: HTMLElement, value: string) => fireEvent.change(input, { target: { value } });
const group = (name: string) => within(screen.getByRole("group", { name }));
const unsure = "Iris did not confirm this change. It may have been made. Check before you try again.";
const head = { repository_id: "rp_iris", stream: "st_1", note_id: "nt_42", expected_head: 7 };
const zone = process.env.TZ;

beforeEach(() => {
  installHub();
  // No summer time, and an offset with minutes: a time sent without conversion would show.
  process.env.TZ = "Asia/Kolkata";
});
afterEach(() => {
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
    expect(await screen.findByText("Somebody saved a newer version. It is shown above. Read it before you go on.")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    expect(asked.withdraw).toHaveLength(1);
  });
});

describe("the deletion of a handoff", () => {
  it("names the task, sends what the preview said, and goes back to the list", async () => {
    const answer = held();
    hub.delete = async () => { await answer.waiting; return { stream: "st_1", creation_generation: "gen_2" }; };
    const hostile = "<b>x</b>";
    hub.read = () => ({ ...handoffDetail, untrusted_data: { ...handoffDetail.untrusted_data, task: hostile } });
    const { container, onNavigate, user } = await start("Delete");
    expect(await screen.findByText("Delete this handoff and its whole history? This can't be undone. The task name becomes free again.")).toBeVisible();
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
    expect(screen.queryByText(unsure)).toBeNull();
    expect(button("Delete")).toHaveFocus();
    expect(asked.delete).toHaveLength(1);
  });

  it.each([{ head_sequence: 8 }, { stream: "st_2" }])("first shows a version that the person hasn't seen (%j)", async (change) => {
    hub["delete/preview"] = () => ({ stream: "st_1", creation_generation: "gen_1", note_id: "nt_42", head_sequence: 7, ...change });
    const { user } = await start("Delete");
    expect(await screen.findByText("Somebody saved a newer version. It is shown above. Read it before you go on.")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Delete for good" })).toBeNull();
    await waitFor(() => expect(asked.read).toHaveLength(2));
    hub.read = () => ({ ...handoffDetail, ...change });
    await user.click(button("Refresh"));
    await waitFor(() => expect(asked.read).toHaveLength(3));
    await waitFor(() => expect(one().getByText("The handoff is loaded.")).toBeVisible());
    await user.click(button("Delete"));
    await user.click(await screen.findByRole("button", { name: "Delete for good" }));
    await waitFor(() => expect(asked.delete).toEqual([{ ...head, stream: "st_1", expected_head: 7, ...("stream" in change ? change : { expected_head: 8 }) }]));
  });

  it("asks again when somebody saved after the preview", async () => {
    hub.delete = () => refusal(409, "conflict", { note_id: "nt_42", head_sequence: 8 });
    const { user } = await start("Delete");
    await user.click(await screen.findByRole("button", { name: "Delete for good" }));
    expect(await screen.findByText(/Somebody saved a newer version/)).toBeVisible();
    expect(screen.queryByRole("button", { name: "Delete for good" })).toBeNull();
    expect(asked.delete).toHaveLength(1);
  });

  it("says why there is no preview", async () => {
    hub["delete/preview"] = () => refusal(404, "not_found");
    await start("Delete");
    expect(await screen.findByText("This handoff doesn't exist any more.")).toBeVisible();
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
    expect(await screen.findByText("The hub was restored from a backup. Load the page again before you save.")).toBeVisible();
    expect(choice("Nothing")).toBeChecked();
    expect(asked.sharing).toHaveLength(1);
  });
});

describe("the deletion of all handoffs", () => {
  const question = "Delete all handoffs of this repository with their history? This can't be undone. Number of handoffs: 3.";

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
    expect(await screen.findByText("Iris is deleting these handoffs. This page opens again when it has finished.")).toBeVisible();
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
  });

  it.each([
    [409, "scope_closed", { reason: "isolated" }, true, true],
    [503, "temporarily_unavailable", {}, true, true],
    [409, "scope_closed", { reason: "isolated" }, false, false],
    [409, "scope_closed", { reason: "retirement" }, true, false],
    [404, "not_found", {}, true, false],
  ])("is offered beside a refused list only where the hub allows it (%i %s %j, operator: %s)", async (status, code, details, isOperator, offered) => {
    hub.list = () => refusal(status, code, details);
    open(undefined, { isOperator });
    await screen.findByRole("alert");
    expect(screen.queryByRole("button", { name: "Delete all" }) !== null).toBe(offered);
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
