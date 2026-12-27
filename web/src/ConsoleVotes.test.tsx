import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { beforeEach, describe, expect, it } from "vitest";

import { App } from "./App";
import type { ListedVote, Overview, ThreadSummary, WatchFrame } from "./api";
import { operatorSession, server, sessionOverview, threadDetail, threadsPage } from "./test/server";

const vote: ListedVote = {
  vote_id: "ms_root", thread_id: "ms_root", subject: "Release tonight?", asked_at: "2026-11-06T10:00:00Z", repository_id: "rp_iris",
  options: ["Yes", "No"], counts: [1, 0], ballots: [], voted: 1, voters: 2, closed: false, closes_at: "2026-11-06T12:00:00Z",
};

// The hub of one test. Tests change its fields; every request reads them anew.
let hub: { overview: Overview; rows: ThreadSummary[]; votes: ListedVote[]; listed: URLSearchParams[]; readVotes: number };
let onFrame: (frame: WatchFrame) => void;

beforeEach(() => {
  hub = { overview: { ...sessionOverview, unread_to_you: 0, open_votes: 1 }, rows: threadsPage.threads, votes: [vote], listed: [], readVotes: 0 };
  server.use(
    http.get("*/v1/ui/overview", () => HttpResponse.json(hub.overview)),
    http.get("*/v1/ui/threads", ({ request }) => {
      hub.listed.push(new URL(request.url).searchParams);
      return HttpResponse.json({ threads: hub.rows });
    }),
    http.get("*/v1/ui/votes", () => {
      hub.readVotes++;
      return HttpResponse.json({ votes: hub.votes, next: "" });
    }),
  );
});

function open(hash = "") {
  window.history.replaceState(null, "", `/${hash}`);
  return render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={0} />);
}

function signInAsMember() {
  server.use(http.get("*/v1/ui/session", () => HttpResponse.json({ ...operatorSession, account: { ...operatorSession.account, role: "member" } })));
}

const hashIs = (hash: string) => waitFor(() => expect(window.location.hash).toBe(hash));
const navigation = () => within(screen.getByRole("navigation"));

describe("the page of votes", () => {
  it("counts the open votes in the menu and reads the list only once it is chosen", async () => {
    const user = userEvent.setup();
    open();
    const item = await screen.findByRole("button", { name: "Votes1" });
    expect(hub.readVotes).toBe(0);
    await user.click(item);
    expect(item).toHaveAttribute("aria-current", "page");
    await hashIs("#/votes");
    expect(screen.getByRole("heading", { level: 1, name: "Votes" })).toBeVisible();
    expect(screen.getByText("Iris only counts. The result decides nothing by itself.")).toBeVisible();
    expect(await screen.findByRole("button", { name: "Release tonight?" })).toBeVisible();

    hub.overview = { ...hub.overview, open_votes: 0 };
    hub.votes = [{ ...vote, closed: true, leading: [1] }];
    act(() => onFrame({ cursor: 2, kind: "changed" }));
    expect(await screen.findByRole("button", { name: "Votes0" })).toBeVisible();
    expect(await screen.findByText("Closed")).toBeVisible();
  });

  it("opens from its address", async () => {
    open("#/votes");
    expect(await screen.findByRole("heading", { level: 1, name: "Votes" })).toBeVisible();
    expect(await screen.findByRole("button", { name: "Release tonight?" })).toBeVisible();
    await hashIs("#/votes");
  });

  it("opens an operator's vote among all activity, whatever the mailbox showed before", async () => {
    const user = userEvent.setup();
    open("#/messages?repository_id=rp_iris&to_you=1");
    await user.click(await screen.findByRole("button", { name: "Votes1" }));
    await user.click(await screen.findByRole("button", { name: "Release tonight?" }));
    expect(await screen.findByRole("heading", { name: "Rollout check" })).toBeVisible();
    await hashIs("#/activity/thread/ms_root");
    expect(navigation().getByRole("button", { name: "All activity" })).toHaveAttribute("aria-current", "page");
    expect(screen.getByRole("combobox", { name: "Repository" })).toHaveValue("");
    await waitFor(() => expect(hub.listed.at(-1)!.has("agent")).toBe(false));
    expect(hub.listed.at(-1)!.has("to_you")).toBe(false);
    act(() => window.history.back());
    expect(await screen.findByRole("heading", { level: 1, name: "Votes" })).toBeVisible();
  });

  it("reads a vote's conversation anew when it was open in one repository's view", async () => {
    // That view leaves out the messages of others, so it must not stand in for the whole conversation.
    let answer = () => {};
    const held = new Promise<void>((resolve) => { answer = resolve; });
    server.use(http.get("*/v1/ui/threads/ms_root", async ({ request }) => {
      if (new URL(request.url).searchParams.has("repository_id")) {
        return HttpResponse.json(threadDetail);
      }
      await held;
      return HttpResponse.json({ ...threadDetail, messages: [{ ...threadDetail.messages[0]!, body: "The whole conversation." }] });
    }));
    const user = userEvent.setup();
    open("#/messages?repository_id=rp_iris");
    await user.click(await screen.findByRole("button", { name: /Rollout check/ }));
    expect(await screen.findByText("All checks passed.")).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Votes1" }));
    await user.click(await screen.findByRole("button", { name: "Release tonight?" }));
    await hashIs("#/activity/thread/ms_root");
    expect(screen.queryByText("All checks passed.")).toBeNull();
    answer();
    expect(await screen.findByText("The whole conversation.")).toBeVisible();
  });

  it("gives the focus to the list after a vote's conversation, since the question is on a hidden page", async () => {
    const user = userEvent.setup();
    open("#/votes");
    await user.click(await screen.findByRole("button", { name: "Release tonight?" }));
    expect(await screen.findByRole("heading", { name: "Rollout check" })).toHaveFocus();
    await user.click(screen.getByRole("button", { name: "Back to threads" }));
    await waitFor(() => expect(screen.getByRole("heading", { level: 2, name: "Threads" })).toHaveFocus());
  });

  it("opens a member's vote in their one mailbox", async () => {
    signInAsMember();
    const user = userEvent.setup();
    open("#/votes");
    await user.click(await screen.findByRole("button", { name: "Release tonight?" }));
    expect(await screen.findByRole("heading", { name: "Rollout check" })).toBeVisible();
    await hashIs("#/messages/thread/ms_root");
    expect(navigation().getByRole("button", { name: /^Messages/ })).toHaveAttribute("aria-current", "page");
  });
});

describe("the filter for unread mail", () => {
  it("asks the hub for unread conversations only, and keeps that in the address", async () => {
    const user = userEvent.setup();
    const view = open();
    const filter = await screen.findByRole("checkbox", { name: "Only unread" });
    expect(filter).not.toBeChecked();
    await screen.findByRole("button", { name: /Rollout check/ });
    expect(hub.listed.at(-1)!.has("unread")).toBe(false);
    await user.click(filter);
    await hashIs("#/messages?unread=1");
    await waitFor(() => expect(hub.listed.at(-1)!.get("unread")).toBe("1"));
    expect(await screen.findByRole("button", { name: /Rollout check/ })).toBeVisible();
    view.unmount();

    hub.listed = [];
    hub.rows = [];
    open("#/messages?unread=1");
    expect(await screen.findByText("No unread threads in this view.")).toBeVisible();
    expect(screen.queryByText(/^Messages sent to human/)).toBeNull();
    expect(hub.listed.every((query) => query.get("unread") === "1")).toBe(true);
    const checked = screen.getByRole("checkbox", { name: "Only unread" });
    expect(checked).toBeChecked();
    await user.click(checked);
    await hashIs("#/messages");
    await waitFor(() => expect(hub.listed.at(-1)!.has("unread")).toBe(false));
  });

  it("follows the browser's history, and stays on from one mailbox to the next", async () => {
    const user = userEvent.setup();
    open("#/messages?unread=1");
    await user.click(await screen.findByRole("button", { name: "All activity" }));
    await hashIs("#/activity?unread=1");
    act(() => {
      window.history.replaceState(null, "", "/#/activity");
      window.dispatchEvent(new Event("popstate"));
    });
    expect(screen.getByRole("checkbox", { name: "Only unread" })).not.toBeChecked();
    await waitFor(() => expect(hub.listed.at(-1)!.has("unread")).toBe(false));
  });
});

describe("a hub that lists no votes", () => {
  beforeEach(() => {
    delete hub.overview.open_votes;
  });

  it("offers neither the page nor the filter, and drops both from the address", async () => {
    const view = open("#/votes");
    expect(await screen.findByRole("heading", { level: 1, name: "My messages" })).toBeVisible();
    await hashIs("#/messages");
    expect(screen.queryByRole("button", { name: /^Votes/ })).toBeNull();
    expect(screen.queryByRole("checkbox", { name: "Only unread" })).toBeNull();
    expect(hub.readVotes).toBe(0);
    view.unmount();

    open("#/activity?unread=1");
    expect(await screen.findByRole("heading", { level: 1, name: "All activity" })).toBeVisible();
    await hashIs("#/activity");
    await waitFor(() => expect(hub.listed.at(-1)!.has("unread")).toBe(false));
  });

  it("closes the open conversation when the address of the votes is followed", async () => {
    open("#/activity/thread/ms_root");
    expect(await screen.findByText("All checks passed.")).toBeVisible();
    act(() => {
      window.history.pushState(null, "", "/#/votes");
      window.dispatchEvent(new Event("popstate"));
    });
    expect(await screen.findByRole("heading", { level: 1, name: "My messages" })).toBeVisible();
    await hashIs("#/messages");
    expect(screen.queryByText("All checks passed.")).toBeNull();
  });

  it("does so too when the address is followed later", async () => {
    open("#/fleet");
    expect(await screen.findByRole("heading", { level: 1, name: "Fleet" })).toBeVisible();
    act(() => {
      window.history.pushState(null, "", "/#/votes");
      window.dispatchEvent(new Event("popstate"));
    });
    await hashIs("#/messages");
    expect(screen.getByRole("heading", { level: 1, name: "My messages" })).toBeVisible();
  });
});

describe("the agents of the fleet", () => {
  it("tells projects of the same name apart, and shows an unknown one by its ID", async () => {
    const [agent] = sessionOverview.agents;
    hub.overview = {
      ...hub.overview,
      repositories: [{ id: "rp_iris", name: "iris", aliases: [] }, { id: "rp_fork", name: "iris", aliases: [] }, { id: "rp_other", name: "other", aliases: [] }],
      agents: ["rp_iris", "rp_fork", "rp_other", "rp_gone"].map((repository, index) => ({ ...agent!, id: `ag_${index}`, name: `agent-${index}`, repository_id: repository })),
    };
    open("#/fleet");
    const agents = within(await screen.findByRole("region", { name: "Agents" }));
    const project = (name: string) => within(agents.getByRole("rowheader", { name }).closest("tr")!).getAllByRole("cell")[1];
    expect(project("agent-0")).toHaveTextContent("iris · rp_iris");
    expect(project("agent-1")).toHaveTextContent("iris · rp_fork");
    expect(project("agent-1")).toHaveAttribute("title", "iris · rp_fork");
    expect(project("agent-2")).toHaveTextContent(/^other$/);
    expect(project("agent-3")).toHaveTextContent("rp_gone");
  });

  it("shows the hours of today's signals, and the whole dates in the title", async () => {
    const at = new Date().toISOString();
    hub.overview = { ...hub.overview, agents: [{ ...sessionOverview.agents[0]!, last_seen: at, hook_seen: at }] };
    open("#/fleet");
    const signals = await screen.findByText(/^Seen .* · Hook /);
    expect(signals.title).toMatch(/^Seen .* · Hook /);
    expect(signals.title).toContain(String(new Date().getFullYear()));
    expect(signals.textContent).not.toContain(String(new Date().getFullYear()));
  });
});
