import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, expect, it, vi } from "vitest";

import { App } from "./App";
import type { ThreadSummary, WatchFrame } from "./api";
import { server, threadDetail, threadsPage } from "./test/server";
import { sentence } from "./test/text";

afterEach(() => {
  vi.restoreAllMocks();
});

it("shows one row per matching thread with sender, time, and plain-text excerpt, supports relevance sort, and scrolls to, marks, and acknowledges the matched thread on open", async () => {
  const user = userEvent.setup();
  const reads: Array<{ id: string; body: unknown }> = [];
  let acked = false;
  const requests: Array<{ q: string | null; agent: string | null; sort: string | null; before: string | null }> = [];
  const newestFirst: ThreadSummary = {
    id: "ms_newer",
    subject: "Weekly notes",
    participants: ["codex-host", "human"],
    count: 2,
    last_at: "2026-11-06T12:00:00Z",
    unread: 0,
    match: {
      message_id: "ms_newer_match",
      sender: "codex-host",
      created_at: "2026-11-06T11:30:00Z",
      snippet: "Mentioned decision in passing. **raw markdown**",
    },
  };
  const relevantFirst: ThreadSummary = {
    id: "ms_root",
    subject: "Release decision",
    participants: ["claude-host", "human"],
    count: 2,
    last_at: "2026-11-06T10:15:00Z",
    unread: 1,
    match: {
      message_id: "ms_approved",
      sender: "claude-host",
      sender_account_id: "ca_grace",
      sender_username: "grace",
      sender_display_name: "Grace Hopper",
      created_at: "2026-11-06T10:05:00Z",
      snippet: "<script>alert(1)</script> Friday decision is final.",
    },
  };
  server.use(
    http.get("*/v1/ui/threads", ({ request }) => {
      const params = new URL(request.url).searchParams;
      const q = params.get("q");
      const sort = params.get("sort");
      const before = params.get("before");
      if (q === null) {
        return HttpResponse.json(threadsPage);
      }
      requests.push({ q, agent: params.get("agent"), sort, before });
      if (q === "nothing") {
        return HttpResponse.json({ threads: [] });
      }
      if (sort === "relevance") {
        return HttpResponse.json(before === null ? { threads: [relevantFirst], next: "rel-page-2" } : { threads: [newestFirst] });
      }
      return HttpResponse.json(before === null ? { threads: [newestFirst], next: "newest-page-2" } : { threads: [relevantFirst] });
    }),
    http.get("*/v1/ui/threads/:id", () => HttpResponse.json({
      ...threadDetail,
      id: "ms_root",
      high_water_message_id: "ms_approved",
      messages: [
        ...threadDetail.messages.map((message) => ({
          ...message,
          recipients: [{ name: "human", state: acked ? "acked" : "pending" }],
        })),
        {
          ...threadDetail.messages[0],
          id: "ms_approved",
          sender: "claude-host",
          sender_account_id: "ca_grace",
          sender_username: "grace",
          sender_display_name: "Grace Hopper",
          recipients: [{ name: "human", state: acked ? "acked" : "pending" }],
          subject: "Re: Release decision",
          body: "Friday is final. Deploy after lunch.",
          created_at: "2026-11-06T10:05:00Z",
        },
      ],
    })),
    http.post("*/v1/ui/threads/:id/read/:message", async ({ params, request }) => {
      acked = true;
      reads.push({ id: String(params.id), body: await request.json() });
      return HttpResponse.json({ read: 1 });
    }),
  );

  const originalScroll = HTMLElement.prototype.scrollIntoView;
  const scrolled = vi.fn();
  HTMLElement.prototype.scrollIntoView = scrolled;
  try {
    render(<App connect={() => () => {}} />);
    const field = await screen.findByRole("searchbox", { name: "Search mail" });
    await user.type(field, "decision");
    await user.click(screen.getByRole("button", { name: "Search" }));

    expect(await screen.findByRole("heading", { name: "Search results" })).toBeVisible();
    expect(screen.getByText(newestFirst.match!.snippet)).toBeVisible();
    // Markdown and HTML inside excerpts are plain text, never rendered as tags or markup.
    expect(document.querySelector(".message-search-snippet strong")).toBeNull();
    expect(requests).toEqual([{ q: "decision", agent: "human", sort: null, before: null }]);
    expect(window.location.hash).toBe("#/messages?q=decision");

    await user.click(screen.getByRole("button", { name: "Older matches" }));
    expect(await screen.findByRole("button", { name: /Open thread: Release decision/ })).toBeVisible();
    expect(requests.at(-1)).toEqual({ q: "decision", agent: "human", sort: null, before: "newest-page-2" });
    expect(screen.getByText(sentence("Grace Hopper via claude-host"))).toBeVisible();
    expect(document.querySelector(".message-search-snippet script")).toBeNull();
    expect(screen.getByText(relevantFirst.match!.snippet)).toBeVisible();
    expect(screen.queryByRole("button", { name: "Older matches" })).toBeNull();

    // Switch to relevance sort: URL updates, results reorder, pagination uses relevance cursor label.
    const sortSelect = screen.getByRole("combobox", { name: "Sort" });
    await user.selectOptions(sortSelect, "relevance");
    await waitFor(() => expect(window.location.hash).toBe("#/messages?q=decision&sort=relevance"));
    expect(await screen.findByRole("button", { name: "More matching threads" })).toBeVisible();
    expect(requests.at(-1)).toEqual({ q: "decision", agent: "human", sort: "relevance", before: null });
    await user.click(screen.getByRole("button", { name: "More matching threads" }));
    expect(requests.at(-1)).toEqual({ q: "decision", agent: "human", sort: "relevance", before: "rel-page-2" });

    // Click top relevant result: opens thread at matching message, scrolls & marks it, and acknowledges.
    const topResult = screen.getByRole("button", { name: /Open thread: Release decision/ });
    await user.click(topResult);
    const exact = (await screen.findByText("Friday is final. Deploy after lunch.")).closest("article");
    expect(exact).toHaveFocus();
    expect(exact).toHaveAttribute("data-linked-message", "yes");
    expect(scrolled).toHaveBeenCalledWith({ block: "center" });
    expect(topResult).toHaveAttribute("aria-current", "true");
    expect(window.location.hash).toBe("#/messages/thread/ms_root/message/ms_approved?q=decision&sort=relevance");
    await waitFor(() => expect(reads).toEqual([{ id: "ms_root", body: { repository_id: "", last_message_id: "ms_approved", message_ids: ["ms_root", "ms_approved"] } }]));
    expect(screen.queryByRole("button", { name: "Mark as read" })).toBeNull();

    // Clicking the already-open result re-scrolls and focuses without extra reads.
    scrolled.mockClear();
    await user.click(topResult);
    expect(exact).toHaveFocus();
    expect(scrolled).toHaveBeenCalledWith({ block: "center" });
    expect(reads).toHaveLength(1);

    await user.click(screen.getByRole("button", { name: "Back to threads" }));
    await waitFor(() => expect(topResult).toHaveFocus());
    expect(window.location.hash).toBe("#/messages?q=decision&sort=relevance");

    // Empty search clears list and shows empty search message.
    await user.clear(field);
    await user.type(field, "nothing");
    await user.click(screen.getByRole("button", { name: "Search" }));
    expect(await screen.findByText("No matching messages.")).toBeVisible();
    expect(screen.queryByText(relevantFirst.match!.snippet)).toBeNull();

    // Clearing query resets relevance sort back to default newest and removes sort from hash.
    await user.clear(field);
    await user.click(screen.getByRole("button", { name: "Search" }));
    await waitFor(() => expect(window.location.hash).toBe("#/messages"));
    expect(screen.queryByRole("combobox", { name: "Sort" })).toBeNull();
    expect(reads).toHaveLength(1);
  } finally {
    HTMLElement.prototype.scrollIntoView = originalScroll;
  }
});

it("restores sort mode from the URL hash on initial load and updates on navigation", async () => {
  const requests: Array<string | null> = [];
  server.use(
    http.get("*/v1/ui/threads", ({ request }) => {
      const params = new URL(request.url).searchParams;
      requests.push(params.get("sort"));
      return HttpResponse.json(params.has("q")
        ? {
          threads: [{
            ...threadsPage.threads[0]!,
            match: {
              message_id: "ms_root",
              sender: "claude-host",
              created_at: "2026-11-06T10:05:00Z",
              snippet: "Decision.",
            },
          }],
        }
        : threadsPage);
    }),
  );
  window.history.replaceState(null, "", "#/messages?q=decision&sort=relevance");
  render(<App connect={() => () => {}} />);
  expect(await screen.findByRole("combobox", { name: "Sort" })).toHaveValue("relevance");
  await waitFor(() => expect(requests.at(-1)).toBe("relevance"));

  await act(async () => {
    window.history.pushState(null, "", "#/messages?q=decision");
    window.dispatchEvent(new PopStateEvent("popstate"));
  });
  await waitFor(() => expect(screen.getByRole("combobox", { name: "Sort" })).toHaveValue("newest"));
  await waitFor(() => expect(requests.at(-1)).toBeNull());
});

it("renders matched author label using username fallback when display name is blank", async () => {
  const user = userEvent.setup();
  server.use(
    http.get("*/v1/ui/threads", ({ request }) => new URL(request.url).searchParams.has("q")
      ? HttpResponse.json({
        threads: [{
          ...threadsPage.threads[0],
          match: {
            message_id: "ms_root",
            sender: "claude-host",
            sender_account_id: "ca_no_display",
            sender_username: "alice",
            sender_display_name: "",
            created_at: "2026-11-06T10:05:00Z",
            snippet: "Matched snippet.",
          },
        }],
      })
      : HttpResponse.json(threadsPage)),
  );
  render(<App connect={() => () => {}} />);
  await user.type(await screen.findByRole("searchbox", { name: "Search mail" }), "Matched");
  await user.click(screen.getByRole("button", { name: "Search" }));
  expect(await screen.findByText(sentence("alice via claude-host"))).toBeVisible();
});

it("removes old snippets and their cursor when a new repository scope is refused", async () => {
  const user = userEvent.setup();
  server.use(http.get("*/v1/ui/threads", ({ request }) => {
    const params = new URL(request.url).searchParams;
    if (params.has("repository_id")) {
      return HttpResponse.json({ error: { code: "not_found", message: "unknown repository" } }, { status: 404 });
    }
    if (params.has("q")) {
      return HttpResponse.json({
        threads: [{
          ...threadsPage.threads[0],
          match: {
            message_id: "ms_root",
            sender: "claude-host",
            created_at: "2026-11-06T10:05:00Z",
            snippet: "Earlier result excerpt.",
          },
        }],
        next: "previous-scope-cursor",
      });
    }
    return HttpResponse.json(threadsPage);
  }));
  render(<App connect={() => () => {}} />);
  await user.type(await screen.findByRole("searchbox", { name: "Search mail" }), "result");
  await user.click(screen.getByRole("button", { name: "Search" }));
  expect(await screen.findByText("Earlier result excerpt.")).toBeVisible();
  expect(screen.getByRole("button", { name: "Older matches" })).toBeVisible();
  await user.selectOptions(screen.getByRole("combobox", { name: "Repository" }), "rp_iris");
  expect(await screen.findByRole("alert")).toHaveTextContent("Iris could not load this view.");
  expect(screen.queryByText("Earlier result excerpt.")).toBeNull();
  expect(screen.queryByRole("button", { name: "Older matches" })).toBeNull();
});

it("clears snippets when the hub refuses a refresh of the same search", async () => {
  const user = userEvent.setup();
  let forbidden = false;
  let refresh!: (frame: WatchFrame) => void;
  server.use(http.get("*/v1/ui/threads", ({ request }) => {
    if (!new URL(request.url).searchParams.has("q")) {
      return HttpResponse.json(threadsPage);
    }
    return forbidden
      ? new HttpResponse(null, { status: 403 })
      : HttpResponse.json({
        threads: [{
          ...threadsPage.threads[0],
          match: {
            message_id: "ms_root",
            sender: "claude-host",
            created_at: "2026-11-06T10:05:00Z",
            snippet: "A previously permitted excerpt.",
          },
        }],
      });
  }));
  render(<App refreshGap={0} connect={(onFrame) => { refresh = onFrame; return () => {}; }} />);
  await user.type(await screen.findByRole("searchbox", { name: "Search mail" }), "excerpt");
  await user.click(screen.getByRole("button", { name: "Search" }));
  expect(await screen.findByText("A previously permitted excerpt.")).toBeVisible();
  forbidden = true;
  act(() => refresh({ cursor: 2, kind: "changed" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("Iris could not load this view.");
  expect(screen.queryByText("A previously permitted excerpt.")).toBeNull();
});

it("opens a thread search result without match metadata and acknowledges unread messages", async () => {
  const user = userEvent.setup();
  const reads: Array<{ id: string; body: unknown }> = [];
  let acked = false;
  server.use(
    http.get("*/v1/ui/threads", ({ request }) => new URL(request.url).searchParams.has("q")
      ? HttpResponse.json({ threads: threadsPage.threads.map((thread) => ({ ...thread, subject: "Legacy search result" })) })
      : HttpResponse.json(threadsPage)),
    http.get("*/v1/ui/threads/:id", () => HttpResponse.json({
      ...threadDetail,
      messages: threadDetail.messages.map((message) => ({
        ...message,
        recipients: [{ name: "human", state: acked ? "acked" : "pending" }],
      })),
    })),
    http.post("*/v1/ui/threads/:id/read/:message", async ({ params, request }) => {
      acked = true;
      reads.push({ id: String(params.id), body: await request.json() });
      return HttpResponse.json({ read: 1 });
    }),
  );
  render(<App connect={() => () => {}} />);
  await user.type(await screen.findByRole("searchbox", { name: "Search mail" }), "release");
  await user.click(screen.getByRole("button", { name: "Search" }));
  const result = await screen.findByRole("button", { name: /Open thread: Legacy search result/ });
  await user.click(result);
  const title = await screen.findByRole("heading", { name: "Rollout check" });
  expect(title).toHaveFocus();
  await waitFor(() => expect(reads).toEqual([{ id: "ms_root", body: { repository_id: "", last_message_id: "ms_root", message_ids: ["ms_root"] } }]));
  expect(screen.queryByRole("button", { name: "Mark as read" })).toBeNull();
  await user.click(result);
  expect(title).toHaveFocus();
  expect(window.location.hash).toBe("#/messages/thread/ms_root?q=release");
  expect(reads).toHaveLength(1);
});

it("announces search results politely and waits for the inbox after the search is cleared", async () => {
  const user = userEvent.setup();
  let holdThreads = false;
  let releaseThreads!: () => void;
  const released = new Promise<void>((resolve) => { releaseThreads = resolve; });
  server.use(
    http.get("*/v1/ui/threads", async ({ request }) => {
      if (new URL(request.url).searchParams.get("q") === "nothing") {
        return HttpResponse.json({ threads: [] });
      }
      if (holdThreads) {
        await released;
      }
      return HttpResponse.json(threadsPage);
    }),
  );
  render(<App connect={() => () => {}} />);
  const field = await screen.findByRole("searchbox", { name: "Search mail" });
  const list = document.querySelector<HTMLElement>(".thread-list")!;
  expect(await screen.findByRole("button", { name: /Rollout check/ })).toBeVisible();
  expect(list).not.toHaveAttribute("aria-live");

  await user.type(field, "nothing");
  await user.click(screen.getByRole("button", { name: "Search" }));
  const empty = await screen.findByText("No matching messages.");
  expect(list).toHaveAttribute("aria-live", "polite");
  expect(list).toContainElement(empty);
  expect(within(list).queryByText(/Choose a conversation/)).toBeNull();

  holdThreads = true;
  await user.clear(field);
  await user.click(screen.getByRole("button", { name: "Search" }));
  await waitFor(() => expect(screen.queryByText("No matching messages.")).toBeNull());
  expect(screen.getByRole("status")).toHaveTextContent("Loading messages…");
  expect(list).toHaveAttribute("aria-busy", "true");
  expect(list).not.toHaveAttribute("aria-live");
  expect(screen.queryByText("No conversations with you yet")).toBeNull();

  await act(async () => {
    releaseThreads();
    await released;
  });
  expect(await screen.findByRole("button", { name: /Rollout check/ })).toBeVisible();
  expect(screen.queryByText("Loading messages…")).toBeNull();
  expect(list).toHaveAttribute("aria-busy", "false");
});

it("does not acknowledge a search-matched thread loaded from URL hash or popstate and keeps Mark as read", async () => {
  const user = userEvent.setup();
  const reads = vi.fn();
  const searchResult: ThreadSummary = {
    id: "ms_root",
    subject: "Release decision",
    participants: ["claude-host", "human"],
    count: 2,
    last_at: "2026-11-06T10:15:00Z",
    unread: 1,
    match: {
      message_id: "ms_approved",
      sender: "claude-host",
      created_at: "2026-11-06T10:05:00Z",
      snippet: "Friday decision is final.",
    },
  };
  server.use(
    http.get("*/v1/ui/threads", ({ request }) => HttpResponse.json(
      new URL(request.url).searchParams.has("q") ? { threads: [searchResult] } : threadsPage,
    )),
    http.get("*/v1/ui/threads/:id", () => HttpResponse.json({
      ...threadDetail,
      id: "ms_root",
      high_water_message_id: "ms_approved",
      messages: [
        ...threadDetail.messages,
        {
          ...threadDetail.messages[0]!,
          id: "ms_approved",
          sender: "claude-host",
          recipients: [{ name: "human", state: "pending" }],
          subject: "Re: Release decision",
          body: "Friday is final. Deploy after lunch.",
          created_at: "2026-11-06T10:05:00Z",
        },
      ],
    })),
    http.post("*/v1/ui/threads/:id/read/:message", () => {
      reads();
      return HttpResponse.json({ read: 1 });
    }),
  );

  // 1. Initial hash load records no read and shows Mark as read.
  window.history.replaceState(null, "", "#/messages/thread/ms_root/message/ms_approved?q=decision&sort=relevance");
  render(<App connect={() => () => {}} />);
  const exact = (await screen.findByText("Friday is final. Deploy after lunch.")).closest("article");
  expect(exact).toHaveAttribute("data-linked-message", "yes");
  expect(reads).not.toHaveBeenCalled();
  expect(screen.getByRole("button", { name: "Mark as read" })).toBeVisible();

  // 2. Navigating back to the list and returning via popstate Back also records no read.
  await user.click(screen.getByRole("button", { name: "Back to threads" }));
  await waitFor(() => expect(window.location.hash).toBe("#/messages?q=decision&sort=relevance"));
  window.history.back();
  await waitFor(() => expect(window.location.hash).toBe("#/messages/thread/ms_root/message/ms_approved?q=decision&sort=relevance"));
  expect((await screen.findByText("Friday is final. Deploy after lunch.")).closest("article")).toHaveAttribute("data-linked-message", "yes");
  expect(reads).not.toHaveBeenCalled();
  expect(screen.getByRole("button", { name: "Mark as read" })).toBeVisible();

  // 3. Explicitly clicking the search result row while that restored thread is open DOES acknowledge.
  await user.click(screen.getByRole("button", { name: /Open thread: Release decision/ }));
  await waitFor(() => expect(reads).toHaveBeenCalledTimes(1));
  expect(screen.queryByRole("button", { name: "Mark as read" })).toBeNull();
});

it("falls back to newest sort with a neutral notice when the hub ignores relevance and returns rows without match", async () => {
  const user = userEvent.setup();
  server.use(
    http.get("*/v1/ui/threads", ({ request }) => {
      if (new URL(request.url).searchParams.get("q") === "nothing") {
        return HttpResponse.json({ threads: [] });
      }
      return HttpResponse.json(threadsPage);
    }),
  );
  render(<App connect={() => () => {}} />);
  const field = await screen.findByRole("searchbox", { name: "Search mail" });
  await user.type(field, "rollout");
  await user.click(screen.getByRole("button", { name: "Search" }));
  const sortSelect = await screen.findByRole("combobox", { name: "Sort" });
  await user.selectOptions(sortSelect, "relevance");

  await waitFor(() => expect(sortSelect).toHaveValue("newest"));
  expect(window.location.hash).toBe("#/messages?q=rollout");
  expect(await screen.findByRole("status")).toHaveTextContent("This hub cannot rank by relevance; showing newest first.");
  expect(screen.getByRole("button", { name: /Open thread: Rollout check/ })).toBeVisible();

  // Empty results under relevance sort do not falsely trigger the hub-capability notice.
  await user.selectOptions(sortSelect, "relevance");
  await waitFor(() => expect(sortSelect).toHaveValue("newest"));
  await user.clear(field);
  await user.type(field, "nothing");
  await user.click(screen.getByRole("button", { name: "Search" }));
  expect(await screen.findByText("No matching messages.")).toBeVisible();
  await user.selectOptions(screen.getByRole("combobox", { name: "Sort" }), "relevance");
  await waitFor(() => expect(window.location.hash).toBe("#/messages?q=nothing&sort=relevance"));
  expect(await screen.findByText("No matching messages.")).toBeVisible();
  expect(screen.getByRole("combobox", { name: "Sort" })).toHaveValue("relevance");
  expect(screen.queryByRole("status")).toBeNull();
});

it("shows agent labels and correspondence language labels on search match authors", async () => {
  const user = userEvent.setup();
  const threads: ThreadSummary[] = [
    {
      id: "ms_agent",
      subject: "Agent match",
      participants: ["codex-host", "human"],
      participant_labels: { "codex-host": "Zebra" },
      count: 1,
      last_at: "2026-11-06T12:00:00Z",
      unread: 0,
      match: {
        message_id: "ms_agent_hit",
        sender: "codex-host",
        created_at: "2026-11-06T12:00:00Z",
        snippet: "Matching agent note",
      },
    },
    {
      id: "ms_person",
      subject: "Person match",
      participants: ["human", "claude-host"],
      count: 1,
      last_at: "2026-11-06T11:00:00Z",
      unread: 0,
      match: {
        message_id: "ms_person_hit",
        sender: "human",
        sender_account_id: "ca_grace",
        sender_username: "grace",
        sender_display_name: "Grace Hopper",
        sender_correspondence_locale: "pl",
        created_at: "2026-11-06T11:00:00Z",
        snippet: "Matching person note",
      },
    },
    {
      id: "ms_assistant",
      subject: "Assistant match",
      participants: ["human", "claude-host"],
      count: 1,
      last_at: "2026-11-06T10:00:00Z",
      unread: 0,
      match: {
        message_id: "ms_assistant_hit",
        sender: "human",
        sender_account_id: "ca_grace",
        sender_username: "grace",
        sender_display_name: "Grace Hopper",
        sender_connector: "ChatGPT",
        created_at: "2026-11-06T10:00:00Z",
        snippet: "Matching assistant note",
      },
    },
  ];
  server.use(
    http.get("*/v1/ui/threads", ({ request }) => {
      if (new URL(request.url).searchParams.get("q") === null) {
        return HttpResponse.json(threadsPage);
      }
      return HttpResponse.json({ threads });
    }),
  );
  render(<App connect={() => () => {}} />);
  await user.type(await screen.findByRole("searchbox", { name: "Search mail" }), "Matching");
  await user.click(screen.getByRole("button", { name: "Search" }));
  expect(await screen.findByText("Matching agent note")).toBeVisible();
  const agentMeta = screen.getByText("Zebra", { selector: ".thread-match-meta .agent-label" }).parentElement!;
  expect(agentMeta).toHaveTextContent("codex-host agent label: Zebra");
  expect(within(agentMeta).getByText("Zebra")).toHaveAccessibleDescription("Agent's self-chosen label");
  expect(screen.getByText(sentence("Grace Hopper via human (pl)"), { selector: ".thread-match-meta span" })).toBeVisible();
  expect(screen.getByText(sentence("Grace Hopper via ChatGPT"), { selector: ".thread-match-meta span" })).toBeVisible();
});
