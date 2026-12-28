import { act, render, renderHook, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { describe, expect, it, vi } from "vitest";

import { App } from "./App";
import type { Agent, OutgoingMessage, Overview, Repository, ThreadMessage, WatchFrame } from "./api";
import { reviewAndSend } from "./test/send";
import { agentsRoute, operatorSession, server, sessionOverview, threadDetail } from "./test/server";
import { useChosenAgents } from "./useChosenAgents";

function ended(id: string, name: string, change: Partial<Agent> = {}): Agent {
  return { ...sessionOverview.agents[0]!, id, name, state: "ended", unread: 0, ...change };
}

/** A hub with one active agent and three inactive ones. A page holds two, so only a search finds the third. */
function startHub(role: "operator" | "member") {
  const asked: URLSearchParams[] = [];
  const hub = {
    agents: [ended("ag_claude", "claude-host", { state: "active" }), ended("ag_one", "codex-one"), ended("ag_two", "codex-two"), ended("ag_old", "old-archive")],
    repositories: [
      { id: "rp_iris", name: "iris", alias_count: 0, console_access: "rw" },
      { id: "rp_other", name: "other", alias_count: 0, console_access: role === "member" ? "ro" : "rw" },
    ] satisfies Repository[],
    /** What the messages of the conversation differ in from the one of the fixture. */
    messages: [{}] as Partial<ThreadMessage>[],
    sent: [] as OutgoingMessage[],
    /** What the console asked about agents by their ID. */
    questions: () => asked.filter((query) => query.has("id")).map((query) => decodeURIComponent(String(query))),
    /** Holds back the answers to these questions from now on, until the returned function lets them go. */
    hold: () => {
      let release = () => {};
      answering = new Promise((resolve) => { release = resolve; });
      return () => release();
    },
    change: (id: string, change: Partial<Agent>) => {
      hub.agents = hub.agents.map((agent) => agent.id === id ? { ...agent, ...change } : agent);
    },
    forget: (id: string) => {
      hub.agents = hub.agents.filter((agent) => agent.id !== id);
    },
    failing: false,
  };
  let answering: Promise<void> = Promise.resolve();
  server.use(
    http.get("*/v1/ui/session", () => HttpResponse.json({ ...operatorSession, account: { ...operatorSession.account, role } })),
    http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      repositories: hub.repositories,
      agents: hub.agents.filter((agent) => agent.state === "active"),
      agent_count: hub.agents.length,
      hidden_agents: hub.agents.filter((agent) => agent.state !== "active").length,
    } satisfies Overview)),
    http.get("*/v1/ui/agents", ({ request }) => {
      const query = new URL(request.url).searchParams;
      if (!hub.failing || !query.has("id")) {
        return undefined;
      }
      asked.push(query);
      return new HttpResponse(null, { status: 500 });
    }),
    agentsRoute(async (query) => {
      if (query.has("id")) {
        await answering;
      }
      return hub.agents;
    }, asked, 2),
    http.get("*/v1/ui/threads/ms_root", () => HttpResponse.json({
      ...threadDetail,
      messages: hub.messages.map((change) => ({ ...threadDetail.messages[0]!, repository_id: "rp_iris", ...change })),
    })),
    http.post("*/v1/ui/messages", async ({ request }) => {
      hub.sent.push(await request.json() as OutgoingMessage);
      return new HttpResponse(null, { status: 204 });
    }),
  );
  return hub;
}

async function openConsole(role: "operator" | "member" = "operator") {
  const hub = startHub(role);
  const user = userEvent.setup({ delay: null });
  let onFrame: (frame: WatchFrame) => void = () => {};
  let cursor = 0;
  render(<App connect={(frame) => { onFrame = frame; return () => {}; }} />);
  const newMessage = await screen.findByRole("button", { name: "+ New message" });
  return {
    hub,
    user,
    newMessage,
    /** The hub reports mail to a person, and the console reads the overview at once. */
    refresh: () => act(() => onFrame({ cursor: ++cursor, kind: "person_mail" })),
  };
}

/** Time for a question that should not come, or for an answer that should change nothing. */
const settle = () => act(() => new Promise((resolve) => setTimeout(resolve, 30)));

type Form = ReturnType<typeof within>;

async function openCompose(user: ReturnType<typeof userEvent.setup>, newMessage: HTMLElement): Promise<Form> {
  await user.click(newMessage);
  const compose = within(document.getElementById("compose")!);
  await user.click(compose.getByRole("textbox", { name: "Subject" }));
  await user.paste("A question");
  await user.click(compose.getByRole("textbox", { name: "Message" }));
  await user.paste("Are you there?");
  return compose;
}

const option = (form: Form, name: string) => form.getByRole("checkbox", { name: new RegExp(name) });
const includeInactive = (form: Form) => form.getByRole("checkbox", { name: "Include inactive agents" });
const findRecipients = (form: Form) => form.getByRole("searchbox", { name: "Find recipients" });

/** Finds an agent that no loaded page lists, chooses it and clears the search again. */
async function chooseBySearch(user: ReturnType<typeof userEvent.setup>, form: Form, name: string) {
  await user.click(includeInactive(form));
  await form.findByRole("checkbox", { name: /codex-two/ });
  await user.type(findRecipients(form), name);
  await user.click(await form.findByRole("checkbox", { name: new RegExp(name) }));
  await user.clear(findRecipients(form));
}

function expectChosen(form: Form, name: string) {
  expect(option(form, name)).toBeChecked();
  expect(form.queryByRole("alert")).toBeNull();
  expect(form.getByRole("button", { name: "Review" })).toBeEnabled();
}

describe("chosen recipients", () => {
  it("keeps a recipient that only a search has found, and sends to it", async () => {
    const { hub, user, newMessage } = await openConsole();
    const compose = await openCompose(user, newMessage);
    await chooseBySearch(user, compose, "old-archive");
    expectChosen(compose, "old-archive");
    await user.click(includeInactive(compose));
    expect(compose.queryByRole("checkbox", { name: /codex-two/ })).toBeNull();
    expectChosen(compose, "old-archive");

    await user.click(compose.getByRole("button", { name: "Review" }));
    expect(compose.getByText("old-archive (ag_old)")).toBeVisible();
    await user.click(compose.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(hub.sent).toHaveLength(1));
    expect(hub.sent[0]).toMatchObject({ to: ["ag_old"] });
    expect(hub.questions()).toEqual(["id=ag_old&limit=100"]);
  });

  it("changes nothing on the screen while the first answer is on its way", async () => {
    const { hub, user, newMessage, refresh } = await openConsole();
    const compose = await openCompose(user, newMessage);
    await user.click(option(compose, "^human"));
    await user.click(option(compose, "claude-host"));
    const review = compose.getByRole("button", { name: "Review" });
    review.focus();
    // The overview lists the agent and the mailbox is always there, so there is nothing to ask.
    expect(hub.questions()).toEqual([]);

    const release = hub.hold();
    hub.change("ag_claude", { state: "ended", label: "Night shift" });
    refresh();
    await waitFor(() => expect(hub.questions()).toEqual(["id=ag_claude&limit=100"]));
    expectChosen(compose, "claude-host");
    expect(compose.queryByText("Night shift")).toBeNull();
    expect(review).toHaveFocus();

    release();
    expect(await compose.findByText("Night shift")).toBeVisible();
    expectChosen(compose, "claude-host");
    expect(review).toHaveFocus();
  });

  it("leaves the focus on Send when the recipient's session ends during the review", async () => {
    const { hub, user, newMessage, refresh } = await openConsole();
    const compose = await openCompose(user, newMessage);
    await user.click(option(compose, "claude-host"));
    await user.click(compose.getByRole("button", { name: "Review" }));
    const send = compose.getByRole("button", { name: "Send" });
    send.focus();

    const release = hub.hold();
    hub.change("ag_claude", { state: "ended", label: "Night shift" });
    refresh();
    await waitFor(() => expect(hub.questions()).toHaveLength(1));
    expect(send).toHaveFocus();
    release();
    expect(await compose.findByText("Night shift")).toBeVisible();
    expect(send).toHaveFocus();
    await user.keyboard("{Enter}");
    await waitFor(() => expect(hub.sent).toHaveLength(1));
    expect(hub.sent[0]).toMatchObject({ to: ["ag_claude"] });
  });

  it("keeps the first recipient when the second is chosen before the answer about the first", async () => {
    const { hub, user, newMessage } = await openConsole();
    const compose = await openCompose(user, newMessage);
    const release = hub.hold();
    await chooseBySearch(user, compose, "old-archive");
    expectChosen(compose, "old-archive");
    await user.click(await compose.findByRole("checkbox", { name: /codex-two/ }));
    await waitFor(() => expect(hub.questions()).toEqual(["id=ag_old&limit=100", "id=ag_old,ag_two&limit=100"]));
    // The first question has ended without an answer, which is no failure.
    await settle();
    expectChosen(compose, "old-archive");
    expectChosen(compose, "codex-two");
    hub.change("ag_old", { label: "Archive of 2026" });
    release();
    expect(await compose.findByText("Archive of 2026")).toBeVisible();
    expectChosen(compose, "old-archive");
    expectChosen(compose, "codex-two");
  });

  it("says that a recipient is gone even though a loaded page still lists it", async () => {
    const { hub, user, newMessage, refresh } = await openConsole();
    const compose = await openCompose(user, newMessage);
    await user.click(includeInactive(compose));
    await user.click(await compose.findByRole("checkbox", { name: /codex-one/ }));
    expectChosen(compose, "codex-one");

    hub.forget("ag_one");
    refresh();
    expect(await compose.findByRole("alert")).toHaveTextContent("ag_one");
    expect(compose.queryByRole("checkbox", { name: /codex-one/ })).toBeNull();
    expect(option(compose, "codex-two")).toBeVisible();
    expect(compose.getByRole("button", { name: "Review" })).toBeDisabled();
  });

  it("does not take a recipient that is gone from an old page when it is chosen again", async () => {
    const { hub, user, newMessage, refresh } = await openConsole();
    const compose = await openCompose(user, newMessage);
    await user.click(includeInactive(compose));
    await user.click(await compose.findByRole("checkbox", { name: /codex-one/ }));
    hub.forget("ag_one");
    refresh();
    await compose.findByRole("alert");

    await user.click(compose.getByRole("button", { name: "Clear selection" }));
    hub.change("ag_two", { label: "Night shift" });
    await user.click(option(compose, "codex-two"));
    expect(await compose.findByText("Night shift")).toBeVisible();
    const release = hub.hold();
    await user.click(option(compose, "codex-one"));
    expect(compose.getByRole("alert")).toHaveTextContent("ag_one");
    expect(compose.getByRole("button", { name: "Review" })).toBeDisabled();
    // The hub is asked again, and has the agent again.
    hub.agents = [...hub.agents, ended("ag_one", "codex-one")];
    release();
    expect(await compose.findByRole("checkbox", { name: /codex-one/ })).toBeChecked();
    expectChosen(compose, "codex-one");
  });

  it("shows a recipient under the repository that its own was merged into", async () => {
    const { hub, user, newMessage, refresh } = await openConsole();
    const compose = await openCompose(user, newMessage);
    await chooseBySearch(user, compose, "old-archive");

    hub.change("ag_old", { repository_id: "rp_other" });
    refresh();
    const group = await compose.findByRole("group", { name: "other 1 / 1" });
    expect(within(group).getByRole("checkbox", { name: /old-archive/ })).toBeChecked();
    expectChosen(compose, "old-archive");
  });

  it("does not let a member send to a recipient that moved to a repository where they only read", async () => {
    const { hub, user, newMessage, refresh } = await openConsole("member");
    const compose = await openCompose(user, newMessage);
    await chooseBySearch(user, compose, "old-archive");
    expectChosen(compose, "old-archive");

    hub.change("ag_old", { repository_id: "rp_other" });
    refresh();
    expect(await compose.findByRole("alert")).toHaveTextContent("ag_old");
    expect(compose.getByRole("button", { name: "Review" })).toBeDisabled();
  });

  it("keeps a recipient for the form alone while other views are open", async () => {
    const { hub, user, newMessage, refresh } = await openConsole();
    const compose = await openCompose(user, newMessage);
    await chooseBySearch(user, compose, "old-archive");
    await waitFor(() => expect(hub.questions()).toHaveLength(1));

    await user.click(screen.getByRole("button", { name: /^Fleet/ }));
    await user.click(document.getElementById("iris-fleet-show-inactive")!);
    const fleet = within(screen.getByRole("region", { name: "Agents" }));
    expect(await fleet.findByText("codex-two")).toBeVisible();
    hub.change("ag_claude", { label: "Night shift" });
    refresh();
    expect(await fleet.findByText("Night shift")).toBeVisible();
    await settle();
    expect(fleet.queryByText("old-archive")).toBeNull();
    await user.click(screen.getByRole("button", { name: /^All activity/ }));
    const filter = within(await screen.findByRole("combobox", { name: "Agent" }));
    expect(filter.getByRole("option", { name: "codex-two" })).toBeInTheDocument();
    expect(filter.queryByRole("option", { name: "old-archive" })).toBeNull();
    expect(hub.questions()).toHaveLength(1);

    // The form is back with what the hub last said, and that holds even if the next question fails.
    hub.failing = true;
    await user.click(newMessage);
    expectChosen(compose, "old-archive");
    await waitFor(() => expect(hub.questions()).toHaveLength(2));
    await settle();
    expectChosen(compose, "old-archive");
  });

  it("raises no alert about a recipient before the hub has said anything about it", async () => {
    const { hub, user, newMessage } = await openConsole();
    const compose = await openCompose(user, newMessage);
    const release = hub.hold();
    await chooseBySearch(user, compose, "old-archive");
    await user.click(screen.getByRole("button", { name: /^Fleet/ }));
    await user.click(newMessage);
    await waitFor(() => expect(hub.questions()).toHaveLength(2));
    expect(compose.queryByRole("checkbox", { name: /old-archive/ })).toBeNull();
    expect(compose.queryByRole("alert")).toBeNull();
    expect(compose.getByRole("button", { name: "Review" })).toBeDisabled();
    release();
    expect(await compose.findByRole("checkbox", { name: /old-archive/ })).toBeChecked();
    expectChosen(compose, "old-archive");
  });

  it("keeps an earlier answer when a question fails, and raises the alert only without one", async () => {
    const { hub, user, newMessage, refresh } = await openConsole();
    const compose = await openCompose(user, newMessage);
    await user.click(includeInactive(compose));
    await compose.findByRole("checkbox", { name: /codex-two/ });
    await user.type(findRecipients(compose), "old-archive");
    const found = await compose.findByRole("checkbox", { name: /old-archive/ });
    hub.failing = true;
    await user.click(found);
    // The page of the search still lists it.
    expectChosen(compose, "old-archive");
    await user.clear(findRecipients(compose));
    expect(await compose.findByRole("alert")).toHaveTextContent("ag_old");
    expect(compose.getByRole("button", { name: "Review" })).toBeDisabled();

    hub.failing = false;
    refresh();
    expect(await compose.findByRole("checkbox", { name: /old-archive/ })).toBeChecked();
    expectChosen(compose, "old-archive");

    hub.failing = true;
    hub.agents = [...hub.agents, ended("ag_new", "newcomer", { state: "active" })];
    const before = hub.questions().length;
    refresh();
    expect(await compose.findByRole("checkbox", { name: /newcomer/ })).toBeVisible();
    await waitFor(() => expect(hub.questions()).toHaveLength(before + 1));
    await settle();
    expectChosen(compose, "old-archive");
  });

  it("behaves as before with a hub that ignores the question", async () => {
    const { hub, user, newMessage } = await openConsole();
    const compose = await openCompose(user, newMessage);
    server.use(http.get("*/v1/ui/agents", ({ request }) => {
      const prefix = new URL(request.url).searchParams.get("name_prefix") ?? "";
      return HttpResponse.json({ as_of: "2026-11-06T10:00:00Z", agents: hub.agents.filter((agent) => agent.name.startsWith(prefix) && agent.state !== "active").slice(0, 2), next: "2" });
    }));
    await chooseBySearch(user, compose, "old-archive");
    expect(await compose.findByRole("alert")).toHaveTextContent("ag_old");

    await user.click(compose.getByRole("button", { name: "Clear selection" }));
    await user.click(option(compose, "codex-one"));
    await settle();
    expectChosen(compose, "codex-one");
  });

  it("keeps the recipient of a member's reply whose session ends while they write", async () => {
    const { hub, user, refresh } = await openConsole("member");
    await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
    const reply = within((await screen.findByRole("heading", { name: "Reply" })).closest("form")!);
    await user.click(reply.getByRole("textbox", { name: "Message" }));
    await user.paste("Thank you.");
    expectChosen(reply, "claude-host");

    const release = hub.hold();
    hub.change("ag_claude", { state: "ended", label: "Night shift" });
    refresh();
    await waitFor(() => expect(hub.questions()).toEqual(["id=ag_claude&limit=100"]));
    expectChosen(reply, "claude-host");
    release();
    expect(await reply.findByText("Night shift")).toBeVisible();
    expectChosen(reply, "claude-host");
    await reviewAndSend(user, reply, "Reply");
    await waitFor(() => expect(hub.sent).toHaveLength(1));
    expect(hub.sent[0]).toMatchObject({ to: ["ag_claude"], reply_to: "ms_root", body: "Thank you." });
  });

  describe("a member's reply to an agent whose session has ended", () => {
    const openReply = async (messages: Partial<ThreadMessage>[], prepare: (hub: ReturnType<typeof startHub>) => void = () => {}) => {
      const console = await openConsole("member");
      console.hub.messages = messages;
      prepare(console.hub);
      await console.user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
      return { ...console, reply: within((await screen.findByRole("heading", { name: "Reply" })).closest("form")!) };
    };
    const codexOne = [{ sender: "codex-one", sender_id: "ag_one" }];

    it("goes to them, though no list has them", async () => {
      const { hub, user, reply } = await openReply(codexOne);
      expect(await reply.findByRole("checkbox", { name: /^codex-one/ })).toBeChecked();
      await user.click(reply.getByRole("textbox", { name: "Message" }));
      await user.paste("Thank you.");
      expectChosen(reply, "codex-one");
      await reviewAndSend(user, reply, "Reply");
      await waitFor(() => expect(hub.sent).toHaveLength(1));
      expect(hub.sent[0]).toMatchObject({ to: ["ag_one"], reply_to: "ms_root", body: "Thank you." });
    });

    it("goes to them after one's own message to them, not to the agent that wrote before", async () => {
      const { hub, user, reply } = await openReply([
        {},
        {
          id: "ms_mine", sender: "human", sender_id: undefined, sender_account_id: "ca_operator",
          recipients: [{ name: "codex-one", id: "ag_one", state: "acked" }, { name: "codex-two", id: "ag_two", state: "acked", duplicate_of: "codex-one" }],
        },
      ]);
      expect(await reply.findByRole("checkbox", { name: /^codex-one/ })).toBeChecked();
      await user.click(reply.getByRole("textbox", { name: "Message" }));
      await user.paste("And one more thing.");
      expectChosen(reply, "codex-one");
      await reviewAndSend(user, reply, "Reply");
      await waitFor(() => expect(hub.sent).toHaveLength(1));
      expect(hub.sent[0]).toMatchObject({ to: ["ag_one"], reply_to: "ms_mine" });
    });

    it.each([["before the first word", ""], ["after it", "Thank you."]])("isn't written anew by an answer, a page of agents or an overview, %s", async (_, typed) => {
      const { hub, user, refresh, reply } = await openReply(codexOne);
      await reply.findByRole("checkbox", { name: /^codex-one/ });
      const message = reply.getByRole("textbox", { name: "Message" });
      if (typed !== "") {
        await user.click(message);
        await user.paste(typed);
      }
      // Every new draft gets a key of its own.
      const newKey = vi.spyOn(crypto, "randomUUID");
      hub.change("ag_one", { label: "Night shift" });
      refresh();
      expect(await reply.findByText("Night shift")).toBeVisible();
      await user.click(includeInactive(reply));
      await reply.findByRole("checkbox", { name: /^codex-two/ });
      // The agent starts a session. The overview lists them from then on, so the hub isn't asked again.
      hub.change("ag_one", { state: "active", label: "Day shift" });
      refresh();
      expect(await reply.findByText("Day shift")).toBeVisible();
      await settle();
      expect(newKey).not.toHaveBeenCalled();
      newKey.mockRestore();
      expect(message).toHaveValue(typed);
      expect(option(reply, "codex-one")).toBeChecked();
      expect(reply.queryByRole("alert")).toBeNull();
      expect(hub.questions()).toEqual(["id=ag_one&limit=100", "id=ag_one&limit=100"]);
    });

    it("keeps what is typed while the hub looks for them", async () => {
      let release = () => {};
      const { hub, user, reply } = await openReply(codexOne, (hub) => { release = hub.hold(); });
      await waitFor(() => expect(hub.questions()).toEqual(["id=ag_one&limit=100"]));
      const message = reply.getByRole("textbox", { name: "Message" });
      await user.click(message);
      await user.paste("Thank");
      expect(reply.queryByRole("alert")).toBeNull();
      expect(reply.getByRole("button", { name: "Review" })).toBeDisabled();
      release();
      expect(await reply.findByRole("checkbox", { name: /^codex-one/ })).toBeChecked();
      await user.paste(" you.");
      await reviewAndSend(user, reply, "Reply");
      await waitFor(() => expect(hub.sent).toHaveLength(1));
      expect(hub.sent[0]).toMatchObject({ to: ["ag_one"], body: "Thank you." });
    });

    it("names an agent to whom this account can't write", async () => {
      const { reply } = await openReply([{ sender: "codex-two", sender_id: "ag_two" }], (hub) => hub.change("ag_two", { repository_id: "rp_other" }));
      expect(await reply.findByRole("alert")).toHaveTextContent("codex-two (ag_two)");
      expect(reply.getByRole("button", { name: "Review" })).toBeDisabled();
    });
  });
});

describe("useChosenAgents", () => {
  const crowd = Array.from({ length: 150 }, (_, index) => ended(`ag_${index}`, `crowd-${index}`));
  const idsOf = (agents: Agent[]) => agents.map((agent) => agent.id);

  it("asks for 100 agents at a time", async () => {
    const asked: URLSearchParams[] = [];
    server.use(agentsRoute(() => crowd, asked));
    // More than the page of 50 that the hub sends to a question without a limit.
    const { result, rerender } = renderHook(({ count }) => useChosenAgents(idsOf(crowd.slice(0, count)), [], [], 1), { initialProps: { count: 60 } });
    await waitFor(() => expect(result.current.agents).toHaveLength(60));
    rerender({ count: 150 });
    await waitFor(() => expect(result.current.agents).toHaveLength(150));
    expect(result.current.awaited).toEqual([]);
    expect(asked.map((query) => query.get("id")!.split(",").length)).toEqual([60, 100, 50]);
  });

  it("does not take the first agents of a hub that ignores the IDs for an answer", async () => {
    // Its first 100 agents are all among the chosen ones. The other 50 are still there.
    let answers = 0;
    server.use(http.get("*/v1/ui/agents", () => {
      answers++;
      return HttpResponse.json({ as_of: "2026-11-06T10:00:00Z", agents: crowd.slice(0, 100), next: "100" });
    }));
    const { result } = renderHook(() => useChosenAgents(idsOf(crowd), crowd, [], 1));
    await waitFor(() => expect(answers).toBe(2));
    await settle();
    expect(idsOf(result.current.agents)).toEqual(idsOf(crowd));
    expect(result.current.awaited).toEqual([]);
  });
});
