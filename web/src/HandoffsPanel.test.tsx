import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { useState } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { Repository } from "./api";
import type { HandoffTarget } from "./consoleRoute";
import { HandoffsPanel } from "./HandoffsPanel";
import { formatWhen, formatWhenShort } from "./i18n";
import type { Handoff, HandoffHistoryPage, HandoffHistoryVersion, HandoffItem, HandoffsPage } from "./notesApi";
import { handoffDetail, handoffHistory, handoffsPage, server } from "./test/server";

const repositories: Repository[] = [
  { id: "rp_iris", name: "iris" },
  { id: "rp_other", name: "other" },
  { id: "rp_outside", name: "", kind: "outside", host: "laptop" },
];
const item = handoffsPage.handoffs[0]!;
const version = item.version!;
const named = (task: string, change: Partial<HandoffItem> = {}): HandoffItem => ({
  ...item, note_id: `nt_${task}`, ...change, untrusted_data: { ...item.untrusted_data, ...change.untrusted_data, task },
});

type Body = { repository_id: string; note_id?: string; before?: string };
type Answer = (body: Body) => unknown;
// What the hub answers, and every request that it got.
let hub: { list: Answer; read: Answer; history: Answer };
let asked: { list: Body[]; read: Body[]; history: Body[] };

function refusal(status: number, code: string, details: unknown = {}) {
  return HttpResponse.json({ error: { code, message: "refused", details } }, { status });
}

beforeEach(() => {
  hub = { list: () => handoffsPage, read: () => handoffDetail, history: () => handoffHistory };
  asked = { list: [], read: [], history: [] };
  server.use(...(["list", "read", "history"] as const).map((route) => http.post(`*/v1/ui/handoffs/${route}`, async ({ request }) => {
    const body = await request.json() as Body;
    asked[route].push(body);
    const answer = await hub[route](body);
    return answer instanceof Response ? answer : HttpResponse.json(answer as HandoffsPage | Handoff | HandoffHistoryPage);
  })));
});

function Page({ first, onNavigate }: { first: HandoffTarget; onNavigate: (target: HandoffTarget) => void }) {
  const [target, setTarget] = useState(first);
  return <HandoffsPanel repositories={repositories} target={target} onNavigate={(next) => { onNavigate(next); setTarget(next); }} />;
}

function open(first: HandoffTarget = { repositoryId: "rp_iris" }) {
  const onNavigate = vi.fn<(target: HandoffTarget) => void>();
  return { onNavigate, user: userEvent.setup(), ...render(<Page first={first} onNavigate={onNavigate} />) };
}

const openOne = () => open({ repositoryId: "rp_iris", noteId: "nt_42" });
const list = () => within(screen.getByRole("region", { name: "List of handoffs" }));
const one = () => within(screen.getByRole("region", { name: "Handoff" }));
const history = () => within(screen.getByRole("region", { name: "History" }));
const fact = (scope: ReturnType<typeof within>, name: string) => scope.getByText(name, { selector: "dt" }).nextElementSibling;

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
    expect(await screen.findByRole("alert")).toHaveTextContent("Iris can't find this.");
  });

  it("shows the handoffs of the new one only, after a change", async () => {
    hub.list = ({ repository_id }) => repository_id === "rp_other" ? { ...handoffsPage, handoffs: [named("other-task")] } : handoffsPage;
    const { user } = open();
    await screen.findByRole("button", { name: "issue-42" });
    await user.selectOptions(screen.getByRole("combobox"), "other");
    expect(screen.queryByRole("button", { name: "issue-42" })).toBeNull();
    expect(await screen.findByRole("button", { name: "other-task" })).toBeVisible();
  });
});

describe("the list of handoffs", () => {
  it("shows the task, state, author, time, version and size of each", async () => {
    hub.list = () => ({ ...handoffsPage, handoffs: [
      item,
      named("person", { state: "withdrawn", bytes: 0, version: { ...version, sequence: 3, author: { kind: "person", account_id: "ca_1" } }, untrusted_data: { task: "", author_name: "Anna" } }),
      named("assistant", { version: { ...version, author: { kind: "assistant", account_id: "ca_1" } }, untrusted_data: { task: "", author_name: "Anna", connector: "ChatGPT" } }),
      named("none", { state: "no_fact", bytes: 0, version: undefined }),
    ] });
    open();
    expect(screen.getByRole("status")).toHaveTextContent("Loading handoffs…");
    await screen.findByRole("button", { name: "issue-42" });
    expect(screen.queryByRole("status")).toBeNull();
    const rows = list().getAllByRole("listitem");
    const parts = (row: HTMLElement) => Array.from(row.querySelectorAll("p > *"), (part) => part.textContent);
    expect(parts(rows[0]!)).toEqual(["Applies now", "Agent · claude-host", "Version 7", "Bytes: 812"]);
    expect(parts(rows[1]!)).toEqual(["Withdrawn", "Person · Anna", "Version 3", "Bytes: 0"]);
    expect(parts(rows[2]!)).toEqual(["Applies now", "Assistant · Anna · ChatGPT", "Version 7", "Bytes: 812"]);
    expect(parts(rows[3]!)).toEqual(["Nothing applies now", "Bytes: 0"]);
    const time = rows[0]!.querySelector("time")!;
    expect(time).toHaveTextContent(formatWhenShort(version.recorded_at, "en").replace(/\s/g, " "));
    expect(time).toHaveAttribute("datetime", version.recorded_at);
    expect(time).toHaveAttribute("title", formatWhen(version.recorded_at, "en"));
    expect(rows[3]!.querySelector("time")).toBeNull();
  });

  it("shows a hostile name as isolated text", async () => {
    const hostile = "<img src=x onerror=alert(1)> [x](https://example.test)";
    hub.list = () => ({ ...handoffsPage, handoffs: [named("issue-42", { untrusted_data: { task: "", author_name: hostile } })] });
    const { container } = open();
    expect((await screen.findByText(hostile)).tagName).toBe("BDI");
    expect(screen.getByText("issue-42").tagName).toBe("BDI");
    expect(container.querySelector("img, a")).toBeNull();
  });

  it("adds a page with the hub's cursor, and starts over on a refresh", async () => {
    hub.list = ({ before }) => before === "cur/2" ? { ...handoffsPage, handoffs: [named("second")] } : { ...handoffsPage, handoffs: [named("first")], next: "cur/2" };
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Show more" }));
    expect(await screen.findByRole("button", { name: "second" })).toBeVisible();
    expect(screen.getByRole("button", { name: "first" })).toBeVisible();
    expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();

    await user.click(screen.getByRole("button", { name: "Refresh" }));
    expect(await screen.findByRole("button", { name: "Show more" })).toBeVisible();
    expect(screen.queryByRole("button", { name: "second" })).toBeNull();
    expect(asked.list).toEqual([{ repository_id: "rp_iris" }, { repository_id: "rp_iris", before: "cur/2" }, { repository_id: "rp_iris" }]);
  });

  it("keeps the pages it has when the next one fails, and asks for that one again", async () => {
    let broken = true;
    hub.list = ({ before }) => before === undefined ? { ...handoffsPage, next: "cur_2" } : broken ? refusal(503, "temporarily_unavailable") : { ...handoffsPage, handoffs: [named("second")] };
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Show more" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Iris can't show handoffs at the moment. Try again in a minute.");
    expect(screen.getByRole("button", { name: "issue-42" })).toBeVisible();
    broken = false;
    await user.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("button", { name: "second" })).toBeVisible();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(asked.list.map(({ before }) => before)).toEqual([undefined, "cur_2", "cur_2"]);
  });

  it("takes the handoffs off the screen when a refresh is refused", async () => {
    const { user } = open();
    await screen.findByRole("button", { name: "issue-42" });
    hub.list = () => refusal(403, "forbidden");
    await user.click(screen.getByRole("button", { name: "Refresh" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("You may not read the handoffs of this repository.");
    expect(screen.queryByRole("button", { name: "issue-42" })).toBeNull();
  });

  it("does not take a read that a refresh replaced for a failure", async () => {
    let answer = () => {};
    const held = new Promise<void>((resolve) => { answer = resolve; });
    hub.list = async () => { await held; return handoffsPage; };
    const { user } = open();
    await waitFor(() => expect(asked.list).toHaveLength(1));
    await user.click(screen.getByRole("button", { name: "Refresh" }));
    await waitFor(() => expect(asked.list).toHaveLength(2));
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.getByRole("status")).toHaveTextContent("Loading handoffs…");
    answer();
    expect(await screen.findByRole("button", { name: "issue-42" })).toBeVisible();
  });

  it("says that an empty list proves little", async () => {
    hub.list = () => ({ ...handoffsPage, handoffs: [] });
    open();
    expect(await screen.findByText("Nobody left a handoff here. Somebody may still have begun a task.")).toBeVisible();
    expect(list().queryByRole("list")).toBeNull();
  });
});

describe("a refusal", () => {
  it.each([
    ["notes_off", 403, {}, "Handoffs are turned off on this hub."],
    ["forbidden", 403, {}, "You may not read the handoffs of this repository."],
    ["not_found", 404, {}, "Iris can't find this. It may have been deleted, or you may not have access to it."],
    ["scope_closed", 409, { reason: "isolated" }, "The handoffs of this repository are closed until an operator has checked them."],
    ["scope_closed", 409, { reason: "purge" }, "The handoffs of this repository are being deleted."],
    ["scope_closed", 409, { reason: "retirement" }, "This repository is being retired, so its handoffs are closed."],
    ["temporarily_unavailable", 503, {}, "Iris can't show handoffs at the moment. Try again in a minute."],
    ["history_expired", 410, { earliest: "2026-12-02T00:00:00.000Z" }, "Iris no longer keeps what applied at that time."],
    ["scope_closed", 409, null, "Iris could not load this. Try again."],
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
    await waitFor(() => expect(screen.getByRole("region", { name: "List of handoffs" })).toHaveAttribute("aria-busy", "false"));
    expect(screen.getByText("Iris could not load this. Try again.")).toBeVisible();
  });
});

describe("an open handoff", () => {
  it("shows the text as it was written, and never as Markdown or a link", async () => {
    const text = "# Done\n\n- [link](https://example.test)\n  <img src=x onerror=alert(1)>\nhttps://example.test";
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
    expect(one().getByText("An agent or a person wrote this text. Iris doesn't check it.")).toBeVisible();
  });

  it("shows when it applies, who wrote it, from what, and the times that Iris can answer for", async () => {
    const until = "2027-02-01T08:00:00.000Z";
    const commit = "9f312ba49f312ba49f312ba49f312ba49f312ba4";
    hub.read = () => ({ ...handoffDetail, version: { ...version, valid_until: until }, untrusted_data: { ...handoffDetail.untrusted_data, source_commit: commit } });
    openOne();
    expect(screen.getByRole("status")).toHaveTextContent("Loading the handoff…");
    expect(await screen.findByRole("heading", { name: "issue-42" })).toBeVisible();
    expect(fact(one(), "State")).toHaveTextContent("Applies now");
    expect(fact(one(), "Author")).toHaveTextContent("Agent · claude-host");
    expect(fact(one(), "Client")).toHaveTextContent("claude");
    expect(fact(one(), "Source commit")!.innerHTML).toBe(`<bdi>${commit}</bdi>`);
    for (const [name, at] of [
      ["Applies from", version.valid_from], ["Applies until", until], ["Recorded", version.recorded_at],
      ["Earliest time kept", handoffDetail.earliest], ["Latest time", handoffDetail.latest],
    ] as const) {
      const time = fact(one(), name)!.querySelector("time")!;
      expect(time).toHaveAttribute("datetime", at);
      expect(time.textContent).toBe(formatWhen(at, "en"));
    }
    expect(asked.read).toEqual([{ repository_id: "rp_iris", note_id: "nt_42" }]);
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
    expect(fact(one(), "State")).toHaveTextContent("Nothing applies now");
    expect(one().queryByText("Author")).toBeNull();
    expect(fact(one(), "Latest time")).toBeVisible();
  });

  it("is read again with its history on a refresh, and goes with both when it was deleted", async () => {
    const { user } = openOne();
    await waitFor(() => expect(asked.history).toHaveLength(1));
    await user.click(screen.getByRole("button", { name: "Refresh" }));
    await waitFor(() => expect(asked.history).toHaveLength(2));
    expect(asked.read).toHaveLength(2);

    hub.read = () => refusal(404, "not_found");
    await user.click(screen.getByRole("button", { name: "Refresh" }));
    expect(await one().findByRole("alert")).toHaveTextContent("It may have been deleted");
    expect(screen.queryByText("The parser tests passed.")).toBeNull();
    expect(screen.queryByRole("region", { name: "History" })).toBeNull();

    hub.read = () => handoffDetail;
    await user.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("heading", { name: "issue-42" })).toBeVisible();
    expect(await screen.findByRole("region", { name: "History" })).toBeVisible();
  });
});

describe("the history of a handoff", () => {
  const entry = (sequence: number, change: Partial<HandoffHistoryVersion> = {}): HandoffHistoryVersion => ({
    ...version, sequence, state: "fact", untrusted_data: { text: `Text ${sequence}`, author_name: "claude-host" }, ...change,
  });

  it("shows each version with its state, times, author and text, and adds older ones", async () => {
    const until = "2026-12-31T00:00:00.000Z";
    hub.history = ({ before }) => before === undefined
      ? { ...handoffHistory, versions: [
        entry(7, { state: "withdrawn", author: { kind: "person", account_id: "ca_1" }, untrusted_data: { author_name: "Anna" } }),
        entry(6, { valid_until: until }),
      ], next: "cur_6" }
      : { ...handoffHistory, versions: [entry(5)] };
    const { user } = openOne();
    await user.click(await screen.findByRole("button", { name: "Show older" }));
    await screen.findByText("Text 5");
    const versions = history().getAllByRole("listitem");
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

  it("can fail alone, and be asked for again", async () => {
    hub.history = () => refusal(410, "history_expired");
    const { user } = openOne();
    expect(await screen.findByText("Iris no longer keeps what applied at that time.")).toBeVisible();
    expect(screen.getByText("The parser tests passed.")).toBeVisible();
    hub.history = () => ({ ...handoffHistory, versions: [] });
    await user.click(history().getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("Iris keeps no version of this handoff.")).toBeVisible();
  });

  it("says that it is loading", async () => {
    let answer = () => {};
    const held = new Promise<void>((resolve) => { answer = resolve; });
    hub.history = async () => { await held; return handoffHistory; };
    openOne();
    expect(await screen.findByText("Loading the history…")).toBeVisible();
    answer();
    expect(await screen.findByText("Version 7")).toBeVisible();
    expect(screen.queryByText("Loading the history…")).toBeNull();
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

  it("is left alone when the address no longer names a repository", async () => {
    const page = (target: HandoffTarget) => <HandoffsPanel repositories={repositories} target={target} onNavigate={() => {}} />;
    const view = render(page({ repositoryId: "rp_iris", noteId: "nt_42" }));
    await screen.findByRole("heading", { name: "issue-42" });
    view.rerender(page({}));
    expect(screen.getByText("Choose a repository to see its handoffs.")).toBeVisible();
    expect(document.body).toHaveFocus();
  });
});
