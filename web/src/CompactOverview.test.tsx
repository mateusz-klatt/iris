import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { describe, expect, it } from "vitest";

import { App } from "./App";
import { RepositoryDetails } from "./RepositoryDetails";
import type { Agent, OutgoingMessage, Overview, Repository, WatchFrame } from "./api";
import { server, sessionOverview, threadDetail } from "./test/server";

function inactiveAgent(id: string, name: string, overrides: Partial<Agent> = {}): Agent {
  return {
    id,
    name,
    client: "codex",
    host: "home",
    repository_id: "rp_iris",
    worktree: "/work/iris",
    branch: "main",
    state: "ended",
    last_seen: "2026-12-25T10:00:00Z",
    ...overrides,
  };
}

describe("RepositoryDetails lazy aliases", () => {
  it("skips fetching when aliases are already provided or alias_count is zero", async () => {
    let calls = 0;
    server.use(
      http.get("*/v1/ui/repositories/:id/aliases", () => {
        calls++;
        return HttpResponse.json({ repository_id: "rp_x", aliases: ["should-not-load"] });
      }),
    );
    const provided: Repository = { id: "rp_full", name: "full", aliases: ["remote:github.com/o/full"] };
    const zero: Repository = { id: "rp_empty", name: "empty", alias_count: 0 };
    const { container } = render(
      <>
        <RepositoryDetails repository={provided} />
        <RepositoryDetails repository={zero} />
      </>,
    );
    const details = container.querySelectorAll("details");
    for (const element of details) {
      element.open = true;
      fireEvent(element, new Event("toggle"));
    }
    expect(screen.getByText("remote:github.com/o/full")).toBeVisible();
    expect(calls).toBe(0);
  });

  it("loads aliases lazily on open, caches them, and retries after error", async () => {
    const user = userEvent.setup();
    let calls = 0;
    let finish!: () => void;
    server.use(
      http.get("*/v1/ui/repositories/rp_lazy/aliases", async () => {
        calls++;
        if (calls === 1) {
          await new Promise<void>((resolve) => { finish = resolve; });
          return new HttpResponse(null, { status: 500 });
        }
        return HttpResponse.json({ repository_id: "rp_lazy", aliases: ["remote:github.com/o/lazy", "local:home:/work/lazy"] });
      }),
    );

    const { container } = render(<RepositoryDetails repository={{ id: "rp_lazy", name: "lazy", alias_count: 2 }} />);
    expect(calls).toBe(0);

    const details = container.querySelector("details")!;
    details.open = true;
    fireEvent(details, new Event("toggle"));
    expect(screen.getByRole("status")).toHaveTextContent("Loading technical details…");
    // A second toggle while already loading does not issue a duplicate request.
    fireEvent(details, new Event("toggle"));
    await waitFor(() => expect(calls).toBe(1));

    finish();
    expect(await screen.findByRole("alert")).toHaveTextContent("Iris could not load this view.");
    await user.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("remote:github.com/o/lazy")).toBeVisible();
    expect(screen.getByText("local:home:/work/lazy")).toBeVisible();
    expect(calls).toBe(2);

    // Closing and reopening reuses the cached aliases without another fetch.
    details.open = false;
    fireEvent(details, new Event("toggle"));
    details.open = true;
    fireEvent(details, new Event("toggle"));
    expect(calls).toBe(2);
  });

  it("invalidates cached aliases when alias_count changes while closed, open, or across zero", async () => {
    let reply = ["remote:github.com/o/a"];
    let calls = 0;
    server.use(
      http.get("*/v1/ui/repositories/rp_change/aliases", () => {
        calls++;
        return HttpResponse.json({ repository_id: "rp_change", aliases: reply });
      }),
    );

    const { container, rerender } = render(<RepositoryDetails repository={{ id: "rp_change", name: "change", alias_count: 1 }} />);
    const details = container.querySelector("details")!;
    details.open = true;
    fireEvent(details, new Event("toggle"));
    expect(await screen.findByText("remote:github.com/o/a")).toBeVisible();
    expect(calls).toBe(1);

    // 1 -> 2 while closed: reopening fetches fresh aliases.
    details.open = false;
    fireEvent(details, new Event("toggle"));
    reply = ["remote:github.com/o/a", "local:home:/work/a"];
    rerender(<RepositoryDetails repository={{ id: "rp_change", name: "change", alias_count: 2 }} />);
    expect(calls).toBe(1);
    details.open = true;
    fireEvent(details, new Event("toggle"));
    expect(await screen.findByText("local:home:/work/a")).toBeVisible();
    expect(calls).toBe(2);

    // 2 -> 3 while open: re-fetches immediately in place.
    reply = ["remote:github.com/o/a", "local:home:/work/a", "local:wsl:/work/a"];
    rerender(<RepositoryDetails repository={{ id: "rp_change", name: "change", alias_count: 3 }} />);
    expect(await screen.findByText("local:wsl:/work/a")).toBeVisible();
    expect(calls).toBe(3);

    // 3 -> 0 -> 1 while open: clears cached list at zero and fetches replacement alias at 1.
    rerender(<RepositoryDetails repository={{ id: "rp_change", name: "change", alias_count: 0 }} />);
    expect(screen.queryByText("remote:github.com/o/a")).toBeNull();
    expect(calls).toBe(3);
    reply = ["remote:github.com/o/replacement"];
    rerender(<RepositoryDetails repository={{ id: "rp_change", name: "change", alias_count: 1 }} />);
    expect(await screen.findByText("remote:github.com/o/replacement")).toBeVisible();
    expect(calls).toBe(4);
  });

  it("ignores responses, errors, and AbortErrors after unmount or abort while loading", async () => {
    let resolveFetch!: (response: Response) => void;
    let rejectFetch!: (reason: unknown) => void;
    const origFetch = globalThis.fetch;

    // 1. Resolve after unmount
    globalThis.fetch = () => new Promise<Response>((resolve) => { resolveFetch = resolve; });
    try {
      const { container, unmount } = render(<RepositoryDetails repository={{ id: "rp_abort1", name: "a", alias_count: 1 }} />);
      const details = container.querySelector("details")!;
      details.open = true;
      fireEvent(details, new Event("toggle"));
      unmount();
      resolveFetch(new Response(JSON.stringify({ repository_id: "rp_abort1", aliases: ["a"] }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }));
      await new Promise((r) => setTimeout(r, 0));
    } finally {
      globalThis.fetch = origFetch;
    }

    // 2. Reject after unmount (aborted controller ignores error)
    globalThis.fetch = () => new Promise<Response>((_, reject) => { rejectFetch = reject; });
    try {
      const { container, unmount } = render(<RepositoryDetails repository={{ id: "rp_abort2", name: "b", alias_count: 1 }} />);
      const details = container.querySelector("details")!;
      details.open = true;
      fireEvent(details, new Event("toggle"));
      unmount();
      rejectFetch(new Error("network failed after unmount"));
      await new Promise((r) => setTimeout(r, 0));
    } finally {
      globalThis.fetch = origFetch;
    }

    // 3. Reject with AbortError while mounted (resets cleanly to idle without error alert)
    globalThis.fetch = () => new Promise<Response>((_, reject) => { rejectFetch = reject; });
    try {
      const { container } = render(<RepositoryDetails repository={{ id: "rp_abort3", name: "c", alias_count: 1 }} />);
      const details = container.querySelector("details")!;
      details.open = true;
      fireEvent(details, new Event("toggle"));
      const abort = new Error("aborted");
      abort.name = "AbortError";
      rejectFetch(abort);
      await waitFor(() => expect(screen.queryByRole("status")).toBeNull());
      expect(screen.queryByRole("alert")).toBeNull();
    } finally {
      globalThis.fetch = origFetch;
    }
  });
});

describe("compact overview in the operator console", () => {
  it("uses agent_count to distinguish zero-active hubs from empty hubs", async () => {
    const queries: string[] = [];
    server.use(
      http.get("*/v1/ui/overview", ({ request }) => {
        queries.push(new URL(request.url).search);
        return HttpResponse.json({
          repositories: [{ id: "rp_iris", name: "iris", alias_count: 1, place: "github.com/o/iris" }],
          agents: [],
          agent_count: 5,
          hidden_agents: 5,
          claims: [],
          human_unread: 0,
        } satisfies Overview);
      }),
    );

    render(<App connect={() => () => {}} />);
    // With 5 hidden agents, the console opens Messages instead of Diagnostics and does not wait.
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    expect(screen.queryByText("Waiting for the first session.")).toBeNull();
    expect(queries).toEqual(["?compact=1"]);
  });

  it("latches diagnostics and shows waiting when compact agent_count is zero", async () => {
    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json({
        repositories: [],
        agents: [],
        agent_count: 0,
        hidden_agents: 0,
        claims: [],
        human_unread: 0,
      } satisfies Overview)),
    );

    render(<App connect={() => () => {}} />);
    expect(await screen.findByText("Waiting for the first session.")).toBeVisible();
  });

  it("loads inactive agents lazily with paging, prefix search, retry, presence reload, and reset", async () => {
    const user = userEvent.setup();
    const agentRequests: Record<string, string>[] = [];
    let currentHidden = 3;
    let firstPageFail = true;
    let secondPageFail = true;
    let searchFailOnce = true;
    let refreshedLabel = "";

    const page1Agent = inactiveAgent("ag_old1", "codex-old-1");
    const page2Agent = inactiveAgent("ag_old2", "claude-old-2");
    const searchAgent = inactiveAgent("ag_deep", "kimi-deep-archive");
    const overlapAgent = { ...sessionOverview.agents[0]!, state: "ended" };

    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json({
        ...sessionOverview,
        repositories: [{ id: "rp_iris", name: "iris", alias_count: 1, place: "github.com/o/iris" }],
        agent_count: currentHidden + 1,
        hidden_agents: currentHidden,
      } satisfies Overview)),
      http.get("*/v1/ui/repositories/rp_iris/aliases", () => HttpResponse.json({
        repository_id: "rp_iris",
        aliases: ["remote:github.com/o/iris"],
      })),
      http.get("*/v1/ui/agents", ({ request }) => {
        const params = Object.fromEntries(new URL(request.url).searchParams);
        agentRequests.push(params);
        if (params.name_prefix !== undefined) {
          if (searchFailOnce) {
            searchFailOnce = false;
            return new HttpResponse(null, { status: 500 });
          }
          return HttpResponse.json({
            as_of: "2026-12-26T00:00:00Z",
            agents: params.name_prefix === "kimi" ? [searchAgent] : [page1Agent],
          });
        }
        if (params.before === "cur_page2") {
          if (secondPageFail) {
            secondPageFail = false;
            return new HttpResponse(null, { status: 500 });
          }
          return HttpResponse.json({
            as_of: "2026-12-26T00:00:00Z",
            agents: [page1Agent, page2Agent],
          });
        }
        if (firstPageFail) {
          firstPageFail = false;
          return new HttpResponse(null, { status: 500 });
        }
        return HttpResponse.json({
          as_of: "2026-12-26T00:00:00Z",
          agents: [overlapAgent, refreshedLabel ? { ...page1Agent, label: refreshedLabel } : page1Agent],
          next: "cur_page2",
        });
      }),
      http.post("*/v1/ui/agents/ag_old1/presence", async ({ request }) => {
        const body = await request.json() as { label: string };
        refreshedLabel = body.label;
        return new HttpResponse(null, { status: 204 });
      }),
    );

    let onWatchFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App connect={(onFrame: (frame: WatchFrame) => void) => { onWatchFrame = onFrame; return () => {}; }} />);
    await screen.findByRole("heading", { name: "My messages" });
    expect(agentRequests).toHaveLength(0);

    // Navigate to Fleet and toggle lazy aliases on the compact repository.
    await user.click(screen.getByRole("button", { name: /^Fleet/ }));
    const fleetRepos = screen.getByRole("region", { name: "Repositories" });
    const repoDetails = fleetRepos.querySelector("details")!;
    repoDetails.open = true;
    fireEvent(repoDetails, new Event("toggle"));
    expect(await within(fleetRepos).findByText("remote:github.com/o/iris")).toBeVisible();

    // Tick "Include inactive agents" -> first page fails -> retry loads page 1 + "Load more" button.
    const fleetToggle = document.getElementById("iris-fleet-show-inactive") as HTMLInputElement;
    await user.click(fleetToggle);
    const fleetAgents = screen.getByRole("region", { name: "Agents" });
    expect(await within(fleetAgents).findByRole("alert")).toHaveTextContent("Iris could not load this view.");
    await user.click(within(fleetAgents).getByRole("button", { name: "Try again" }));
    expect(await within(fleetAgents).findByText("codex-old-1")).toBeVisible();
    expect(within(fleetAgents).getByRole("button", { name: "Load more inactive agents" })).toBeVisible();

    // Search while hasMore is true triggers server prefix lookup (first fails with alert + retry, next duplicates page1, next pages deep archive).
    const searchInput = within(fleetAgents).getByRole("searchbox", { name: "Find an agent" });
    await user.type(searchInput, "z");
    expect(await within(fleetAgents).findByRole("alert")).toHaveTextContent("Iris could not load this view.");
    await user.click(within(fleetAgents).getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(within(fleetAgents).queryByRole("alert")).toBeNull());
    await user.clear(searchInput);
    await user.type(searchInput, "codex-old");
    await waitFor(() => expect(agentRequests.some((r) => r.name_prefix === "codex-old")).toBe(true));
    expect(within(fleetAgents).getAllByText("codex-old-1")).toHaveLength(1);
    await user.clear(searchInput);
    await user.type(searchInput, "kimi");
    expect(await within(fleetAgents).findByText("kimi-deep-archive")).toBeVisible();
    await user.clear(searchInput);

    // Save presence on inactive agent triggers inactive.reload() and updates its displayed label.
    const oldRow = within(fleetAgents).getByText("codex-old-1").closest("tr")!;
    await user.click(within(oldRow).getByText("Label · Tone"));
    await user.type(within(oldRow).getByLabelText("Label"), "Archived");
    await user.click(within(oldRow).getByRole("button", { name: "Save label and tone" }));
    expect(await within(fleetAgents).findByText("Archived")).toBeVisible();

    // Load more -> fails once -> retry with preserved cursor loads page 2 and clears hasMore.
    await user.click(within(fleetAgents).getByRole("button", { name: "Load more inactive agents" }));
    expect(await within(fleetAgents).findByRole("alert")).toHaveTextContent("Iris could not load this view.");
    await user.click(within(fleetAgents).getByRole("button", { name: "Try again" }));
    expect(await within(fleetAgents).findByText("claude-old-2")).toBeVisible();
    expect(within(fleetAgents).queryByRole("button", { name: "Load more inactive agents" })).toBeNull();

    // When overview refreshes with hidden_agents=0, cached inactive agents reset cleanly.
    currentHidden = 0;
    onWatchFrame?.({ cursor: 10, kind: "changed" });
    await waitFor(() => expect(within(fleetAgents).queryByText("claude-old-2")).toBeNull());
  });

  it("preserves pages 2+, pages name_prefix search, clears stale matches on error, and refreshes search matches on presence save", async () => {
    const user = userEvent.setup();
    let page2Label = "";
    let kimi2Label = "";
    let kimiPage2FailOnce = true;
    let failBadSearch = true;
    const requests: Record<string, string>[] = [];

    const page1Agent = inactiveAgent("ag_p1", "codex-p1");
    const page2Agent = inactiveAgent("ag_p2", "claude-p2");
    const kimi1 = inactiveAgent("ag_k1", "kimi-001");
    const kimi2 = inactiveAgent("ag_k2", "kimi-101");

    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json({
        ...sessionOverview,
        repositories: [{ id: "rp_iris", name: "iris", alias_count: 0 }],
        agent_count: 150,
        hidden_agents: 149,
      } satisfies Overview)),
      http.get("*/v1/ui/agents", ({ request }) => {
        const params = Object.fromEntries(new URL(request.url).searchParams);
        requests.push(params);
        if (params.name_prefix === "bad") {
          if (failBadSearch) {
            failBadSearch = false;
            return new HttpResponse(null, { status: 500 });
          }
          return HttpResponse.json({ as_of: "2026-12-26T00:00:00Z", agents: [] });
        }
        if (params.name_prefix === "kimi") {
          if (params.before === "cur_kimi2") {
            if (kimiPage2FailOnce) {
              kimiPage2FailOnce = false;
              return new HttpResponse(null, { status: 500 });
            }
            return HttpResponse.json({
              as_of: "2026-12-26T00:00:00Z",
              agents: [kimi2Label ? { ...kimi2, label: kimi2Label } : kimi2],
            });
          }
          return HttpResponse.json({
            as_of: "2026-12-26T00:00:00Z",
            agents: [kimi1],
            next: "cur_kimi2",
          });
        }
        if (params.before === "cur_p2") {
          return HttpResponse.json({
            as_of: "2026-12-26T00:00:00Z",
            agents: [page2Label ? { ...page2Agent, label: page2Label } : page2Agent],
          });
        }
        return HttpResponse.json({
          as_of: "2026-12-26T00:00:00Z",
          agents: [page1Agent],
          next: "cur_p2",
        });
      }),
      http.post("*/v1/ui/agents/:id/presence", async ({ params, request }) => {
        const body = await request.json() as { label: string };
        if (params.id === "ag_p2") page2Label = body.label;
        if (params.id === "ag_k2") kimi2Label = body.label;
        return new HttpResponse(null, { status: 204 });
      }),
    );

    render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { name: "My messages" });
    await user.click(screen.getByRole("button", { name: /^Fleet/ }));
    const fleetAgents = screen.getByRole("region", { name: "Agents" });
    await user.click(document.getElementById("iris-fleet-show-inactive")!);
    expect(await within(fleetAgents).findByText("codex-p1")).toBeVisible();

    // 1. Prefix search with server pagination (page 1 -> Load more fails -> Retry loads page 2).
    const searchInput = within(fleetAgents).getByRole("searchbox", { name: "Find an agent" });
    await user.type(searchInput, "kimi");
    expect(await within(fleetAgents).findByText("kimi-001")).toBeVisible();
    await user.click(within(fleetAgents).getByRole("button", { name: "Load more inactive agents" }));
    expect(await within(fleetAgents).findByRole("alert")).toHaveTextContent("Iris could not load this view.");
    // Page 1 search match stays visible while page 2 failed.
    expect(within(fleetAgents).getByText("kimi-001")).toBeVisible();
    await user.click(within(fleetAgents).getByRole("button", { name: "Try again" }));
    expect(await within(fleetAgents).findByText("kimi-101")).toBeVisible();

    // 2. Saving presence on a search-matched agent from search page 2 refreshes search pages in place.
    const kimi2Row = within(fleetAgents).getByText("kimi-101").closest("tr")!;
    await user.click(within(kimi2Row).getByText("Label · Tone"));
    await user.type(within(kimi2Row).getByLabelText("Label"), "KimiUpdated");
    await user.click(within(kimi2Row).getByRole("button", { name: "Save label and tone" }));
    expect(await within(fleetAgents).findByText("KimiUpdated")).toBeVisible();

    // 3. Failing a new prefix search clears prior searchMatches and shows error + Retry.
    await user.clear(searchInput);
    await user.type(searchInput, "bad");
    expect(await within(fleetAgents).findByRole("alert")).toHaveTextContent("Iris could not load this view.");
    expect(within(fleetAgents).queryByText("kimi-001")).toBeNull();
    expect(within(fleetAgents).queryByText("kimi-101")).toBeNull();
    await user.click(within(fleetAgents).getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(within(fleetAgents).queryByRole("alert")).toBeNull());
    await user.clear(searchInput);

    // 4. Load unfiltered page 2, then save presence on page-2 agent -> page 2 stays loaded with new label!
    await user.click(within(fleetAgents).getByRole("button", { name: "Load more inactive agents" }));
    expect(await within(fleetAgents).findByText("claude-p2")).toBeVisible();
    expect(within(fleetAgents).queryByRole("button", { name: "Load more inactive agents" })).toBeNull();
    const p2Row = within(fleetAgents).getByText("claude-p2").closest("tr")!;
    await user.click(within(p2Row).getByText("Label · Tone"));
    await user.type(within(p2Row).getByLabelText("Label"), "PageTwoKept");
    await user.click(within(p2Row).getByRole("button", { name: "Save label and tone" }));
    expect(await within(fleetAgents).findByText("PageTwoKept")).toBeVisible();
    expect(within(fleetAgents).getByText("claude-p2")).toBeVisible();
    expect(requests.some((r) => r.name_prefix === "kimi" && r.before === "cur_kimi2")).toBe(true);
  });

  it("isolates inactive toggle and search prefix across Compose, member Reply, and All activity", async () => {
    const user = userEvent.setup();
    const requests: Record<string, string>[] = [];
    const oldCompose = inactiveAgent("ag_old_compose", "old-compose-agent");
    const replyArchived = inactiveAgent("ag_reply_old", "reply-old-agent");

    server.use(
      http.get("*/v1/ui/session", () => HttpResponse.json({
        account: {
          id: "ca_member",
          username: "member-one",
          role: "member",
          disabled: false,
          display_name: "Member One",
          ui_locale: "en",
          correspondence_locale: "en",
          edit_revision: 1,
        },
        csrf: "member-csrf",
        created_ms: 1,
        expires_ms: 2,
      })),
      http.get("*/v1/ui/overview", () => HttpResponse.json({
        ...sessionOverview,
        repositories: [{ id: "rp_iris", name: "iris", alias_count: 0, console_access: "rw" }],
        agent_count: 120,
        hidden_agents: 119,
      } satisfies Overview)),
      http.get("*/v1/ui/threads/ms_root", () => HttpResponse.json({
        ...threadDetail,
        messages: [{ ...threadDetail.messages[0]!, repository_id: "rp_iris" }],
      })),
      http.get("*/v1/ui/agents", ({ request }) => {
        const params = Object.fromEntries(new URL(request.url).searchParams);
        requests.push(params);
        if (params.name_prefix === "old") {
          return HttpResponse.json({ as_of: "2026-12-26T00:00:00Z", agents: [oldCompose] });
        }
        if (params.name_prefix === "reply") {
          return HttpResponse.json({ as_of: "2026-12-26T00:00:00Z", agents: [replyArchived] });
        }
        return HttpResponse.json({
          as_of: "2026-12-26T00:00:00Z",
          agents: [inactiveAgent("ag_base", "base-ended")],
          next: "cur_more",
        });
      }),
    );

    const memberRender = render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { name: "Messages" });

    // Compose: tick inactive and search "old".
    await user.click(screen.getByRole("button", { name: /New message/ }));
    const composeSection = document.getElementById("compose")!;
    const composeToggle = within(composeSection).getByRole("checkbox", { name: "Include inactive agents" });
    const composeSearch = within(composeSection).getByRole("searchbox", { name: "Find recipients" });
    await user.click(composeToggle);
    await user.type(composeSearch, "old");
    expect(await within(composeSection).findByText("old-compose-agent")).toBeVisible();

    // Switch to Messages and open thread -> Reply has its own unchecked RecipientPicker.
    await user.click(screen.getByRole("button", { name: /^Messages/ }));
    await user.click(await screen.findByRole("button", { name: /Rollout check/ }));
    const replyHeading = await screen.findByRole("heading", { name: "Reply" });
    const replyForm = replyHeading.closest("form")!;
    const replyToggle = within(replyForm).getByRole("checkbox", { name: "Include inactive agents" });
    const replySearch = within(replyForm).getByRole("searchbox", { name: "Find recipients" });
    expect(replyToggle).not.toBeChecked();
    expect(replySearch).toHaveValue("");
    await user.click(replyToggle);
    await user.type(replySearch, "reply");
    expect(await within(replyForm).findByText("reply-old-agent")).toBeVisible();
    // Unchecking inactive in Reply does not wipe Compose's state.
    await user.click(replyToggle);
    expect(replyToggle).not.toBeChecked();

    // Return to Compose: checkbox is still checked, input still reads "old", and old-compose-agent returns.
    await user.click(screen.getByRole("button", { name: /New message/ }));
    expect(composeToggle).toBeChecked();
    expect(composeSearch).toHaveValue("old");
    expect(await within(composeSection).findByText("old-compose-agent")).toBeVisible();
    memberRender.unmount();

    // Operator: searching "bob" in Compose does not leak name_prefix=bob into All activity.
    requests.length = 0;
    window.history.replaceState(null, "", "#/compose");
    server.resetHandlers();
    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json({
        ...sessionOverview,
        repositories: [{ id: "rp_iris", name: "iris", alias_count: 0, console_access: "rw" }],
        agent_count: 120,
        hidden_agents: 119,
      } satisfies Overview)),
      http.get("*/v1/ui/threads/ms_root", () => HttpResponse.json({
        ...threadDetail,
        messages: [{ ...threadDetail.messages[0]!, repository_id: "rp_iris" }],
      })),
      http.get("*/v1/ui/agents", ({ request }) => {
        const params = Object.fromEntries(new URL(request.url).searchParams);
        requests.push(params);
        return HttpResponse.json({
          as_of: "2026-12-26T00:00:00Z",
          agents: [inactiveAgent("ag_base", "base-ended")],
          next: "cur_more",
        });
      }),
    );

    render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { level: 1, name: "New message" });
    const opCompose = document.getElementById("compose")!;
    await user.click(within(opCompose).getByRole("checkbox", { name: "Include inactive agents" }));
    await user.type(within(opCompose).getByRole("searchbox", { name: "Find recipients" }), "bob");
    await waitFor(() => expect(requests.some((r) => r.name_prefix === "bob")).toBe(true));

    requests.length = 0;
    await user.click(screen.getByRole("button", { name: /All activity/ }));
    await user.click(document.getElementById("iris-mail-show-inactive")!);
    await new Promise((r) => setTimeout(r, 20));
    expect(requests.some((r) => r.name_prefix === "bob")).toBe(false);
  });

  it("keeps a bookmarked inactive agent selected in All activity and loads inactive recipients in Compose", async () => {
    const user = userEvent.setup();
    window.history.replaceState(null, "", "#/activity?agent=ended-bookmark");
    const composeInactive = inactiveAgent("ag_compose_old", "codex-archive");

    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json({
        ...sessionOverview,
        repositories: [{ id: "rp_iris", name: "iris", alias_count: 0, console_access: "rw" }],
        agent_count: 2,
        hidden_agents: 1,
      } satisfies Overview)),
      http.get("*/v1/ui/agents", () => HttpResponse.json({
        as_of: "2026-12-26T00:00:00Z",
        agents: [composeInactive],
      })),
    );

    render(<App connect={() => () => {}} />);
    const agentSelect = await screen.findByLabelText("Agent") as HTMLSelectElement;
    expect(agentSelect.value).toBe("ended-bookmark");
    expect(within(agentSelect).getByRole("option", { name: "ended-bookmark" })).toBeInTheDocument();

    // Switch to Compose and tick "Include inactive agents" inside RecipientPicker -> loads inactive recipient.
    await user.click(screen.getByRole("button", { name: /New message/ }));
    const composeSection = document.getElementById("compose")!;
    const pickerInactive = within(composeSection).getByRole("checkbox", { name: "Include inactive agents" });
    await user.click(pickerInactive);
    expect(await within(composeSection).findByText("codex-archive")).toBeVisible();
    await user.type(within(composeSection).getByRole("searchbox", { name: "Find recipients" }), "archive");
    expect(within(composeSection).getByText("codex-archive")).toBeVisible();
  });

  it("handles abort and unmount during in-flight inactive agent page and prefix search fetches", async () => {
    const user = userEvent.setup();
    const pending: { resolve: (response: Response) => void; reject: (reason: unknown) => void }[] = [];
    let calls = 0;
    const origFetch = globalThis.fetch;

    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json({
        ...sessionOverview,
        repositories: [{ id: "rp_iris", name: "iris", alias_count: 0 }],
        agent_count: 5,
        hidden_agents: 4,
      } satisfies Overview)),
    );

    const { unmount } = render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { name: "My messages" });
    await user.click(screen.getByRole("button", { name: /^Fleet/ }));

    globalThis.fetch = (input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
      if (url.includes("/v1/ui/agents")) {
        calls++;
        if (calls === 1) {
          // Initial page: reject with AbortError while mounted (clears loading without error alert).
          const abort = new Error("session changed");
          abort.name = "AbortError";
          return Promise.reject(abort);
        }
        if (calls === 2) {
          // Second attempt succeeds with next cursor.
          return Promise.resolve(new Response(JSON.stringify({
            as_of: "2026-12-26T00:00:00Z",
            agents: [inactiveAgent("ag_p1", "codex-p1")],
            next: "cur_next",
          }), { status: 200, headers: { "Content-Type": "application/json" } }));
        }
        return new Promise<Response>((resolve, reject) => {
          pending.push({ resolve, reject });
        });
      }
      return origFetch(input, init);
    };

    try {
      const fleetAgents = screen.getByRole("region", { name: "Agents" });
      const toggle = document.getElementById("iris-fleet-show-inactive")!;
      // 1. AbortError on initial page clears loading without error alert.
      await user.click(toggle);
      await waitFor(() => expect(calls).toBe(1));
      await waitFor(() => expect(within(fleetAgents).queryByRole("status", { name: "" })).toBeDefined());
      expect(within(fleetAgents).queryByRole("alert")).toBeNull();

      // Untick and re-tick so call 2 loads page 1 with next cursor.
      await user.click(toggle);
      await user.click(toggle);
      expect(await within(fleetAgents).findByText("codex-p1")).toBeVisible();

      // 2. Prefix search "a" (call 3, pending[0]) superseded by "ab" (call 4, pending[1]),
      //    superseded by clearing search; then resolve pending[0] and reject pending[1] after abort.
      const searchInput = within(fleetAgents).getByRole("searchbox", { name: "Find an agent" });
      await user.type(searchInput, "a");
      await waitFor(() => expect(calls).toBe(3));
      await user.type(searchInput, "b");
      await waitFor(() => expect(calls).toBe(4));
      await user.clear(searchInput);

      pending[0]!.resolve(new Response(JSON.stringify({
        as_of: "2026-12-26T00:00:00Z",
        agents: [inactiveAgent("ag_stale", "stale-match")],
      }), { status: 200, headers: { "Content-Type": "application/json" } }));
      pending[1]!.reject(new Error("aborted search failed late"));
      await new Promise((r) => setTimeout(r, 0));
      expect(within(fleetAgents).queryByText("stale-match")).toBeNull();

      // 3. Untick "Include inactive agents" while initial page is in flight (keeps session CSRF alive
      //    so the late 200 response enters .then with controller.signal.aborted === true and is discarded).
      await user.click(within(fleetAgents).getByRole("button", { name: "Load more inactive agents" }));
      await waitFor(() => expect(calls).toBe(5));
      // Triggering a fresh loadMore aborts pending[2] while mounted; resolve pending[2] late!
      await user.click(toggle);
      await user.click(toggle);
      await waitFor(() => expect(calls).toBe(5));
      // Also test unmount aborting an in-flight loadMore on late resolve/reject.
      unmount();
      pending[2]!.resolve(new Response(JSON.stringify({ as_of: "2026-12-26T00:00:00Z", agents: [] }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }));
      await new Promise((r) => setTimeout(r, 0));

      // 4. Mount once more (hash is already #/fleet): untick while initial fetchPage is pending ->
      //    cleanup aborts controller while mounted -> late resolve hits controller.signal.aborted in .then!
      const second = render(<App connect={() => () => {}} />);
      await screen.findByRole("heading", { name: "Repositories" });
      const secondToggle = document.getElementById("iris-fleet-show-inactive")!;
      await user.click(secondToggle);
      await waitFor(() => expect(calls).toBe(6));
      await user.click(secondToggle);
      pending[3]!.resolve(new Response(JSON.stringify({ as_of: "2026-12-26T00:00:00Z", agents: [inactiveAgent("ag_late", "late-page")] }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }));
      await new Promise((r) => setTimeout(r, 0));
      expect(screen.queryByText("late-page")).toBeNull();

      // Re-tick and unmount while pending -> late reject hits controller.signal.aborted in .catch!
      await user.click(secondToggle);
      await waitFor(() => expect(calls).toBe(7));
      second.unmount();
      pending[4]!.reject(new Error("page failed after unmount"));
      await new Promise((r) => setTimeout(r, 0));
    } finally {
      globalThis.fetch = origFetch;
    }
  });

  // Only a search finds the agents called <prefix>-archived: the first page has another one.
  function serveArchive(sent: OutgoingMessage[], hidden: () => number) {
    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json({
        ...sessionOverview,
        repositories: [{ id: "rp_iris", name: "iris", alias_count: 0, console_access: "rw" }],
        agent_count: hidden() + 1,
        hidden_agents: hidden(),
      } satisfies Overview)),
      http.get("*/v1/ui/agents", ({ request }) => {
        const prefix = new URL(request.url).searchParams.get("name_prefix");
        const found = prefix === null ? [inactiveAgent("ag_base", "base-ended")] : [inactiveAgent(`ag_${prefix}`, `${prefix}-archived`)];
        return HttpResponse.json({ as_of: "2026-12-27T00:00:00Z", agents: found, ...(prefix === null ? { next: "cur_more" } : {}) });
      }),
      http.post("*/v1/ui/messages", async ({ request }) => {
        sent.push(await request.json() as OutgoingMessage);
        return new HttpResponse(null, { status: 204 });
      }),
    );
  }

  it("keeps an inactive recipient that a search found when the search ends", async () => {
    const user = userEvent.setup();
    window.history.replaceState(null, "", "#/compose");
    const sent: OutgoingMessage[] = [];
    let hidden = 120;
    serveArchive(sent, () => hidden);
    let onWatchFrame: ((frame: WatchFrame) => void) | undefined;
    render(<App refreshGap={0} connect={(onFrame) => { onWatchFrame = onFrame; return () => {}; }} />);
    await screen.findByRole("heading", { level: 1, name: "New message" });
    const form = within(document.getElementById("compose")!);
    const listed = (name: string) => form.queryByRole("checkbox", { name: new RegExp(`^${name}`) });
    const search = form.getByRole("searchbox", { name: "Find recipients" });
    await user.click(form.getByRole("checkbox", { name: "Include inactive agents" }));
    for (const prefix of ["kimi", "codex"]) {
      await user.clear(search);
      await user.type(search, prefix);
      await user.click(await form.findByRole("checkbox", { name: new RegExp(`^${prefix}-archived`) }));
    }
    await user.clear(search);
    await waitFor(() => expect(listed("base-ended")).toBeVisible());
    expect(listed("kimi-archived")).toBeChecked();
    await user.click(listed("codex-archived")!);
    expect(listed("codex-archived")).not.toBeChecked();
    // Without inactive agents listed, only the chosen one stays, and it can be sent to.
    await user.click(form.getByRole("checkbox", { name: "Include inactive agents" }));
    expect(listed("codex-archived")).toBeNull();
    expect(listed("kimi-archived")).toBeChecked();
    expect(form.queryByRole("alert")).toBeNull();
    await user.type(form.getByRole("textbox", { name: "Subject" }), "Archive");
    await user.type(form.getByRole("textbox", { name: "Message" }), "Where is it?");
    await user.click(form.getByRole("button", { name: "Review" }));
    await user.click(form.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(sent.map((message) => message.to)).toEqual([["ag_kimi"]]));

    // When the hub hides no agent any more, a recipient that it doesn't list has left it.
    await user.click(form.getByRole("checkbox", { name: "Include inactive agents" }));
    await user.click(await form.findByRole("checkbox", { name: /^kimi-archived/ }));
    hidden = 0;
    onWatchFrame?.({ cursor: 11, kind: "changed" });
    expect(await form.findByRole("alert")).toHaveTextContent("ag_kimi");
  });

  it("keeps an inactive recipient that a member's search found for a reply", async () => {
    const user = userEvent.setup();
    const sent: OutgoingMessage[] = [];
    serveArchive(sent, () => 120);
    server.use(
      http.get("*/v1/ui/session", () => HttpResponse.json({
        account: { id: "ca_member", username: "member-one", role: "member", disabled: false, display_name: "Member One", ui_locale: "en", correspondence_locale: "en", edit_revision: 1 },
        csrf: "member-csrf",
        created_ms: 1,
        expires_ms: 2,
      })),
      http.get("*/v1/ui/threads/ms_root", () => HttpResponse.json({
        ...threadDetail,
        messages: [{ ...threadDetail.messages[0]!, repository_id: "rp_iris" }],
      })),
    );
    render(<App connect={() => () => {}} />);
    await user.click(await screen.findByRole("button", { name: /Rollout check/ }));
    const form = within((await screen.findByRole("heading", { name: "Reply" })).closest("form")!);
    const search = form.getByRole("searchbox", { name: "Find recipients" });
    await user.click(form.getByRole("checkbox", { name: "Include inactive agents" }));
    // The reply is untouched here, so each new list of agents suggests its recipient again.
    await user.type(search, "kimi");
    await user.click(await form.findByRole("checkbox", { name: /^kimi-archived/ }));
    await user.clear(search);
    expect(await form.findByRole("checkbox", { name: /^base-ended/ })).toBeVisible();
    expect(form.getByRole("checkbox", { name: /^kimi-archived/ })).toBeChecked();
    expect(form.queryByRole("alert")).toBeNull();
    await user.type(form.getByRole("textbox", { name: "Message" }), "Where is it?");
    await user.click(form.getByRole("button", { name: "Review" }));
    await user.click(form.getByRole("button", { name: "Reply" }));
    await waitFor(() => expect(sent.map((message) => message.to.includes("ag_kimi"))).toEqual([true]));
  });
});
