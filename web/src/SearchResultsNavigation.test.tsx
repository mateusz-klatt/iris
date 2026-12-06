import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, expect, it, vi } from "vitest";

import { App } from "./App";
import type { ThreadSummary, WatchFrame } from "./api";
import { server, threadDetail, threadsPage } from "./test/server";

afterEach(() => {
  vi.restoreAllMocks();
});

it("shows one row per matching thread with sender, time, and plain-text excerpt, supports relevance sort, and scrolls to and marks the best match without auto-acknowledging", async () => {
  const user = userEvent.setup();
  const reads = vi.fn();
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
        ...threadDetail.messages,
        {
          ...threadDetail.messages[0],
          id: "ms_approved",
          sender: "claude-host",
          sender_account_id: "ca_grace",
          sender_username: "grace",
          sender_display_name: "Grace Hopper",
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
    expect(screen.getByText("Grace Hopper via claude-host")).toBeVisible();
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

    // Click top relevant result: opens thread at matching message, scrolls & marks it, does not auto-ack.
    const topResult = screen.getByRole("button", { name: /Open thread: Release decision/ });
    await user.click(topResult);
    const exact = (await screen.findByText("Friday is final. Deploy after lunch.")).closest("article");
    expect(exact).toHaveFocus();
    expect(exact).toHaveAttribute("data-linked-message", "yes");
    expect(scrolled).toHaveBeenCalledWith({ block: "center" });
    expect(topResult).toHaveAttribute("aria-current", "true");
    expect(window.location.hash).toBe("#/messages/thread/ms_root/message/ms_approved?q=decision&sort=relevance");
    expect(reads).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "Mark as read" })).toBeVisible();

    // Clicking the already-open result re-scrolls and focuses without extra reads.
    scrolled.mockClear();
    await user.click(topResult);
    expect(exact).toHaveFocus();
    expect(scrolled).toHaveBeenCalledWith({ block: "center" });
    expect(reads).not.toHaveBeenCalled();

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
    expect(reads).not.toHaveBeenCalled();
  } finally {
    HTMLElement.prototype.scrollIntoView = originalScroll;
  }
});

it("restores sort mode from the URL hash on initial load and updates on navigation", async () => {
  const requests: Array<string | null> = [];
  server.use(
    http.get("*/v1/ui/threads", ({ request }) => {
      requests.push(new URL(request.url).searchParams.get("sort"));
      return HttpResponse.json(threadsPage);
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
  expect(await screen.findByText("alice via claude-host")).toBeVisible();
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

it("opens a thread search result without match metadata without acknowledging unread messages", async () => {
  const user = userEvent.setup();
  const reads = vi.fn();
  server.use(
    http.get("*/v1/ui/threads", ({ request }) => new URL(request.url).searchParams.has("q")
      ? HttpResponse.json({ threads: threadsPage.threads.map((thread) => ({ ...thread, subject: "Legacy search result" })) })
      : HttpResponse.json(threadsPage)),
    http.post("*/v1/ui/threads/:id/read/:message", () => {
      reads();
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
  await user.click(result);
  expect(title).toHaveFocus();
  expect(window.location.hash).toBe("#/messages/thread/ms_root?q=release");
  expect(reads).not.toHaveBeenCalled();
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
  expect(list).toHaveAttribute("aria-busy", "true");
  expect(list).not.toHaveAttribute("aria-live");
  expect(screen.queryByText("No conversations with you yet")).toBeNull();

  await act(async () => {
    releaseThreads();
    await released;
  });
  expect(await screen.findByRole("button", { name: /Rollout check/ })).toBeVisible();
  expect(list).toHaveAttribute("aria-busy", "false");
});
