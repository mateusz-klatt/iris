import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "./App";
import { setConsoleCsrf } from "./api";
import type { Overview, Person, ThreadDetail, ThreadMessage, ThreadSummary, WatchFrame } from "./api";
import * as sounds from "./notificationSound";
import { soundPreferenceKey } from "./notificationSound";
import { reviewAndSend } from "./test/send";
import { operatorSession, server, sessionOverview } from "./test/server";
import { sentence } from "./test/text";
import { toneGlobalGapMs, toneSenderGapMs } from "./toneThrottle";

const me: Person = { id: "ca_operator", username: "operator", display_name: "Iris operator" };
const anna: Person = { id: "ca_anna", username: "anna", display_name: "Anna" };
const bob: Person = { id: "ca_bob", username: "bob", display_name: "" };
const notPrivate = "Mail to people is not private. Everyone who can read the repository can read it.";
const fromAnna = { sender: "human", sender_account_id: "ca_anna", sender_username: "anna", sender_display_name: "Anna" };

function message(fields: Partial<ThreadMessage>): ThreadMessage {
  return { id: "ms_root", sender: "human", repository_id: "rp_iris", recipients: [], subject: "Lunch", body: "At noon?", created_at: "2026-12-11T10:00:00Z", ...fields };
}

// The hub of one test. Tests change its fields; every request reads them anew.
let hub: {
  overview: Overview;
  people: Record<string, Person[]>;
  thread: ThreadDetail;
  rows: ThreadSummary[];
  asked: string[];
  sent: { route: string; body: Record<string, unknown> }[];
  marked: { thread: string; body: unknown }[];
  acknowledged: number;
  listed: URLSearchParams[];
  shown: number;
  refuseMark: boolean;
};
let onFrame: (frame: WatchFrame) => void;

beforeEach(() => {
  hub = {
    overview: {
      ...sessionOverview,
      human_unread: 0,
      unread_to_you: 0,
      repositories: [...sessionOverview.repositories, { id: "rp_other", name: "other", aliases: [] }],
    },
    people: { rp_iris: [me, anna, bob], rp_other: [me] },
    thread: { id: "ms_root", high_water_message_id: "ms_root", messages: [message(fromAnna)] },
    rows: [{ id: "ms_root", subject: "Lunch", participants: ["human"], count: 1, last_at: "2026-12-11T10:00:00Z", unread: 0 }],
    asked: [], sent: [], marked: [], acknowledged: 0, listed: [], shown: 0, refuseMark: false,
  };
  server.use(
    http.get("*/v1/ui/overview", () => HttpResponse.json(hub.overview)),
    http.get("*/v1/ui/people", ({ request }) => {
      const repository = new URL(request.url).searchParams.get("repository_id")!;
      hub.asked.push(repository);
      const people = hub.people[repository];
      return people === undefined ? HttpResponse.json({}, { status: 404 }) : HttpResponse.json({ people });
    }),
    http.get("*/v1/ui/threads", ({ request }) => {
      hub.listed.push(new URL(request.url).searchParams);
      return HttpResponse.json({ threads: hub.rows });
    }),
    http.get("*/v1/ui/threads/:id", () => {
      hub.shown++;
      return HttpResponse.json(hub.thread);
    }),
    http.post("*/v1/ui/threads/:id/read/:message", () => {
      hub.acknowledged++;
      return HttpResponse.json({ read: 1 });
    }),
    http.post("*/v1/ui/threads/:id/read-to-you", async ({ params, request }) => {
      hub.marked.push({ thread: String(params.id), body: await request.json() });
      if (hub.refuseMark) {
        return HttpResponse.json({}, { status: 500 });
      }
      const ids = (hub.marked.at(-1)!.body as { message_ids: string[] }).message_ids;
      hub.thread = { ...hub.thread, messages: hub.thread.messages.map((item) => ids.includes(item.id) ? { ...item, to_you: { read_at: "2026-12-11T12:00:00Z" } } : item) };
      hub.overview = { ...hub.overview, unread_to_you: 0 };
      return HttpResponse.json({ read: ids.length });
    }),
    ...["mail", "messages"].map((route) => http.post(`*/v1/ui/${route}`, async ({ request }) => {
      hub.sent.push({ route, body: await request.json() as Record<string, unknown> });
      return new HttpResponse(null, { status: 204 });
    })),
  );
});

afterEach(() => {
  vi.restoreAllMocks();
  window.localStorage.removeItem(soundPreferenceKey);
});

function open(hash = "") {
  window.history.replaceState(null, "", `/${hash}`);
  return render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={0} />);
}

function signInAsMember() {
  server.use(http.get("*/v1/ui/session", () => HttpResponse.json({ ...operatorSession, account: { ...operatorSession.account, role: "member" } })));
}

async function openThread(user: ReturnType<typeof userEvent.setup>) {
  await user.click(await screen.findByRole("button", { name: /Lunch/ }));
  return within(await screen.findByRole("article", { name: "Lunch" }));
}

// isolated lists the names that have a <bdi> of their own in an element: a direction control in a
// name must not reorder the text around it.
function isolated(element: HTMLElement) {
  return Array.from(element.querySelectorAll("bdi"), (name) => name.textContent);
}

async function composePeople() {
  await screen.findByRole("heading", { name: "New message", level: 1 });
  const form = within(await screen.findByRole("region", { name: "New message" }));
  return { form, picker: within(form.getByRole("group", { name: "People" })) };
}

describe("naming people in a new message", () => {
  it("sends to the agents and people chosen, yourself included, from the chosen repository", async () => {
    const user = userEvent.setup();
    open("#/compose");
    const { form, picker } = await composePeople();
    expect(picker.getByText(notPrivate)).toBeVisible();
    // Without a repository nobody can be named, so nobody is offered.
    expect(picker.getByText("To choose people, first choose the repository to send from.")).toBeVisible();
    expect(picker.queryByRole("checkbox")).toBeNull();
    await user.selectOptions(form.getByRole("combobox", { name: "Send from repository" }), "rp_iris");
    await user.click(await picker.findByRole("checkbox", { name: /^Iris operator \(you\)/ }));
    for (const [label, name] of [[/^Iris operator \(you\)/, "Iris operator"], [/^Anna/, "Anna"], [/^bob/, "bob"]] as const) {
      expect(isolated(picker.getByRole("checkbox", { name: label }).closest("label")!)).toEqual([name]);
    }
    await user.click(picker.getByRole("checkbox", { name: /^Anna/ }));
    await user.click(picker.getByRole("checkbox", { name: /^bob/ }));
    await user.click(picker.getByRole("checkbox", { name: /^bob/ }));
    await user.click(form.getByRole("checkbox", { name: /claude-host/ }));
    expect(form.getByText("Selected 3 (maximum 100)")).toBeVisible();
    await user.type(form.getByRole("textbox", { name: "Subject" }), "Lunch");
    await user.type(form.getByRole("textbox", { name: "Message" }), "At noon?");
    await user.click(form.getByRole("button", { name: "Review" }));
    const review = within(form.getByRole("region", { name: "Check before sending" }));
    expect(review.getAllByRole("listitem").map((item) => item.textContent)).toEqual(["claude-host (ag_claude)", "Iris operator (operator)", "Anna (anna)"]);
    expect(review.getAllByRole("listitem").map(isolated)).toEqual([[], ["Iris operator", "operator"], ["Anna", "anna"]]);
    // Only the agent is a session that may wake.
    expect(review.getByText(/^Sessions receiving this message: 1\./)).toBeVisible();
    await user.click(review.getByRole("button", { name: "Send" }));
    expect(await screen.findByText("Sent.")).toBeVisible();
    expect(hub.sent).toEqual([{ route: "mail", body: {
      key: expect.stringMatching(/^human:/) as string, repository_id: "rp_iris", agents: ["ag_claude"], people: ["ca_operator", "ca_anna"],
      subject: "Lunch", body: "At noon?", reply_to: "",
    } }]);
  });

  it("keeps the repository a draft began in while mail elsewhere is read, and shows it in review", async () => {
    hub.people.rp_other = [me, anna];
    const user = userEvent.setup();
    open("#/compose");
    const { form, picker } = await composePeople();
    await user.selectOptions(form.getByRole("combobox", { name: "Send from repository" }), "rp_iris");
    await user.click(await picker.findByRole("checkbox", { name: /^Anna/ }));
    await user.type(form.getByRole("textbox", { name: "Subject" }), "Lunch");
    // Mail to the person from another repository is opened in that repository's view.
    hub.overview = { ...hub.overview, unread_to_you: 1, newest_to_you: { id: "ms_new", thread_id: "ms_root", repository_id: "rp_other", sender_account_id: anna.id, sender_username: anna.username, sender_display_name: anna.display_name } };
    act(() => onFrame({ cursor: 2, kind: "mail_to_you" }));
    await user.click(await screen.findByRole("button", { name: "Open the conversation" }));
    expect(await screen.findByRole("combobox", { name: "Repository" })).toHaveValue("rp_other");
    await user.click(screen.getByRole("button", { name: "+ New message" }));
    expect(form.getByRole("combobox", { name: "Send from repository" })).toHaveValue("rp_iris");
    await user.type(form.getByRole("textbox", { name: "Message" }), "At noon?");
    await user.click(form.getByRole("button", { name: "Review" }));
    const review = within(form.getByRole("region", { name: "Check before sending" }));
    expect(review.getByText("Send from repository").nextElementSibling).toHaveTextContent("iris");
    await user.click(review.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(hub.sent).toMatchObject([{ route: "mail", body: { repository_id: "rp_iris", people: ["ca_anna"] } }]));
  });

  it("starts a blank draft from the mailbox's repository, after one sent from another", async () => {
    const user = userEvent.setup();
    open("#/messages?repository_id=rp_iris");
    await user.click(await screen.findByRole("button", { name: "+ New message" }));
    const { form } = await composePeople();
    const repository = form.getByRole("combobox", { name: "Send from repository" });
    expect(repository).toHaveValue("rp_iris");
    await user.selectOptions(repository, "rp_other");
    await user.click(form.getByRole("checkbox", { name: /claude-host/ }));
    await user.type(form.getByRole("textbox", { name: "Subject" }), "Hi");
    await user.type(form.getByRole("textbox", { name: "Message" }), "Hello");
    await reviewAndSend(user, form, "Send");
    await waitFor(() => expect(hub.sent).toMatchObject([{ body: { repository_id: "rp_other" } }]));
    await waitFor(() => expect(repository).toHaveValue("rp_iris"));
  });

  it("moves a member's draft from a repository they can no longer write to", async () => {
    signInAsMember();
    const access = (other: "ro" | "rw") => [
      { ...sessionOverview.repositories[0]!, console_access: "rw" as const },
      { id: "rp_other", name: "other", aliases: [], console_access: other },
    ];
    hub.overview.repositories = access("rw");
    const user = userEvent.setup();
    open("#/compose");
    const { form } = await composePeople();
    const repository = form.getByRole("combobox", { name: "Send from repository" });
    await user.selectOptions(repository, "rp_other");
    hub.overview = { ...hub.overview, repositories: access("ro") };
    act(() => onFrame({ cursor: 2, kind: "changed" }));
    await waitFor(() => expect(repository).toHaveValue("rp_iris"));
    await user.click(form.getByRole("checkbox", { name: /claude-host/ }));
    await user.type(form.getByRole("textbox", { name: "Subject" }), "Hi");
    await user.type(form.getByRole("textbox", { name: "Message" }), "Hello");
    await reviewAndSend(user, form, "Send");
    await waitFor(() => expect(hub.sent).toMatchObject([{ body: { repository_id: "rp_iris" } }]));
  });

  it("shows in review that a message with no repository goes from its first recipient's", async () => {
    const user = userEvent.setup();
    open("#/compose");
    const { form } = await composePeople();
    await user.click(form.getByRole("checkbox", { name: /claude-host/ }));
    await user.type(form.getByRole("textbox", { name: "Subject" }), "Hi");
    await user.type(form.getByRole("textbox", { name: "Message" }), "Hello");
    await user.click(form.getByRole("button", { name: "Review" }));
    expect(within(form.getByRole("region", { name: "Check before sending" })).getByText("Send from repository").nextElementSibling).toHaveTextContent("Use the first recipient's repository");
  });

  it("sends to people alone, and to agents alone by the route every hub knows", async () => {
    const user = userEvent.setup();
    open("#/compose");
    const { form, picker } = await composePeople();
    const write = async () => {
      await user.type(form.getByRole("textbox", { name: "Subject" }), "Hi");
      await user.type(form.getByRole("textbox", { name: "Message" }), "Hello");
      await reviewAndSend(user, form, "Send");
    };
    await user.selectOptions(form.getByRole("combobox", { name: "Send from repository" }), "rp_iris");
    await user.click(await picker.findByRole("checkbox", { name: /^Anna/ }));
    await write();
    await waitFor(() => expect(hub.sent).toMatchObject([{ route: "mail", body: { agents: [], people: ["ca_anna"] } }]));
    await waitFor(() => expect(form.getByRole("textbox", { name: "Subject" })).toHaveValue(""));
    await user.selectOptions(form.getByRole("combobox", { name: "Send from repository" }), "rp_iris");
    await user.click(form.getByRole("checkbox", { name: /claude-host/ }));
    await write();
    await waitFor(() => expect(hub.sent[1]).toMatchObject({ route: "messages", body: { to: ["ag_claude"], repository_id: "rp_iris" } }));
    expect(hub.sent[1]!.body).not.toHaveProperty("people");
  });

  it("finds people by name or username", async () => {
    const user = userEvent.setup();
    open("#/compose");
    const { form, picker } = await composePeople();
    await user.selectOptions(form.getByRole("combobox", { name: "Send from repository" }), "rp_iris");
    await picker.findByRole("checkbox", { name: /^Anna/ });
    await user.type(picker.getByRole("searchbox", { name: "Find people" }), " BOB ");
    expect(picker.getAllByRole("checkbox")).toHaveLength(1);
    await user.type(picker.getByRole("searchbox", { name: "Find people" }), "by");
    expect(picker.queryByRole("checkbox")).toBeNull();
    expect(picker.getByText("No people match this search.")).toBeVisible();
  });

  it("blocks review while someone chosen cannot be named in the repository now chosen", async () => {
    const user = userEvent.setup();
    open("#/compose");
    const { form, picker } = await composePeople();
    const repository = form.getByRole("combobox", { name: "Send from repository" });
    await user.selectOptions(repository, "rp_iris");
    await user.click(await picker.findByRole("checkbox", { name: /^Anna/ }));
    await user.type(form.getByRole("textbox", { name: "Subject" }), "Lunch");
    await user.type(form.getByRole("textbox", { name: "Message" }), "At noon?");
    expect(form.getByRole("button", { name: "Review" })).toBeEnabled();
    for (const other of ["rp_other", ""]) {
      await user.selectOptions(repository, other);
      expect(await picker.findByRole("alert")).toHaveTextContent("Some chosen people cannot get mail from this repository.");
      expect(form.getByRole("button", { name: "Review" })).toBeDisabled();
    }
    await user.click(picker.getByRole("button", { name: "Clear selection" }));
    expect(picker.queryByRole("alert")).toBeNull();
    expect(form.getByText("Selected 0 (maximum 100)")).toBeVisible();
  });

  it("counts people against the limit of 100 recipients", async () => {
    const user = userEvent.setup();
    hub.overview.agents = Array.from({ length: 100 }, (_, index) => ({ ...sessionOverview.agents[0]!, id: `ag_${index}`, name: `agent-${index}` }));
    open("#/compose");
    const { form, picker } = await composePeople();
    await user.selectOptions(form.getByRole("combobox", { name: "Send from repository" }), "rp_iris");
    await user.type(form.getByRole("textbox", { name: "Subject" }), "Hi");
    await user.type(form.getByRole("textbox", { name: "Message" }), "Hello");
    await user.click(form.getByRole("button", { name: "Select all shown" }));
    expect(form.getByRole("button", { name: "Review" })).toBeEnabled();
    await user.click(await picker.findByRole("checkbox", { name: /^Anna/ }));
    expect(form.getByRole("alert")).toHaveTextContent("Selected 101 (maximum 100)");
    expect(form.getByRole("button", { name: "Review" })).toBeDisabled();
    expect(form.getByRole("button", { name: "Review" })).toHaveAccessibleDescription(/Selected 101/);
  });

  it("lists every page of people", async () => {
    const user = userEvent.setup();
    const asked: (string | null)[] = [];
    server.use(http.get("*/v1/ui/people", ({ request }) => {
      const before = new URL(request.url).searchParams.get("before");
      asked.push(before);
      return HttpResponse.json(before === null ? { people: [anna], next: "YW5uYQ" } : { people: [bob] });
    }));
    open("#/compose");
    const { form, picker } = await composePeople();
    await user.selectOptions(form.getByRole("combobox", { name: "Send from repository" }), "rp_iris");
    expect(await picker.findByRole("checkbox", { name: /^bob/ })).toBeVisible();
    expect(picker.getByRole("checkbox", { name: /^Anna/ })).toBeVisible();
    expect(asked).toEqual([null, "YW5uYQ"]);
  });

  it("says when people could not be loaded, and keeps the list it has", async () => {
    const user = userEvent.setup();
    let status = 500;
    server.use(http.get("*/v1/ui/people", () => status === 200 ? HttpResponse.json({ people: [anna] }) : HttpResponse.json({}, { status })));
    open("#/compose");
    const { form, picker } = await composePeople();
    await user.selectOptions(form.getByRole("combobox", { name: "Send from repository" }), "rp_iris");
    expect(await picker.findByRole("alert")).toHaveTextContent("Iris could not load this view.");
    status = 200;
    act(() => onFrame({ cursor: 2, kind: "changed" }));
    await user.click(await picker.findByRole("checkbox", { name: /^Anna/ }));
    expect(picker.queryByRole("alert")).toBeNull();
    status = 500;
    act(() => onFrame({ cursor: 3, kind: "changed" }));
    expect(await picker.findByRole("alert")).toHaveTextContent("Iris could not load this view.");
    expect(picker.getByRole("checkbox", { name: /^Anna/ })).toBeChecked();
    // A hub that refuses the list names nobody.
    status = 404;
    act(() => onFrame({ cursor: 4, kind: "changed" }));
    expect(await picker.findByText("No people match this search.")).toBeVisible();
    expect(picker.getByRole("alert")).toHaveTextContent("Some chosen people cannot get mail from this repository.");
  });

  it("offers nothing on a hub that knows no mail to people", async () => {
    delete hub.overview.unread_to_you;
    const user = userEvent.setup();
    open("#/compose");
    await screen.findByRole("heading", { name: "New message", level: 1 });
    expect(screen.queryByRole("group", { name: "People" })).toBeNull();
    await user.click(screen.getByRole("button", { name: /^My messages/ }));
    expect(screen.queryByRole("button", { name: /^Mail to you/ })).toBeNull();
    const thread = await openThread(user);
    expect(thread.queryByRole("group", { name: "People" })).toBeNull();
  });
});

describe("replying to people", () => {
  it("suggests the parent's author and sends from its repository", async () => {
    const user = userEvent.setup();
    open();
    const thread = await openThread(user);
    const picker = within(thread.getByRole("group", { name: "People" }));
    await waitFor(() => expect(picker.getByRole("checkbox", { name: /^Anna/ })).toBeChecked());
    expect(picker.getByRole("checkbox", { name: /^bob/ })).not.toBeChecked();
    expect(picker.getByText(notPrivate)).toBeVisible();
    await user.type(thread.getByRole("textbox", { name: "Message" }), "Yes");
    await reviewAndSend(user, thread, "Reply");
    await waitFor(() => expect(hub.sent).toMatchObject([{ route: "mail", body: { repository_id: "rp_iris", agents: [], people: ["ca_anna"], reply_to: "ms_root" } }]));
  });

  it("retries a lost send with what it first sent, though a merge moved the parent", async () => {
    hub.people.rp_other = [me, anna];
    let lose = true;
    server.use(http.post("*/v1/ui/mail", async ({ request }) => {
      hub.sent.push({ route: "mail", body: await request.json() as Record<string, unknown> });
      return lose ? HttpResponse.error() : new HttpResponse(null, { status: 204 });
    }));
    const user = userEvent.setup();
    open();
    const thread = await openThread(user);
    await waitFor(() => expect(thread.getByRole("checkbox", { name: /^Anna/ })).toBeChecked());
    await user.type(thread.getByRole("textbox", { name: "Message" }), "Yes");
    await reviewAndSend(user, thread, "Reply");
    expect(await screen.findByRole("alert")).toHaveTextContent("The result is unknown.");
    hub.thread = { ...hub.thread, messages: [message({ ...fromAnna, repository_id: "rp_other" })] };
    const shown = hub.shown;
    act(() => onFrame({ cursor: 2, kind: "changed" }));
    await waitFor(() => expect(hub.shown).toBeGreaterThan(shown));
    await waitFor(() => expect(thread.getByText("other")).toBeVisible());
    // The review shows where the retry goes: where the first attempt went, not where it would now.
    const review = within(thread.getByRole("region", { name: "Check before sending" }));
    expect(review.getByText("Send from repository").nextElementSibling).toHaveTextContent("iris");
    lose = false;
    await reviewAndSend(user, thread, "Reply");
    await waitFor(() => expect(hub.sent).toHaveLength(2));
    expect(hub.sent[1]).toEqual(hub.sent[0]);
    expect(hub.sent[0]!.body).toMatchObject({ repository_id: "rp_iris" });
  });

  it("lets the person change who is named", async () => {
    const user = userEvent.setup();
    open();
    const thread = await openThread(user);
    const picker = within(thread.getByRole("group", { name: "People" }));
    await waitFor(() => expect(picker.getByRole("checkbox", { name: /^Anna/ })).toBeChecked());
    await user.click(picker.getByRole("checkbox", { name: /^Anna/ }));
    await user.click(picker.getByRole("checkbox", { name: /^bob/ }));
    await user.type(thread.getByRole("textbox", { name: "Message" }), "Yes");
    await reviewAndSend(user, thread, "Reply");
    await waitFor(() => expect(hub.sent).toMatchObject([{ body: { people: ["ca_bob"] } }]));
  });

  it("suggests nobody who can no longer be named", async () => {
    hub.people.rp_iris = [me, bob];
    const user = userEvent.setup();
    open();
    const thread = await openThread(user);
    const picker = within(thread.getByRole("group", { name: "People" }));
    expect(await picker.findByRole("checkbox", { name: /^bob/ })).not.toBeChecked();
    expect(picker.queryByRole("alert")).toBeNull();
  });

  it("answers one's own message to those it named, and brings no agent into mail between people", async () => {
    hub.thread.messages = [
      message({ id: "ms_root", sender: "claude-host", recipients: [{ name: "human", state: "acked" }] }),
      message({ id: "ms_two", sender_account_id: "ca_operator", sender_username: "operator", people: [me, bob] }),
    ];
    const user = userEvent.setup();
    open();
    const thread = await openThread(user);
    const picker = within(thread.getByRole("group", { name: "People" }));
    await waitFor(() => expect(picker.getByRole("checkbox", { name: /^bob/ })).toBeChecked());
    expect(picker.getByRole("checkbox", { name: /^Iris operator/ })).not.toBeChecked();
    expect(thread.getByRole("textbox", { name: "Recipients" })).toHaveValue("");
  });

  it("suggests no agent in reply to a person's message that reached none, though it shows no one it named", async () => {
    hub.thread.messages = [
      message({ id: "ms_root", sender: "claude-host", recipients: [{ name: "human", state: "acked" }] }),
      message({ ...fromAnna, id: "ms_two" }),
    ];
    const user = userEvent.setup();
    open();
    const thread = await openThread(user);
    await waitFor(() => expect(thread.getByRole("checkbox", { name: /^Anna/ })).toBeChecked());
    expect(thread.getByRole("textbox", { name: "Recipients" })).toHaveValue("");
  });

  it("keeps suggesting the agents one wrote to, and names nobody the message did not", async () => {
    hub.thread.messages = [message({ sender_account_id: "ca_operator", recipients: [{ name: "claude-host", state: "acked" }] })];
    const user = userEvent.setup();
    open();
    const thread = await openThread(user);
    await thread.findByRole("checkbox", { name: /^Anna/ });
    expect(thread.getByRole("textbox", { name: "Recipients" })).toHaveValue("claude-host");
    for (const box of thread.getAllByRole("checkbox")) {
      expect(box).not.toBeChecked();
    }
    await user.type(thread.getByRole("textbox", { name: "Message" }), "More");
    await reviewAndSend(user, thread, "Reply");
    await waitFor(() => expect(hub.sent).toHaveLength(1));
    expect(hub.sent[0]!.route).toBe("messages");
    expect(hub.sent[0]!.body).not.toHaveProperty("repository_id");
  });

  it("offers a member people where they can write, and no reply elsewhere", async () => {
    signInAsMember();
    hub.overview.repositories = [{ id: "rp_other", name: "other", aliases: [], console_access: "ro" }, { ...sessionOverview.repositories[0]!, console_access: "rw" }];
    hub.thread.messages = [message({ ...fromAnna })];
    const user = userEvent.setup();
    open();
    const thread = await openThread(user);
    await waitFor(() => expect(thread.getByRole("checkbox", { name: /^Anna/ })).toBeChecked());
    await user.selectOptions(screen.getByRole("combobox", { name: "Repository" }), "rp_other");
    const readOnly = await openThread(user);
    expect(readOnly.getByText("At noon?")).toBeVisible();
    expect(readOnly.queryByRole("heading", { name: "Reply" })).toBeNull();
    expect(readOnly.queryByRole("group", { name: "People" })).toBeNull();
    // A new message starts where they can write, with that repository's people.
    await user.click(screen.getByRole("button", { name: "+ New message" }));
    const { picker } = await composePeople();
    expect(await picker.findByRole("checkbox", { name: /^Anna/ })).toBeVisible();
    expect(hub.asked).not.toContain("rp_other");
  });

  it("names nobody when the parent's repository is unknown", async () => {
    hub.thread.messages = [message({ ...fromAnna, repository_id: undefined })];
    const user = userEvent.setup();
    open();
    const thread = await openThread(user);
    expect(thread.getByText("To choose people, first choose the repository to send from.")).toBeVisible();
  });
});

describe("mail to you", () => {
  it("shows whom a message is addressed to, and marks the one to you", async () => {
    hub.thread.messages = [
      message({ ...fromAnna, people: [me, bob], to_you: { read_at: null }, recipients: [{ name: "claude-host", state: "acked" }] }),
      message({ ...fromAnna, id: "ms_two", people: [anna] }),
    ];
    const user = userEvent.setup();
    open();
    const thread = await openThread(user);
    const named = thread.getByText(sentence("To: claude-host (Accepted), Iris operator (you), bob"));
    expect(named).toBeVisible();
    expect(isolated(named)).toEqual(["Iris operator", "bob"]);
    expect(isolated(thread.getByText(sentence("To: Anna")))).toEqual(["Anna"]);
    expect(thread.getAllByText("To you")).toHaveLength(1);
  });

  it("says only that it is to you when the hub does not name the people", async () => {
    hub.thread.messages = [message({ ...fromAnna, to_you: { read_at: "2026-12-11T11:00:00Z" } })];
    const user = userEvent.setup();
    open();
    const thread = await openThread(user);
    expect(thread.getByText("To you")).toBeVisible();
    expect(thread.queryByText(/^To:/)).toBeNull();
  });

  it("counts it apart from the shared mail and lists only its threads", async () => {
    hub.overview.human_unread = 5;
    hub.overview.unread_to_you = 2;
    hub.rows[0] = { ...hub.rows[0]!, people: [anna, bob], to_you: { count: 3, unread: 2 } };
    const user = userEvent.setup();
    open();
    const mine = await screen.findByRole("button", { name: "My messages5" });
    const toYou = screen.getByRole("button", { name: "Mail to you2" });
    const row = await screen.findByRole("button", { name: /Lunch/ });
    expect(isolated(within(row).getByText(sentence("Anna, bob")))).toEqual(["Anna", "bob"]);
    expect(within(row).getByText("To you: 2 unread")).toBeVisible();
    expect(row).not.toHaveTextContent("0 unread");
    expect(row).toHaveAttribute("data-unread", "yes");
    expect(hub.listed.at(-1)!.get("agent")).toBe("human");
    expect(hub.listed.at(-1)!.has("to_you")).toBe(false);

    hub.rows = [];
    await user.click(toYou);
    expect(await screen.findByText("No threads in this view.")).toBeVisible();
    expect(screen.queryByText(/^Messages sent to human/)).toBeNull();
    expect(screen.getByRole("heading", { name: "Mail to you", level: 1 })).toBeVisible();
    expect(within(document.querySelector<HTMLElement>(".console-heading")!).getByText(notPrivate)).toBeVisible();
    expect(toYou).toHaveAttribute("aria-current", "page");
    expect(mine).not.toHaveAttribute("aria-current");
    expect(window.location.hash).toBe("#/messages?to_you=1");
    expect(hub.listed.at(-1)!.get("to_you")).toBe("1");
    expect(hub.listed.at(-1)!.has("agent")).toBe(false);

    await user.click(mine);
    expect(await screen.findByRole("heading", { name: "My messages", level: 1 })).toBeVisible();
    expect(window.location.hash).toBe("#/messages");
    await waitFor(() => expect(hub.listed.at(-1)!.has("to_you")).toBe(false));
  });

  it("opens from its address, and follows the browser's history", async () => {
    hub.rows[0] = { ...hub.rows[0]!, to_you: { count: 1, unread: 0 } };
    open("#/messages?to_you=1");
    expect(await screen.findByRole("heading", { name: "Mail to you", level: 1 })).toBeVisible();
    const row = await screen.findByRole("button", { name: /Lunch/ });
    expect(within(row).getByText("To you")).toBeVisible();
    expect(row).toHaveAttribute("data-unread", "no");
    act(() => {
      window.history.replaceState(null, "", "/#/messages");
      window.dispatchEvent(new Event("popstate"));
    });
    expect(await screen.findByRole("heading", { name: "My messages", level: 1 })).toBeVisible();
    act(() => {
      window.history.replaceState(null, "", "/#/messages?to_you=1");
      window.dispatchEvent(new Event("popstate"));
    });
    expect(await screen.findByRole("heading", { name: "Mail to you", level: 1 })).toBeVisible();
  });

  it("opens the ordinary mailbox from its address on a hub without it", async () => {
    delete hub.overview.unread_to_you;
    open("#/messages?to_you=1");
    expect(await screen.findByRole("heading", { name: "My messages", level: 1 })).toBeVisible();
    await waitFor(() => expect(window.location.hash).toBe("#/messages"));
    await waitFor(() => expect(hub.listed.at(-1)!.get("agent")).toBe("human"));
  });

  it("opens the ordinary mailbox when its address is followed later on a hub without it", async () => {
    delete hub.overview.unread_to_you;
    open("#/messages");
    expect(await screen.findByRole("heading", { name: "My messages", level: 1 })).toBeVisible();
    act(() => {
      window.history.pushState(null, "", "/#/messages?to_you=1");
      window.dispatchEvent(new Event("popstate"));
    });
    await waitFor(() => expect(window.location.hash).toBe("#/messages"));
    expect(screen.getByRole("heading", { name: "My messages", level: 1 })).toBeVisible();
  });

  it("gives a member the same list under the same name", async () => {
    signInAsMember();
    const user = userEvent.setup();
    open();
    await user.click(await screen.findByRole("button", { name: /^Mail to you/ }));
    expect(screen.getByRole("heading", { name: "Mail to you", level: 1 })).toBeVisible();
    await user.click(screen.getByRole("button", { name: /^Messages/ }));
    expect(screen.getByRole("heading", { name: "Messages", level: 1 })).toBeVisible();
  });
});

describe("marking mail to you read", () => {
  const unread = { to_you: { read_at: null } };

  it("marks the messages an opened thread shows, for a member too, and no shared mail", async () => {
    signInAsMember();
    hub.overview.unread_to_you = 1;
    hub.thread.messages = [
      message({ ...unread, recipients: [{ name: "human", state: "pending" }] }),
      message({ id: "ms_read", to_you: { read_at: "2026-12-11T11:00:00Z" } }),
      message({ id: "ms_other" }),
      message({ id: "ms_far", repository_id: "rp_other", ...unread }),
    ];
    const user = userEvent.setup();
    open();
    await openThread(user);
    await waitFor(() => expect(hub.marked).toEqual([{ thread: "ms_root", body: { repository_id: "", message_ids: ["ms_root", "ms_far"] } }]));
    expect(hub.acknowledged).toBe(0);
    // It refreshes the counts.
    expect(await screen.findByRole("button", { name: "Mail to you0" })).toBeVisible();
    // Mail that a refresh brings was not opened, so it stays unread until it is.
    hub.thread = { ...hub.thread, messages: [message({ id: "ms_new", ...unread })] };
    const shown = hub.shown;
    act(() => onFrame({ cursor: 9, kind: "changed" }));
    await waitFor(() => expect(hub.shown).toBeGreaterThan(shown));
    expect(hub.marked).toHaveLength(1);
  });

  it("marks only what was sent from the repository in view", async () => {
    hub.thread.messages = [message(unread), message({ id: "ms_far", repository_id: "rp_other", ...unread })];
    const user = userEvent.setup();
    open("#/messages?repository_id=rp_other");
    await openThread(user);
    await waitFor(() => expect(hub.marked).toEqual([{ thread: "ms_root", body: { repository_id: "rp_other", message_ids: ["ms_far"] } }]));
  });

  it("marks shared mail and one's own separately, and one refusal leaves the other", async () => {
    hub.thread.messages = [message({ ...unread, recipients: [{ name: "human", state: "pending" }] })];
    hub.refuseMark = true;
    const user = userEvent.setup();
    open();
    await openThread(user);
    await waitFor(() => expect(hub.acknowledged).toBe(1));
    await waitFor(() => expect(hub.marked).toHaveLength(1));
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("marks more than a hundred messages a hundred at a time", async () => {
    hub.thread.messages = Array.from({ length: 101 }, (_, index) => message({ id: `ms_${index}`, body: "x", ...unread }));
    const user = userEvent.setup();
    open();
    await openThread(user);
    await waitFor(() => expect(hub.marked).toHaveLength(2));
    const sizes = hub.marked.map(({ body }) => (body as { message_ids: string[] }).message_ids);
    expect(sizes.map((ids) => ids.length)).toEqual([100, 1]);
    expect(new Set(sizes.flat()).size).toBe(101);
  });

  it("offers to mark read a thread opened by its address, whose mail it has not marked", async () => {
    hub.thread.messages = [message(unread)];
    const user = userEvent.setup();
    open("#/messages/thread/ms_root");
    const button = await screen.findByRole("button", { name: "Mark as read" });
    expect(screen.getByText("To you: 1 unread")).toBeVisible();
    expect(hub.marked).toEqual([]);
    await user.click(button);
    await waitFor(() => expect(hub.marked).toEqual([{ thread: "ms_root", body: { repository_id: "", message_ids: ["ms_root"] } }]));
    await waitFor(() => expect(screen.queryByRole("button", { name: "Mark as read" })).toBeNull());
    expect(hub.acknowledged).toBe(0);
  });

  it("offers it by the mail to you still unread, whatever the shared watermark says", async () => {
    hub.thread = { id: "ms_root", messages: [message({ ...unread, recipients: [{ name: "human", state: "pending" }] })] };
    const user = userEvent.setup();
    open("#/messages/thread/ms_root");
    await user.click(await screen.findByRole("button", { name: "Mark as read" }));
    await waitFor(() => expect(hub.marked).toEqual([{ thread: "ms_root", body: { repository_id: "", message_ids: ["ms_root"] } }]));
    // The shared mail cannot be acknowledged without a watermark.
    expect(screen.getByRole("alert")).toHaveTextContent("Reload the console to mark this thread read.");
    expect(hub.acknowledged).toBe(0);
  });

  it("keeps offering it while mail to you is unread after the shared mail was acknowledged", async () => {
    hub.thread.messages = [message({ ...unread, recipients: [{ name: "human", state: "pending" }] })];
    hub.refuseMark = true;
    const user = userEvent.setup();
    open("#/messages/thread/ms_root");
    await user.click(await screen.findByRole("button", { name: "Mark as read" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Iris could not load this view.");
    expect(hub.acknowledged).toBe(1);
    expect(screen.queryByText("1 unread")).toBeNull();
    hub.refuseMark = false;
    await user.click(screen.getByRole("button", { name: "Mark as read" }));
    await waitFor(() => expect(hub.marked).toHaveLength(2));
    expect(hub.acknowledged).toBe(1);
  });

  it("marks mail to you though the shared mail cannot be acknowledged, and refreshes", async () => {
    hub.thread.messages = [message({ ...unread, recipients: [{ name: "human", state: "pending" }] })];
    server.use(http.post("*/v1/ui/threads/:id/read/:message", () => HttpResponse.json({}, { status: 500 })));
    const user = userEvent.setup();
    open("#/messages/thread/ms_root");
    await user.click(await screen.findByRole("button", { name: "Mark as read" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Iris could not load this view.");
    expect(hub.marked).toHaveLength(1);
    await waitFor(() => expect(screen.queryByText("To you: 1 unread")).toBeNull());
  });

  it("sends both reads under the session that asked, and drops them when it ends", async () => {
    hub.thread.messages = [message({ ...unread, recipients: [{ name: "human", state: "pending" }] })];
    const shared = "/v1/ui/threads/ms_root/read/ms_root";
    const personal = "/v1/ui/threads/ms_root/read-to-you";
    const reads = new Map<string, { csrf: string | null; respond: (response: Response) => void }>();
    let overviews = 0;
    const realFetch = globalThis.fetch;
    vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
      const { pathname } = new URL(String(input));
      if (pathname === shared || pathname === personal) {
        return new Promise((respond) => reads.set(pathname, { csrf: new Headers(init?.headers).get("X-Iris-CSRF"), respond }));
      }
      if (pathname === "/v1/ui/overview") overviews++;
      return realFetch(input, init);
    });
    const user = userEvent.setup();
    open("#/messages/thread/ms_root");
    await user.click(await screen.findByRole("button", { name: "Mark as read" }));
    await waitFor(() => expect([...reads.keys()].sort()).toEqual([personal, shared]));
    expect([...reads.values()].map(({ csrf }) => csrf)).toEqual([operatorSession.csrf, operatorSession.csrf]);
    // The person signs out, and someone else signs in on the same tab.
    act(() => window.dispatchEvent(new Event("iris:unauthorized")));
    expect(await screen.findByLabelText("Username")).toBeVisible();
    setConsoleCsrf("another-person-csrf");
    const shown = hub.shown;
    const refreshed = overviews;
    // The page looks at each answer once. It does the rest without waiting for anything, so before the next task.
    let taken = 0;
    for (const { respond } of reads.values()) {
      respond(Object.defineProperty(HttpResponse.json({ read: 1 }), "ok", { get: () => { taken++; return true; } }));
    }
    await waitFor(() => expect(taken).toBe(2));
    await act(() => new Promise((resolve) => setTimeout(resolve)));
    expect(overviews).toBe(refreshed);
    expect(hub.shown).toBe(shown);
    expect(screen.queryByRole("alert")).toBeNull();
    setConsoleCsrf("");
  });

  it("marks both kinds with the one button", async () => {
    hub.thread.messages = [message({ ...unread, recipients: [{ name: "human", state: "pending" }] })];
    const user = userEvent.setup();
    open("#/messages/thread/ms_root");
    await user.click(await screen.findByRole("button", { name: "Mark as read" }));
    await waitFor(() => expect(hub.marked).toHaveLength(1));
    expect(hub.acknowledged).toBe(1);
  });
});

describe("the alert for mail to you", () => {
  const newest = { id: "ms_new", thread_id: "ms_root", repository_id: "rp_iris", sender_account_id: "ca_anna", sender_username: "anna", sender_display_name: "Anna" };
  const shared = { id: newest.id, thread_id: newest.thread_id, sender: "human" };

  async function arrive(change: Partial<Overview>, kinds: string[] = ["mail_to_you"]) {
    await screen.findByRole("button", { name: /Lunch/ });
    hub.overview = { ...hub.overview, ...change };
    act(() => kinds.forEach((kind, index) => onFrame({ cursor: index + 2, kind })));
  }

  function listen(mode = "on") {
    window.localStorage.setItem(soundPreferenceKey, mode);
    return vi.spyOn(sounds, "playNotificationTone").mockImplementation(() => {});
  }

  // A second tone would wait out the gap between tones.
  async function passToneGap() {
    await act(() => new Promise((resolve) => setTimeout(resolve, toneGlobalGapMs + 100)));
  }

  it("keeps a person's name apart from the banner's own words", async () => {
    const name = "Anna \u202e";
    open();
    await arrive({ unread_to_you: 1, newest_to_you: { ...newest, sender_display_name: name } });
    const banner = await screen.findByRole("status");
    const isolated = () => [...banner.querySelectorAll("bdi")].map((node) => node.textContent);
    expect(isolated()).toEqual([name]);
    hub.overview = { ...hub.overview, unread_to_you: 2, newest_to_you: { ...newest, id: "ms_connector", sender_display_name: name, sender_connector: "Assistant" } };
    act(() => onFrame({ cursor: 9, kind: "mail_to_you" }));
    await waitFor(() => expect(isolated()).toEqual([name, "Assistant"]));
  });

  it("names the sender, plays one tone, and opens the thread in its repository", async () => {
    const play = listen();
    const user = userEvent.setup();
    open();
    await arrive({ unread_to_you: 1, newest_to_you: newest });
    const banner = await screen.findByRole("status");
    expect(banner).toHaveTextContent("To you: Anna wrote");
    expect(play.mock.calls).toEqual([["chime"]]);
    await user.click(within(banner).getByRole("button", { name: "Open the conversation" }));
    expect(await screen.findByRole("heading", { name: "Lunch" })).toBeVisible();
    expect(screen.getByRole("combobox", { name: "Repository" })).toHaveValue("rp_iris");
  });

  it("alerts once for mail that also went to the shared address", async () => {
    const play = listen();
    open();
    await arrive({
      unread_to_you: 1, newest_to_you: newest, human_unread: 1, newest_mail: shared,
    }, ["mail_to_you", "person_mail", "visible_mail", "changed"]);
    const banner = await screen.findByRole("status");
    await waitFor(() => expect(screen.getByRole("button", { name: "My messages1" })).toBeVisible());
    expect(banner).toHaveTextContent(/^To you: Anna wroteOpen the conversation$/);
    expect(play).toHaveBeenCalledTimes(1);
    await passToneGap();
    expect(play).toHaveBeenCalledTimes(1);
  });

  it("keeps a shared alert for several messages even when the latest also names the reader", async () => {
    const play = listen();
    open();
    await arrive({ unread_to_you: 1, newest_to_you: newest, human_unread: 2, newest_mail: shared });
    const banner = await screen.findByRole("status");
    expect(banner).toHaveTextContent("To you: Anna wrote");
    expect(banner).toHaveTextContent("human wrote, 2 new");
    await passToneGap();
    expect(play.mock.calls).toEqual([["chime"]]);
  });

  it.each([
    ["another conversation", { id: "ms_else", thread_id: "ms_else" }],
    ["another message in the same conversation", { id: "ms_reply", thread_id: "ms_root" }],
    ["an older hub without message IDs", { thread_id: "ms_root" }],
  ])("keeps both alerts for %s", async (_case, message) => {
    listen();
    open();
    await arrive({ unread_to_you: 1, newest_to_you: newest, human_unread: 1, newest_mail: { ...message, sender: "claude-host" } });
    const banner = await screen.findByRole("status");
    expect(banner).toHaveTextContent("To you: Anna wrote");
    expect(banner).toHaveTextContent("claude-host wrote");
    expect(within(banner).getAllByRole("button", { name: "Open the conversation" })).toHaveLength(2);
  });

  it("replaces a shared alert for the same message when the personal alert arrives later", async () => {
    const play = listen();
    open();
    await screen.findByRole("button", { name: /Lunch/ });
    const answers: ((overview: Overview) => void)[] = [];
    server.use(http.get("*/v1/ui/overview", () => new Promise<Response>((resolve) => answers.push((overview) => resolve(HttpResponse.json(overview))))));
    act(() => onFrame({ cursor: 2, kind: "changed" }));
    await waitFor(() => expect(answers).toHaveLength(1));
    act(() => onFrame({ cursor: 3, kind: "mail_to_you" }));
    await waitFor(() => expect(answers).toHaveLength(2));
    const both = { ...hub.overview, unread_to_you: 1, newest_to_you: newest, human_unread: 1, newest_mail: shared };
    act(() => answers[0]!(both));
    expect(await screen.findByRole("status")).toHaveTextContent(/^human wroteOpen the conversation$/);
    expect(play.mock.calls).toEqual([["chime"]]);
    // Let the sender gap expire. Only the matching ID can prevent a second tone now.
    vi.spyOn(Date, "now").mockReturnValue(Date.now() + toneSenderGapMs + 1);
    act(() => answers[1]!(both));
    expect(await screen.findByText(/To you:/)).toBeVisible();
    expect(screen.getByRole("status")).toHaveTextContent(/^To you: Anna wroteOpen the conversation$/);
    expect(play.mock.calls).toEqual([["chime"]]);
  });

  it("keeps shared mail that arrives later in the same conversation as personal mail", async () => {
    listen();
    open();
    await arrive({ unread_to_you: 1, newest_to_you: newest });
    expect(await screen.findByRole("status")).toHaveTextContent(/^To you: Anna wroteOpen the conversation$/);
    await arrive({ human_unread: 1, newest_mail: { ...shared, id: "ms_reply", sender: "claude-host" } }, ["person_mail"]);
    await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("claude-host wrote"));
    expect(screen.getByRole("status")).toHaveTextContent("To you: Anna wrote");
  });

  it("gives people with the same display name separate tones and throttles a repeat from one of them", async () => {
    const play = listen();
    vi.spyOn(Date, "now").mockReturnValue(Date.now());
    open();
    await arrive({ unread_to_you: 1, newest_to_you: newest });
    await waitFor(() => expect(play.mock.calls).toEqual([["chime"]]));
    await arrive({ unread_to_you: 2, newest_to_you: { ...newest, id: "ms_repeat" } });
    expect(await screen.findByRole("button", { name: "Mail to you2" })).toBeVisible();
    await passToneGap();
    expect(play.mock.calls).toEqual([["chime"]]);
    await arrive({ unread_to_you: 3, newest_to_you: { ...newest, id: "ms_other_person", sender_account_id: "ca_other", sender_username: "other" } });
    expect(await screen.findByRole("button", { name: "Mail to you3" })).toBeVisible();
    await passToneGap();
    expect(play.mock.calls).toEqual([["chime"], ["chime"]]);
  });

  it("leaves the tone to the sound for every message, which hears this one too", async () => {
    const play = listen("all");
    hub.overview.visible_mail = 0;
    open();
    await arrive({
      unread_to_you: 1, newest_to_you: newest, visible_mail: 1, recent_mail: [{ id: "ms_new", thread_id: "ms_root", sender: "human" }],
    }, ["mail_to_you", "visible_mail"]);
    expect(await screen.findByRole("status")).toHaveTextContent("To you: Anna wrote");
    await waitFor(() => expect(play).toHaveBeenCalledTimes(1));
    await passToneGap();
    expect(play).toHaveBeenCalledTimes(1);
  });

  it("stays silent with sound off, and shows the assistant it came through", async () => {
    const play = listen("off");
    open();
    await arrive({ unread_to_you: 1, newest_to_you: { ...newest, sender_display_name: "", sender_connector: "ChatGPT" } });
    expect(await screen.findByRole("status")).toHaveTextContent("To you: anna via ChatGPT wrote");
    expect(play).not.toHaveBeenCalled();
  });

  it("does not announce old mail shown again when access returns", async () => {
    const play = listen();
    open();
    await arrive({ unread_to_you: 3, newest_to_you: newest }, ["changed"]);
    expect(await screen.findByRole("button", { name: "Mail to you3" })).toBeVisible();
    expect(screen.queryByRole("status")).toBeNull();
    expect(play).not.toHaveBeenCalled();
  });

  it("announces nothing when the mail was read elsewhere first", async () => {
    listen();
    open();
    await arrive({ unread_to_you: 0, agents: [] });
    expect(await screen.findByText("Active agents")).toBeVisible();
    await waitFor(() => expect(screen.getByRole("button", { name: "Fleet0" })).toBeVisible());
    expect(screen.queryByRole("status")).toBeNull();
    // A later refresh does not announce it either.
    await arrive({ unread_to_you: 1, newest_to_you: newest }, ["changed"]);
    expect(await screen.findByRole("button", { name: "Mail to you1" })).toBeVisible();
    expect(screen.queryByRole("status")).toBeNull();
  });

  it("waits for an overview asked for after the frame", async () => {
    listen();
    open();
    await screen.findByRole("button", { name: /Lunch/ });
    const answers: ((overview: Overview) => void)[] = [];
    server.use(http.get("*/v1/ui/overview", () => new Promise<Response>((resolve) => answers.push((overview) => resolve(HttpResponse.json(overview))))));
    act(() => onFrame({ cursor: 2, kind: "changed" }));
    await waitFor(() => expect(answers).toHaveLength(1));
    act(() => onFrame({ cursor: 3, kind: "mail_to_you" }));
    await waitFor(() => expect(answers).toHaveLength(2));
    // The first was asked for before the mail came, so it cannot show it.
    act(() => answers[0]!({ ...hub.overview, human_unread: 0, agents: [], newest_to_you: { ...newest, sender_display_name: "Older" }, unread_to_you: 1 }));
    expect(await screen.findByRole("button", { name: "Fleet0" })).toBeVisible();
    expect(screen.queryByRole("status")).toBeNull();
    act(() => answers[1]!({ ...hub.overview, unread_to_you: 2, newest_to_you: newest }));
    expect(await screen.findByRole("status")).toHaveTextContent("To you: Anna wrote");
  });

  it("announces the newest mail when its overview lands before the older one's effects ran", async () => {
    listen();
    open();
    await screen.findByRole("button", { name: /Lunch/ });
    // These answers need no task of their own, so the second can land between React's commit of the
    // first and the effects of that commit.
    const realFetch = globalThis.fetch;
    const answers: ((overview: Overview) => void)[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => new URL(String(input)).pathname === "/v1/ui/overview"
      ? new Promise((resolve) => answers.push((overview) => resolve({ ok: true, json: () => Promise.resolve(overview) } as Response)))
      : realFetch(input, init));
    act(() => onFrame({ cursor: 2, kind: "changed" }));
    await waitFor(() => expect(answers).toHaveLength(1));
    act(() => onFrame({ cursor: 3, kind: "mail_to_you" }));
    await waitFor(() => expect(answers).toHaveLength(2));
    const sharedMail = { human_unread: 1, newest_mail: shared };
    const committed = new MutationObserver(() => {
      if (screen.queryByRole("button", { name: "Fleet0" }) === null) return;
      committed.disconnect();
      answers[1]!({ ...hub.overview, ...sharedMail, unread_to_you: 2, newest_to_you: newest });
    });
    committed.observe(document.body, { childList: true, characterData: true, subtree: true });
    answers[0]!({ ...hub.overview, ...sharedMail, agents: [], newest_to_you: { ...newest, id: "ms_older", sender_display_name: "Older" }, unread_to_you: 1 });
    expect(await screen.findByText(/To you:/)).toBeVisible();
    expect(screen.getByRole("status")).toHaveTextContent(/^To you: Anna wroteOpen the conversation$/);
  });
});
