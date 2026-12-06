import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { expect, it, vi } from "vitest";

import { App } from "./App";
import * as api from "./api";
import type { MessageSearchHit, WatchFrame } from "./api";
import { server, threadDetail, threadsPage } from "./test/server";

it("pages matching messages and opens the exact result without acknowledging the thread", async () => {
  const user = userEvent.setup();
  const reads = vi.fn();
  const searchRequests: Array<{ q: string | null; agent: string | null; before: string | null }> = [];
  const first: MessageSearchHit = {
    thread_id: "ms_root",
    message_id: "ms_root",
    subject: "Decision first discussed",
    snippet: "Pencilled in for Tuesday.",
    created_at: "2026-11-06T10:05:00Z",
  };
  const second: MessageSearchHit = {
    ...first,
    message_id: "ms_approved",
    subject: "Decision approved",
    snippet: "Friday is final.",
  };
  server.use(
    http.get("*/v1/ui/message-search", ({ request }) => {
      const params = new URL(request.url).searchParams;
      const q = params.get("q");
      const before = params.get("before");
      searchRequests.push({ q, agent: params.get("agent"), before });
      if (q === "nothing") {
        return HttpResponse.json({ results: [] });
      }
      return HttpResponse.json(before === null ? { results: [first], next: "older-match" } : { results: [second] });
    }),
    http.get("*/v1/ui/threads/:id", () => HttpResponse.json({
      ...threadDetail,
      high_water_message_id: second.message_id,
      messages: [
        ...threadDetail.messages,
        { ...threadDetail.messages[0], id: second.message_id, subject: second.subject, body: "Friday is final. Deploy after lunch." },
      ],
    })),
    http.post("*/v1/ui/threads/:id/read/:message", () => {
      reads();
      return HttpResponse.json({ read: 1 });
    }),
  );
  render(<App connect={() => () => {}} />);
  const field = await screen.findByRole("searchbox", { name: "Search mail" });
  await user.type(field, "decision");
  await user.click(screen.getByRole("button", { name: "Search" }));

  expect(await screen.findByRole("heading", { name: "Search results" })).toBeVisible();
  expect(screen.getByText(first.snippet)).toBeVisible();
  expect(searchRequests).toEqual([{ q: "decision", agent: "human", before: null }]);
  await user.click(screen.getByRole("button", { name: "Older matches" }));
  const result = await screen.findByRole("button", { name: /Open message: Decision approved/ });
  expect(searchRequests.at(-1)).toEqual({ q: "decision", agent: "human", before: "older-match" });
  expect(screen.getByText(first.snippet)).toBeVisible();
  expect(screen.queryByRole("button", { name: "Older matches" })).toBeNull();

  await user.click(result);
  const exact = (await screen.findByText("Friday is final. Deploy after lunch.")).closest("article");
  expect(exact).toHaveFocus();
  expect(result).toHaveAttribute("aria-current", "true");
  expect(window.location.hash).toBe("#/messages/thread/ms_root/message/ms_approved?q=decision");
  expect(reads).not.toHaveBeenCalled();

  await user.click(result);
  expect(exact).toHaveFocus();
  expect(reads).not.toHaveBeenCalled();
  await user.click(screen.getByRole("button", { name: "Back to threads" }));
  await waitFor(() => expect(result).toHaveFocus());
  expect(window.location.hash).toBe("#/messages?q=decision");

  await user.clear(field);
  await user.type(field, "nothing");
  await user.click(screen.getByRole("button", { name: "Search" }));
  expect(await screen.findByText("No matching messages.")).toBeVisible();
  expect(screen.queryByText(first.snippet)).toBeNull();
  expect(reads).not.toHaveBeenCalled();
});

it("ignores an older-hub fallback that arrives after the search was replaced", async () => {
  const user = userEvent.setup();
  const threads = vi.spyOn(api, "listThreads");
  let resolveFirst!: (result: Response) => void;
  const first = new Promise<Response>((resolve) => { resolveFirst = resolve; });
  let started = false;
  server.use(http.get("*/v1/ui/message-search", ({ request }) => {
    if (new URL(request.url).searchParams.get("q") === "stale") {
      started = true;
      return first;
    }
    return HttpResponse.json({ results: [] });
  }));
  try {
    render(<App connect={() => () => {}} />);
    const field = await screen.findByRole("searchbox", { name: "Search mail" });
    await user.type(field, "stale");
    await user.click(screen.getByRole("button", { name: "Search" }));
    await waitFor(() => expect(started).toBe(true));
    await user.clear(field);
    await user.type(field, "current");
    await user.click(screen.getByRole("button", { name: "Search" }));
    expect(await screen.findByText("No matching messages.")).toBeVisible();

    await act(async () => {
      resolveFirst(HttpResponse.json({ error: { code: "not_found", message: "unknown console route" } }, { status: 404 }));
      await first;
    });
    expect(screen.getByText("No matching messages.")).toBeVisible();
    expect(threads.mock.calls.some(([query]) => query.q === "stale")).toBe(false);
  } finally {
    threads.mockRestore();
  }
});

it("removes old snippets and their cursor when a new repository scope is refused", async () => {
  const user = userEvent.setup();
  server.use(http.get("*/v1/ui/message-search", ({ request }) => {
    if (new URL(request.url).searchParams.has("repository_id")) {
      return HttpResponse.json({ error: { code: "not_found", message: "unknown repository" } }, { status: 404 });
    }
    return HttpResponse.json({
      results: [{
        thread_id: "ms_root", message_id: "ms_root", subject: "Previous scope result",
        snippet: "Earlier result excerpt.", created_at: "2026-11-06T10:05:00Z",
      }],
      next: "previous-scope-cursor",
    });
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
  server.use(http.get("*/v1/ui/message-search", () => forbidden
    ? new HttpResponse(null, { status: 403 })
    : HttpResponse.json({
      results: [{
        thread_id: "ms_root", message_id: "ms_root", subject: "Matching message",
        snippet: "A previously permitted excerpt.", created_at: "2026-11-06T10:05:00Z",
      }],
    })));
  render(<App refreshGap={0} connect={(onFrame) => { refresh = onFrame; return () => {}; }} />);
  await user.type(await screen.findByRole("searchbox", { name: "Search mail" }), "excerpt");
  await user.click(screen.getByRole("button", { name: "Search" }));
  expect(await screen.findByText("A previously permitted excerpt.")).toBeVisible();
  forbidden = true;
  act(() => refresh({ cursor: 2, kind: "changed" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("Iris could not load this view.");
  expect(screen.queryByText("A previously permitted excerpt.")).toBeNull();
});

it("opens a legacy thread search result without acknowledging unread messages", async () => {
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
    http.get("*/v1/ui/message-search", () => HttpResponse.json({ results: [] })),
    http.get("*/v1/ui/threads", async () => {
      if (holdThreads) {
        await released;
      }
      return HttpResponse.json(threadsPage);
    }),
  );
  render(<App connect={() => () => {}} />);
  const field = await screen.findByRole("searchbox", { name: "Search mail" });
  const list = document.querySelector(".thread-list")!;
  expect(await screen.findByRole("button", { name: /Rollout check/ })).toBeVisible();
  expect(list).not.toHaveAttribute("aria-live");

  await user.type(field, "nothing");
  await user.click(screen.getByRole("button", { name: "Search" }));
  const empty = await screen.findByText("No matching messages.");
  expect(list).toHaveAttribute("aria-live", "polite");
  expect(list).toContainElement(empty);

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
