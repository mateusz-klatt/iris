import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { describe, expect, it } from "vitest";

import { App } from "./App";
import { RepositoryDetails } from "./RepositoryDetails";
import type { Agent, Overview, Repository, WatchFrame } from "./api";
import { server, sessionOverview } from "./test/server";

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

    // Search while hasMore is true triggers server prefix lookup (first fails cleanly, next duplicates page1, next adds deep archive).
    const searchInput = within(fleetAgents).getByRole("searchbox", { name: "Find an agent" });
    await user.type(searchInput, "z");
    await waitFor(() => expect(agentRequests.some((r) => r.name_prefix === "z")).toBe(true));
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
});
