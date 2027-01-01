import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { StrictMode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import type { AccountSession } from "./accountApi";
import type { DeliveryProblems, WatchFrame } from "./api";
import i18n, { englishTranslation, formatWhenShort } from "./i18n";
import { doctorReport, emptyOverview, operatorSession, server, sessionOverview, threadDetail, threadsPage } from "./test/server";

beforeEach(async () => { await i18n.changeLanguage("en"); });
afterEach(() => { vi.restoreAllMocks(); });

function mockVisibility(initial: DocumentVisibilityState) {
  const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue(initial);
  return (next: DocumentVisibilityState) => {
    visibility.mockReturnValue(next);
    act(() => document.dispatchEvent(new Event("visibilitychange")));
  };
}

function observeThreadReads(fetch = vi.spyOn(globalThis, "fetch")) {
  // Observe dispatch synchronously while MSW still handles the requests.
  return () => fetch.mock.calls.filter(([url, init]) => init?.method === "POST" && /\/read\/[^/]+$/.test(String(url)));
}

it("starts with operator conversations, keeps fleet activity separate and exposes shortcuts", async () => {
  const user = userEvent.setup();
  const requests: string[] = [];
  server.use(http.get("*/v1/ui/threads", ({ request }) => {
    requests.push(new URL(request.url).searchParams.get("agent") ?? "");
    return HttpResponse.json(threadsPage);
  }));
  render(<App connect={() => () => {}} />);
  expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
  await waitFor(() => expect(requests).toContain("human"));
  expect(screen.queryByRole("heading", { name: "Clients" })).toBeNull();
  expect(screen.queryByRole("textbox", { name: "Message" })).toBeNull();
  await user.click(screen.getByRole("button", { name: "All activity" }));
  await waitFor(() => expect(requests.at(-1)).toBe(""));
  await user.click(screen.getByRole("button", { name: /Unread for you/ }));
  await waitFor(() => expect(requests.at(-1)).toBe("human"));
  await user.click(screen.getByRole("button", { name: /Active agents/ }));
  expect(screen.getByRole("heading", { name: "Fleet" })).toBeVisible();
  await user.click(screen.getByRole("link", { name: "Iris" }));
  expect(screen.getByRole("heading", { name: "My messages" })).toBeVisible();
  await user.click(screen.getByRole("button", { name: /File reservations/ }));
  expect(screen.getByText("docs/api.md")).toBeVisible();
});

it("filters the fleet by activity and searchable context without losing inactive records", async () => {
  const user = userEvent.setup();
  server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({ ...sessionOverview, agents: [
    ...sessionOverview.agents,
    { ...sessionOverview.agents[0], id: "ag_old", name: "codex-laptop", state: "ended", host: "laptop", branch: "archive" },
  ] })));
  render(<App connect={() => () => {}} />);
  await user.click(await screen.findByRole("button", { name: /Fleet/ }));
  const table = screen.getByRole("table", { name: "Agents" });
  expect(within(table).getByRole("rowheader", { name: "claude-host" })).toBeVisible();
  expect(within(table).queryByRole("rowheader", { name: "codex-laptop" })).toBeNull();
  await user.click(screen.getByRole("checkbox", { name: "Include inactive agents" }));
  expect(within(table).getByRole("rowheader", { name: "codex-laptop" })).toBeVisible();
  const search = screen.getByRole("searchbox", { name: "Find an agent" });
  await user.type(search, "archive");
  expect(within(table).queryByRole("rowheader", { name: "claude-host" })).toBeNull();
  expect(within(table).getByRole("rowheader", { name: "codex-laptop" })).toBeVisible();
  await user.type(search, " missing");
  expect(screen.getByText("No agents match these filters.")).toBeVisible();
  await user.click(screen.getByText("Technical details"));
  expect(screen.getByText("iris-wt")).toBeVisible();
});

it("shares the activity toggle with repositories and keeps duplicate names distinct", async () => {
  const user = userEvent.setup();
  const activeId = "rp_0123456789abcdef0123456789abcde1";
  const inactiveId = "rp_0123456789abcdef0123456789abcde2";
  const uniqueName = "<img src=x onerror=alert(1)>";
  const agent = sessionOverview.agents[0]!;
  server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
    ...sessionOverview,
    repositories: [
      { ...sessionOverview.repositories[0]!, name: uniqueName },
      { id: inactiveId, name: "memories", aliases: [] },
      { id: activeId, name: "memories", aliases: [] },
      { id: "rp_empty", name: "empty repository", aliases: [] },
    ],
    agents: [
      agent,
      { ...agent, id: "ag_current", name: "current-agent", repository_id: activeId },
      { ...agent, id: "ag_current_2", name: "second-current-agent", repository_id: activeId },
      { ...agent, id: "ag_old", name: "old-agent", repository_id: inactiveId, state: "lost" },
    ],
  })));
  render(<App connect={() => () => {}} />);
  const fleet = await screen.findByRole("button", { name: /^Fleet/ });
  await user.click(fleet);
  const repositories = within(screen.getByRole("region", { name: "Repositories" }));
  const projects = within(repositories.getByRole("table", { name: "Repositories" }));
  const agents = within(screen.getByRole("table", { name: "Agents" }));
  const toggle = screen.getByRole("checkbox", { name: "Include inactive agents" });
  const visibleNames = () => projects.getAllByRole("rowheader").map((heading) => heading.textContent);

  expect(toggle).not.toBeChecked();
  expect(repositories.getByText("2 / 4")).toBeVisible();
  expect(visibleNames()).toEqual([uniqueName, `memories · ${activeId}`]);
  expect(projects.getByRole("rowheader", { name: uniqueName }).querySelector("img")).toBeNull();
  expect(agents.queryByRole("rowheader", { name: "old-agent" })).toBeNull();

  await user.click(toggle);
  expect(repositories.getByText("4 / 4")).toBeVisible();
  expect(visibleNames()).toEqual([uniqueName, `memories · ${inactiveId}`, `memories · ${activeId}`, "empty repository"]);
  expect(agents.getByRole("rowheader", { name: "old-agent" })).toBeVisible();
  expect(within(fleet).getByText("3")).toBeVisible();

  await user.click(screen.getByRole("button", { name: /^Claims/ }));
  await user.click(fleet);
  expect(toggle).toBeChecked();
  await user.click(toggle);
  expect(repositories.getByText("2 / 4")).toBeVisible();
  expect(visibleNames()).toEqual([uniqueName, `memories · ${activeId}`]);
  expect(agents.queryByRole("rowheader", { name: "old-agent" })).toBeNull();

  await user.type(screen.getByRole("searchbox", { name: "Find an agent" }), "old-agent");
  expect(screen.getByText("No agents match these filters.")).toBeVisible();
  expect(visibleNames()).toEqual([uniqueName, `memories · ${activeId}`]);
});

it("shows a zero repository count when every repository is inactive", async () => {
  const user = userEvent.setup();
  server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
    ...sessionOverview,
    agents: sessionOverview.agents.map((agent) => ({ ...agent, state: "ended" })),
  })));
  render(<App connect={() => () => {}} />);
  await user.click(await screen.findByRole("button", { name: /^Fleet/ }));
  const repositories = within(screen.getByRole("region", { name: "Repositories" }));
  expect(repositories.getByText("0 / 1")).toBeVisible();
  expect(repositories.queryByRole("table")).toBeNull();
  await user.click(screen.getByRole("checkbox", { name: "Include inactive agents" }));
  expect(repositories.getByText("1 / 1")).toBeVisible();
  expect(repositories.getByRole("rowheader", { name: "iris" })).toBeVisible();
});

it("retries a failed conversation and returns keyboard focus to its list row", async () => {
  const user = userEvent.setup();
  let fails = true;
  server.use(http.get("*/v1/ui/threads/:id", () => fails
    ? new HttpResponse(null, { status: 500 }) : HttpResponse.json(threadDetail)));
  render(<App connect={() => () => {}} />);
  const row = await screen.findByRole("button", { name: /Open thread: Rollout check/ });
  await user.click(row);
  expect(await screen.findByRole("alert")).toHaveTextContent("could not load");
  fails = false;
  await user.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByRole("heading", { name: "Rollout check" })).toHaveFocus();
  await user.click(screen.getByRole("button", { name: "Back to threads" }));
    await waitFor(() => expect(window.location.hash).toBe("#/messages"));
  expect(row).toHaveFocus();
  expect(screen.getByText("Choose a conversation")).toBeVisible();
});

it("keeps the conversation, edited reply and review when its selected row is opened again", async () => {
  const user = userEvent.setup();
  render(<App connect={() => () => {}} />);
  const row = await screen.findByRole("button", { name: /Open thread: Rollout check/ });
  await user.click(row);
  const heading = await screen.findByRole("heading", { name: "Rollout check" });
  const body = screen.getByRole("textbox", { name: "Message" });
  await user.type(body, "Please keep these notes.");
  await user.click(screen.getByRole("button", { name: "Review" }));
  expect(screen.getByRole("button", { name: "Reply" })).toHaveFocus();
  await user.click(row);
  expect(heading).toHaveFocus();
  expect(body).toHaveValue("Please keep these notes.");
  expect(screen.getByRole("heading", { name: "Check before sending" })).toBeVisible();
});

it("keeps focus in an edited reply when a live refresh fails and recovers", async () => {
  const user = userEvent.setup();
  let fails = false;
  let onFrame: ((frame: WatchFrame) => void) | undefined;
  server.use(http.get("*/v1/ui/threads/:id", () => fails
    ? new HttpResponse(null, { status: 500 }) : HttpResponse.json(threadDetail)));
  render(<App refreshGap={0} connect={(frame) => { onFrame = frame; return () => {}; }} />);
  await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
  const body = await screen.findByRole("textbox", { name: "Message" });
  await user.type(body, "Keep typing through live updates");
  fails = true;
  act(() => onFrame?.({ cursor: 2, kind: "changed" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("could not load");
  expect(body).toHaveFocus();
  fails = false;
  act(() => onFrame?.({ cursor: 3, kind: "changed" }));
  await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
  expect(body).toHaveFocus();
  expect(body).toHaveValue("Keep typing through live updates");
});

it("acknowledges the opening when a watch refresh recovers its failed request", async () => {
  const user = userEvent.setup({ delay: null });
  mockVisibility("visible");
  const reads = observeThreadReads();
  let fails = true;
  let onFrame: ((frame: WatchFrame) => void) | undefined;
  const arrived = { ...threadDetail.messages[0]!, id: "ms_reply", body: "Mail arrived after the failed open." };
  server.use(http.get("*/v1/ui/threads/:id", () => fails
    ? new HttpResponse(null, { status: 500 })
    : HttpResponse.json({ ...threadDetail, high_water_message_id: arrived.id, messages: [...threadDetail.messages, arrived] })));
  render(<App connect={(frame) => { onFrame = frame; return () => {}; }} />);
  const row = await screen.findByRole("button", { name: /Open thread: Rollout check/ });
  await user.click(row);
  expect(await screen.findByRole("alert")).toHaveTextContent("could not load");
  expect(reads()).toHaveLength(0);

  fails = false;
  act(() => onFrame?.({ cursor: 2, kind: "changed" }));
  expect(await screen.findByText(arrived.body)).toBeVisible();
  await waitFor(() => expect(reads()).toHaveLength(1));
  expect(JSON.parse(String(reads()[0]![1]!.body))).toEqual({ repository_id: "", last_message_id: "ms_reply", message_ids: ["ms_root", "ms_reply"] });

  await user.click(row);
  await waitFor(() => expect(reads()).toHaveLength(2));
});

it("keeps opening authorization when a refresh supersedes a failing request", async () => {
  const user = userEvent.setup({ delay: null });
  mockVisibility("visible");
  const fetch = vi.spyOn(globalThis, "fetch");
  const reads = observeThreadReads(fetch);
  let onFrame: ((frame: WatchFrame) => void) | undefined;
  let finishOpen!: () => void;
  let finishRefresh!: () => void;
  const openReady = new Promise<void>((resolve) => { finishOpen = resolve; });
  const refreshReady = new Promise<void>((resolve) => { finishRefresh = resolve; });
  const arrived = { ...threadDetail.messages[0]!, id: "ms_reply", body: "Unread mail from the watch refresh." };
  let detailRequests = 0;
  server.use(http.get("*/v1/ui/threads/:id", async () => {
    detailRequests++;
    if (detailRequests === 1) {
      await openReady;
      return new HttpResponse(null, { status: 500 });
    }
    await refreshReady;
    return HttpResponse.json({ ...threadDetail, high_water_message_id: arrived.id, messages: [...threadDetail.messages, arrived] });
  }));
  render(<App connect={(frame) => { onFrame = frame; return () => {}; }} />);
  const row = await screen.findByRole("button", { name: /Open thread: Rollout check/ });
  await user.click(row);
  await waitFor(() => expect(detailRequests).toBe(1));
  const openIndex = fetch.mock.calls.findIndex(([url]) => String(url).endsWith(`/threads/${threadDetail.id}`));
  const openResponse = fetch.mock.results[openIndex]!.value as Promise<Response>;

  act(() => onFrame?.({ cursor: 2, kind: "changed" }));
  await waitFor(() => expect(detailRequests).toBe(2));
  await act(async () => {
    finishOpen();
    expect((await openResponse).status).toBe(500);
  });
  expect(screen.queryByRole("alert")).toBeNull();

  finishRefresh();
  expect(await screen.findByText(arrived.body)).toBeVisible();
  await waitFor(() => expect(reads()).toHaveLength(1));
  expect(JSON.parse(String(reads()[0]![1]!.body))).toEqual({ repository_id: "", last_message_id: "ms_reply", message_ids: ["ms_root", "ms_reply"] });

  await user.click(row);
  await waitFor(() => expect(reads()).toHaveLength(2));
});

it("blocks sending a reviewed reply after a same-row reopen fails", async () => {
  const user = userEvent.setup({ delay: null });
  const fetch = vi.spyOn(globalThis, "fetch");
  let fails = false;
  server.use(http.get("*/v1/ui/threads/:id", () => fails
    ? new HttpResponse(null, { status: 500 }) : HttpResponse.json(threadDetail)));
  render(<App connect={() => () => {}} />);
  const row = await screen.findByRole("button", { name: /Open thread: Rollout check/ });
  await user.click(row);
  const body = await screen.findByRole("textbox", { name: "Message" });
  await user.type(body, "This draft should survive.");
  await user.click(screen.getByRole("button", { name: "Review" }));
  const reply = screen.getByRole("button", { name: "Reply" });
  expect(reply).toBeEnabled();

  fails = true;
  await user.click(row);
  expect(await screen.findByRole("alert")).toHaveTextContent("could not load");
  fails = false;
  await user.click(reply);
  const sends = fetch.mock.calls.filter(([url, init]) => init?.method === "POST" && String(url).endsWith("/messages"));
  expect(sends).toHaveLength(0);
  expect(reply).toBeDisabled();

  await user.click(screen.getByRole("button", { name: "Back to the draft" }));
  const review = screen.getByRole("button", { name: "Review" });
  expect(review).toBeDisabled();
  await user.type(body, "{Control>}{Enter}{/Control}");
  expect(screen.queryByRole("button", { name: "Reply" })).toBeNull();

  await user.click(row);
  await waitFor(() => expect(review).toBeEnabled());
  expect(screen.queryByRole("alert")).toBeNull();
  expect(body).toHaveValue("This draft should survive.");
  await user.click(review);
  expect(screen.getByRole("button", { name: "Reply" })).toBeEnabled();
});

const otherViews = [
  ["fleet", /^Fleet/],
  ["claims", /^Claims/],
  ["diagnostics", "Diagnostics"],
  ["compose", "+ New message"],
  ["account", "Account"],
  ["access", "Access"],
] as const;

const consoleViews = [["messages", /^My messages/], ...otherViews] as const;

it.each(consoleViews)("keeps the %s view selected across a watch refresh", async (view, buttonName) => {
  const user = userEvent.setup();
  let onFrame: ((frame: WatchFrame) => void) | undefined;
  let unread = 1;
  server.use(
    http.get("*/v1/ui/overview", () => HttpResponse.json({ ...sessionOverview, human_unread: unread })),
    http.get("*/v1/ui/accounts", () => HttpResponse.json({ accounts: [] })),
  );
  render(<App connect={(frame) => { onFrame = frame; return () => {}; }} />);
  await user.click(await screen.findByRole("button", { name: buttonName }));
  expect(screen.getByRole("main")).toHaveAttribute("data-view", view);

  unread = 7;
  act(() => onFrame?.({ cursor: 2, kind: "changed" }));
  expect(await screen.findByRole("button", { name: /^My messages\s*7$/ })).toBeVisible();
  expect(screen.getByRole("main")).toHaveAttribute("data-view", view);
});

it("keeps the initial diagnostics view when the first session arrives", async () => {
  let empty = true;
  let onFrame: ((frame: WatchFrame) => void) | undefined;
  server.use(http.get("*/v1/ui/overview", () => {
    const value = empty ? emptyOverview : sessionOverview;
    empty = false;
    return HttpResponse.json(value);
  }));
  render(<App connect={(frame) => { onFrame = frame; return () => {}; }} />);
  expect(await screen.findByText("Waiting for the first session.")).toBeVisible();
  expect(screen.getByRole("main")).toHaveAttribute("data-view", "diagnostics");

  act(() => onFrame?.({ cursor: 2, kind: "changed" }));
  await waitFor(() => expect(screen.getByRole("button", { name: /^My messages/ })).toHaveTextContent(/1$/));
  expect(screen.getByRole("main")).toHaveAttribute("data-view", "diagnostics");
  expect(screen.queryByText("Waiting for the first session.")).toBeNull();
});

it("neither selects nor reads a new thread when a refresh changes the list", async () => {
  let onFrame: ((frame: WatchFrame) => void) | undefined;
  let refreshed = false;
  let overviews = 0;
  let reads = 0;
  let details = 0;
  server.use(
    http.get("*/v1/ui/overview", () => {
      overviews++;
      return HttpResponse.json(sessionOverview);
    }),
    http.get("*/v1/ui/threads", () => HttpResponse.json(refreshed ? {
      threads: [{ ...threadsPage.threads[0], id: "ms_new", subject: "Newest thread" }],
    } : threadsPage)),
    http.get("*/v1/ui/threads/:id", () => {
      details++;
      return HttpResponse.json({ ...threadDetail, id: "ms_new" });
    }),
    http.post("*/v1/ui/threads/:id/read/:message", () => {
      reads++;
      return HttpResponse.json({ read: 1 });
    }),
  );
  render(<App connect={(frame) => { onFrame = frame; return () => {}; }} />);
  expect(await screen.findByRole("button", { name: /Open thread: Rollout check/ })).toBeVisible();
  expect(screen.getByText("Choose a conversation")).toBeVisible();

  const before = overviews;
  refreshed = true;
  act(() => onFrame?.({ cursor: 2, kind: "changed" }));
  await waitFor(() => expect(overviews).toBe(before + 1));
  expect(await screen.findByRole("button", { name: /Open thread: Newest thread/ })).toBeVisible();
  expect(screen.getByText("Choose a conversation")).toBeVisible();
  expect(screen.queryByRole("article", { name: "Newest thread" })).toBeNull();
  expect(details).toBe(0);
  expect(reads).toBe(0);
});

it("sends exactly one read for an explicit visible open under StrictMode and none for later frames", async () => {
  const user = userEvent.setup({ delay: null });
  mockVisibility("visible");
  const reads = observeThreadReads();
  const readBodies: unknown[] = [];
  let onFrame: ((frame: WatchFrame) => void) | undefined;
  const firstMessage = threadDetail.messages[0]!;
  let messages = threadDetail.messages;
  server.use(
    http.get("*/v1/ui/threads/:id", () => HttpResponse.json({ ...threadDetail, messages })),
    http.post("*/v1/ui/threads/:id/read/:message", async ({ request }) => {
      readBodies.push(await request.json());
      messages = messages.map((message) => ({ ...message, recipients: [{ name: "human", state: "acked" }] }));
      return HttpResponse.json({ read: 1 });
    }),
  );
  render(
    <StrictMode>
      <App connect={(frame) => { onFrame = frame; return () => {}; }} />
    </StrictMode>,
  );
  await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
  expect(await screen.findByText("All checks passed.")).toBeVisible();
  expect(reads()).toHaveLength(1);
  await waitFor(() => expect(readBodies).toEqual([{ repository_id: "", last_message_id: "ms_root", message_ids: ["ms_root"] }]));

  messages = [...messages, { ...firstMessage, id: "ms_reply", body: "New rollout details." }];
  act(() => onFrame?.({ cursor: 2, kind: "changed" }));
  const arrived = await screen.findByText("New rollout details.");
  expect(arrived.closest("article")).toHaveTextContent(`${englishTranslation.message.to}: human (${englishTranslation.operator.deliveryStatePending})`);
  expect(reads()).toHaveLength(1);
  expect(readBodies).toHaveLength(1);
});

it("defers a hidden open under StrictMode until visible and cancels it on Back", async () => {
  const user = userEvent.setup({ delay: null });
  const changeVisibility = mockVisibility("hidden");
  const reads = observeThreadReads();
  render(
    <StrictMode>
      <App connect={() => () => {}} />
    </StrictMode>,
  );
  const row = await screen.findByRole("button", { name: /Open thread: Rollout check/ });
  await user.click(row);
  expect(await screen.findByText("All checks passed.")).toBeVisible();
  expect(reads()).toHaveLength(0);
  changeVisibility("hidden");
  expect(reads()).toHaveLength(0);

  await user.click(screen.getByRole("button", { name: "Back to threads" }));
  expect(await screen.findByText("Choose a conversation")).toBeVisible();
  changeVisibility("visible");
  expect(reads()).toHaveLength(0);

  changeVisibility("hidden");
  await user.click(row);
  expect(await screen.findByText("All checks passed.")).toBeVisible();
  expect(reads()).toHaveLength(0);
  changeVisibility("visible");
  expect(reads()).toHaveLength(1);
  changeVisibility("visible");
  expect(reads()).toHaveLength(1);
});

it.each(otherViews)("cancels a deferred read when switching from the thread to %s", async (view, buttonName) => {
  const user = userEvent.setup({ delay: null });
  const changeVisibility = mockVisibility("hidden");
  const reads = observeThreadReads();
  server.use(http.get("*/v1/ui/accounts", () => HttpResponse.json({ accounts: [] })));
  render(<App connect={() => () => {}} />);
  await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
  expect(await screen.findByText("All checks passed.")).toBeVisible();
  expect(reads()).toHaveLength(0);

  await user.click(screen.getByRole("button", { name: buttonName }));
  expect(screen.getByRole("main")).toHaveAttribute("data-view", view);
  expect(screen.queryByRole("article", { name: "Rollout check" })).toBeNull();
  changeVisibility("visible");
  expect(reads()).toHaveLength(0);
});

it("defers the original opening watermark while an overview error hides the reader", async () => {
  const user = userEvent.setup({ delay: null });
  const changeVisibility = mockVisibility("visible");
  const reads = observeThreadReads();
  let deferFailure = false;
  let failureInFlight = false;
  let overviewFails = false;
  let onFrame: ((frame: WatchFrame) => void) | undefined;
  let finishOverviewFailure!: () => void;
  const overviewFailureReady = new Promise<void>((resolve) => { finishOverviewFailure = resolve; });
  let finishDetail!: () => void;
  const detailReady = new Promise<void>((resolve) => { finishDetail = resolve; });
  const retryDetail = {
    ...threadDetail,
    high_water_message_id: "ms_retry",
    messages: [{ ...threadDetail.messages[0]!, id: "ms_retry", body: "Fresh detail after retry." }],
  };
  let serveRetryDetail = false;
  server.use(
    http.get("*/v1/ui/overview", async () => {
      if (deferFailure) {
        deferFailure = false;
        failureInFlight = true;
        await overviewFailureReady;
        return new HttpResponse(null, { status: 500 });
      }
      return overviewFails ? new HttpResponse(null, { status: 500 }) : HttpResponse.json(sessionOverview);
    }),
    http.get("*/v1/ui/threads/:id", async () => {
      await detailReady;
      return HttpResponse.json(serveRetryDetail ? retryDetail : threadDetail);
    }),
  );
  render(<App connect={(frame) => { onFrame = frame; return () => {}; }} />);
  const row = await screen.findByRole("button", { name: /Open thread: Rollout check/ });

  // Start a frame-triggered overview reload before hiding; an in-flight reload continues
  // after hiding even though hidden tabs accept no new refreshes.
  deferFailure = true;
  act(() => onFrame?.({ cursor: 2, kind: "changed" }));
  await waitFor(() => expect(failureInFlight).toBe(true));
  await user.click(row);
  expect(screen.queryByText("All checks passed.")).toBeNull();
  changeVisibility("hidden");
  finishDetail();
  expect(await screen.findByText("All checks passed.")).toBeVisible();
  expect(reads()).toHaveLength(0);

  overviewFails = true;
  finishOverviewFailure();
  const error = await screen.findByRole("alert");
  expect(error).toHaveTextContent("could not load");
  expect(screen.queryByRole("article", { name: "Rollout check" })).toBeNull();
  changeVisibility("visible");
  expect(reads()).toHaveLength(0);

  overviewFails = false;
  serveRetryDetail = true;
  await user.click(within(error).getByRole("button", { name: "Try again" }));
  expect(await screen.findByText("Fresh detail after retry.")).toBeVisible();
  await waitFor(() => expect(reads()).toHaveLength(1));
  expect(JSON.parse(String(reads()[0]![1]!.body))).toEqual({ repository_id: "", last_message_id: "ms_root", message_ids: ["ms_root"] });
});

it.each(["visible", "hidden"] as const)("reads newly arrived mail once when reopening the selected row while %s", async (visibility) => {
  const user = userEvent.setup({ delay: null });
  const changeVisibility = mockVisibility("visible");
  const reads = observeThreadReads();
  let onFrame: ((frame: WatchFrame) => void) | undefined;
  let unread = 2;
  const firstMessage = threadDetail.messages[0]!;
  let messages = threadDetail.messages;
  server.use(
    http.get("*/v1/ui/overview", () => HttpResponse.json({ ...sessionOverview, human_unread: unread })),
    http.get("*/v1/ui/threads/:id", () => HttpResponse.json({ ...threadDetail, messages })),
    http.post("*/v1/ui/threads/:id/read/:message", () => {
      unread--;
      return HttpResponse.json({ read: 1 });
    }),
  );
  render(<App connect={(frame) => { onFrame = frame; return () => {}; }} />);
  const row = await screen.findByRole("button", { name: /Open thread: Rollout check/ });
  await user.click(row);
  expect(await screen.findByText("All checks passed.")).toBeVisible();
  expect(reads()).toHaveLength(1);
  expect(await screen.findByRole("button", { name: /^My messages\s*1$/ })).toBeVisible();

  messages = [
    { ...firstMessage, recipients: [{ name: "human", state: "acked" }] },
    { ...firstMessage, id: "ms_reply", body: "One more rollout check passed." },
  ];
  changeVisibility(visibility);
  expect(row).toHaveAttribute("aria-current", "true");
  await user.click(row);
  expect(await screen.findByText("One more rollout check passed.")).toBeVisible();
  expect(reads()).toHaveLength(visibility === "visible" ? 2 : 1);

  changeVisibility("visible");
  expect(reads()).toHaveLength(2);
  expect(await screen.findByRole("button", { name: /^My messages\s*0$/ })).toBeVisible();
  changeVisibility("visible");
  expect(reads()).toHaveLength(2);

  messages = [...messages, { ...firstMessage, id: "ms_latest", body: "Notes from the next rollout." }];
  act(() => onFrame?.({ cursor: 2, kind: "changed" }));
  expect(await screen.findByText("Notes from the next rollout.")).toBeVisible();
  expect(reads()).toHaveLength(2);
});

describe("console timestamp locale", () => {
  it("formats every console timestamp in Polish and updates them when switching locale", async () => {
    const user = userEvent.setup();
    const session = structuredClone(operatorSession);
    session.account.ui_locale = "pl";
    const createdAt = "2026-11-22T12:23:00Z";
    const plThread = { ...threadsPage.threads[0]!, last_at: createdAt };
    const plDetail = { ...threadDetail, messages: [{ ...threadDetail.messages[0]!, created_at: createdAt }] };
    const plAgent = { ...sessionOverview.agents[0]!, last_seen: createdAt };
    const plDoctor = { ...doctorReport, checked_at: createdAt };
    const plProblems: DeliveryProblems = {
      window_s: 7 * 86400,
      wait_s: 15 * 60,
      more: false,
      messages: [{
        id: "ms_del",
        thread_id: "ms_root",
        subject: "Deliver check",
        created_at: createdAt,
        recipients: [{ name: "claude-host", state: "pending", reason: "waiting", execution: "active" }],
      }],
    };
    server.use(
      http.get("*/v1/ui/session", () => HttpResponse.json(session)),
      http.patch("*/v1/ui/profile", async ({ request }) => {
        const input = (await request.json()) as { ui_locale: string; display_name: string; correspondence_locale: string };
        session.account = { ...session.account, ...input, edit_revision: session.account.edit_revision + 1 };
        return HttpResponse.json({ account: session.account });
      }),
      http.get("*/v1/ui/overview", () => HttpResponse.json({ ...sessionOverview, agents: [plAgent] })),
      http.get("*/v1/ui/doctor", () => HttpResponse.json({ hosts: [plDoctor] })),
      http.get("*/v1/ui/threads", () => HttpResponse.json({ threads: [plThread] })),
      http.get("*/v1/ui/threads/:id", () => HttpResponse.json(plDetail)),
      http.get("*/v1/ui/deliveries", () => HttpResponse.json(plProblems)),
    );

    const options: Intl.DateTimeFormatOptions = { dateStyle: "medium", timeStyle: "short" };
    const expectedPl = new Intl.DateTimeFormat("pl", options).format(new Date(createdAt));
    const expectedEn = new Intl.DateTimeFormat("en", options).format(new Date(createdAt));
    expect(expectedPl).toContain("lis");
    expect(expectedEn).toContain("Nov");

    render(<App connect={() => () => {}} />);
    await waitFor(() => expect(document.documentElement.lang).toBe("pl"));
    const row = await screen.findByRole("button", { name: /Rollout check/ });
    // A narrow place shows a shorter date, and has the whole one as its title.
    expect(within(row).getByTitle(expectedPl).textContent).toBe(formatWhenShort(createdAt, "pl"));
    expect(screen.queryByTitle(expectedEn)).toBeNull();

    // Delivery problem timestamp is in Polish.
    const deliverySection = screen.getByRole("region", { name: "Problemy z dostarczaniem" });
    await user.click(deliverySection.querySelector("summary")!);
    expect(within(deliverySection).getByText(expectedPl)).toBeVisible();

    // Opened thread message timestamp is in Polish.
    await user.click(row);
    const reader = await screen.findByRole("article", { name: "Rollout check" });
    expect(within(reader).getByText(expectedPl)).toBeVisible();

    // Fleet session activity & host doctor timestamps are in Polish.
    await user.click(screen.getByRole("button", { name: /^Flota/ }));
    const agentsTable = screen.getByRole("table", { name: "Agenci" });
    expect(within(agentsTable).getByTitle(`Widziano ${expectedPl}`).textContent).toBe(`Widziano ${formatWhenShort(createdAt, "pl")}`);
    // The short date of the session is the whole one when the year isn't this one, so name the cell.
    expect(within(agentsTable).getByText(`Sprawdzono ${expectedPl}`)).toBeVisible();

    // Diagnostics host report timestamp is in Polish.
    await user.click(screen.getByRole("button", { name: "Diagnostyka" }));
    expect(within(screen.getByRole("region", { name: "local" })).getByText(new RegExp(expectedPl.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")))).toBeVisible();

    // Switch language to English via LocalePicker and verify timestamps switch too.
    await user.click(screen.getByRole("button", { name: /Polski/ }));
    await user.click(screen.getByRole("option", { name: /English/ }));
    await waitFor(() => expect(document.documentElement.lang).toBe("en"));
    expect(within(screen.getByRole("region", { name: "local" })).getByText(new RegExp(expectedEn.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")))).toBeVisible();
    await user.click(screen.getByRole("button", { name: /^My messages/ }));
    const rowEn = await screen.findByRole("button", { name: /Rollout check/ });
    expect(within(rowEn).getByTitle(expectedEn).textContent).toBe(formatWhenShort(createdAt, "en"));
  }, 30000);
});

describe("console view URL routing", () => {
  // The route effect writes the hash after the view commits, and back, forward
  // and hashchange apply the view after the URL has already changed. Reading
  // either synchronously can observe the previous commit.
  const hashIs = (hash: string) => waitFor(() => expect(window.location.hash).toBe(hash));
  const viewIs = (view: string) => waitFor(() => expect(screen.getByRole("main")).toHaveAttribute("data-view", view));

  const allRoutes = [
    { hash: "#/messages", button: /^My messages/, heading: "My messages", view: "messages", navName: /^My messages/ },
    { hash: "#/activity", button: "All activity", heading: "All activity", view: "messages", navName: "All activity" },
    { hash: "#/fleet", button: /^Fleet/, heading: "Fleet", view: "fleet", navName: /^Fleet/ },
    { hash: "#/claims", button: /^Claims/, heading: "Claims", view: "claims", navName: /^Claims/ },
    { hash: "#/diagnostics", button: "Diagnostics", heading: "Diagnostics", view: "diagnostics", navName: "Diagnostics" },
    { hash: "#/compose", button: "+ New message", heading: "New message", view: "compose", navName: null },
    { hash: "#/account", button: "Account", heading: "Account", view: "account", navName: "Account" },
    { hash: "#/access", button: "Access", heading: "Access", view: "access", navName: "Access" },
  ] as const;

  it.each(allRoutes)("updates the URL for $hash and restores it across reload", async ({ hash, button, heading, view, navName }) => {
    const user = userEvent.setup();
    const threadAgents: string[] = [];
    server.use(
      http.get("*/v1/ui/accounts", () => HttpResponse.json({ accounts: [{ ...operatorSession.account, grants: [] }] })),
      http.get("*/v1/ui/threads", ({ request }) => {
        threadAgents.push(new URL(request.url).searchParams.get("agent") ?? "");
        return HttpResponse.json(threadsPage);
      }),
    );

    const first = render(<App connect={() => () => {}} />);
    await user.click(await screen.findByRole("button", { name: button }));
    await hashIs(hash);
    await viewIs(view);
    expect(await screen.findByRole("heading", { level: 1, name: heading })).toBeVisible();
    first.unmount();

    // Simulate a browser reload preserving window.location.hash.
    threadAgents.length = 0;
    render(<App connect={() => () => {}} />);
    expect(await screen.findByRole("heading", { level: 1, name: heading })).toBeVisible();
    await viewIs(view);
    await hashIs(hash);
    if (navName !== null) {
      expect(within(screen.getByRole("navigation")).getByRole("button", { name: navName })).toHaveAttribute("aria-current", "page");
    }
    if (hash === "#/activity") {
      await waitFor(() => expect(threadAgents.at(-1)).toBe(""));
    }
  });

  it("lets a URL view win over the initial diagnostics latch while keeping the latch when URL has none", async () => {
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json(emptyOverview)));

    window.location.hash = "#/messages";
    const withUrl = render(<App connect={() => () => {}} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    await viewIs("messages");
    await hashIs("#/messages");
    withUrl.unmount();

    window.history.replaceState(null, "", "/");
    render(<App connect={() => () => {}} />);
    expect(await screen.findByText("Waiting for the first session.")).toBeVisible();
    expect(screen.getByRole("main")).toHaveAttribute("data-view", "diagnostics");
    // The latch commits the diagnostics view in render. The hash is written
    // afterwards, in the route effect, so findBy can return while it is still empty.
    await waitFor(() => expect(window.location.hash).toBe("#/diagnostics"));
  });

  it.each(["#/unknown", "#content", "#/threads/ms_root", "#/messages/ms_root"])("falls back safely from invalid hash %s without opening any thread", async (badHash) => {
    const threadGets = vi.fn();
    const threadReads = vi.fn();
    server.use(
      http.get("*/v1/ui/threads/:id", () => { threadGets(); return HttpResponse.json(threadDetail); }),
      http.post("*/v1/ui/threads/:id/read/:message", () => { threadReads(); return HttpResponse.json({ read: 1 }); }),
    );
    window.location.hash = badHash;
    render(<App connect={() => () => {}} />);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    await viewIs("messages");
    await hashIs("#/messages");
    expect(screen.getByText("Choose a conversation")).toBeVisible();
    expect(threadGets).not.toHaveBeenCalled();
    expect(threadReads).not.toHaveBeenCalled();
  });

  it.each(["#/diagnostics", "#/access", "#/activity"])("falls back safely when a member loads unauthorized hash %s", async (restrictedHash) => {
    const memberSession: AccountSession = {
      ...operatorSession,
      account: { ...operatorSession.account, id: "ca_member", username: "member", role: "member" },
    };
    const forbiddenDoctor = vi.fn();
    const forbiddenAccounts = vi.fn();
    server.use(
      http.get("*/v1/ui/session", () => HttpResponse.json(memberSession)),
      http.get("*/v1/ui/overview", () => HttpResponse.json({
        ...sessionOverview,
        repositories: sessionOverview.repositories.map((repo) => ({ ...repo, console_access: "rw" as const })),
      })),
      http.get("*/v1/ui/doctor", () => { forbiddenDoctor(); return HttpResponse.json({ hosts: [] }); }),
      http.get("*/v1/ui/accounts", () => { forbiddenAccounts(); return HttpResponse.json({ accounts: [] }); }),
    );
    window.location.hash = restrictedHash;
    render(<App connect={() => () => {}} />);
    expect(await screen.findByRole("heading", { name: "Messages" })).toBeVisible();
    await viewIs("messages");
    await hashIs("#/messages");
    expect(screen.queryByRole("combobox", { name: "Agent" })).toBeNull();
    expect(forbiddenDoctor).not.toHaveBeenCalled();
    expect(forbiddenAccounts).not.toHaveBeenCalled();
  });

  it("restores Compose on reload for a member with write access without rewriting the hash before permissions load", async () => {
    const user = userEvent.setup();
    const memberSession: AccountSession = {
      ...operatorSession,
      account: { ...operatorSession.account, id: "ca_member", username: "member", role: "member" },
    };
    const rwOverview = {
      ...sessionOverview,
      repositories: [
        { id: "rp_ro", name: "readonly", aliases: [], console_access: "ro" as const },
        { id: "rp_iris", name: "iris", aliases: [], console_access: "rw" as const },
      ],
    };
    let overviewRequested = false;
    let resolveOverview!: (response: Response) => void;
    const overviewPromise = new Promise<Response>((resolve) => {
      resolveOverview = resolve;
    });
    let deferOverview = false;
    server.use(
      http.get("*/v1/ui/session", () => HttpResponse.json(memberSession)),
      http.get("*/v1/ui/overview", () => {
        if (deferOverview) {
          overviewRequested = true;
          return overviewPromise;
        }
        return HttpResponse.json(rwOverview);
      }),
    );

    const first = render(<App connect={() => () => {}} />);
    expect(await screen.findByRole("heading", { name: "Messages" })).toBeVisible();
    await user.selectOptions(screen.getByRole("combobox", { name: "Repository" }), "rp_iris");
    await user.click(screen.getByRole("button", { name: "+ New message" }));
    await hashIs("#/compose");
    first.unmount();

    deferOverview = true;
    render(<App connect={() => () => {}} />);
    expect(await screen.findByText("Loading messages…")).toBeVisible();
    await waitFor(() => expect(overviewRequested).toBe(true));
    await hashIs("#/compose");

    await act(async () => {
      resolveOverview(HttpResponse.json(rwOverview));
    });
    expect(await screen.findByRole("heading", { level: 1, name: "New message" })).toBeVisible();
    await viewIs("compose");
    await hashIs("#/compose");
    const compose = within(document.getElementById("compose")!);
    expect(compose.getByRole("combobox", { name: "Send from repository" })).toHaveValue("rp_iris");
    expect(compose.getByRole("checkbox", { name: /claude-host/ })).toBeInTheDocument();
  });

  it.each([
    ["ro" as const, sessionOverview.repositories.map((repo) => ({ ...repo, console_access: "ro" as const }))],
    ["none" as const, []],
  ])("falls back to Messages on reload when a member on #/compose has %s repository access", async (_label, repositories) => {
    const memberSession: AccountSession = {
      ...operatorSession,
      account: { ...operatorSession.account, id: "ca_member", username: "member", role: "member" },
    };
    let overviewRequested = false;
    let resolveOverview!: (response: Response) => void;
    const overviewPromise = new Promise<Response>((resolve) => {
      resolveOverview = resolve;
    });
    server.use(
      http.get("*/v1/ui/session", () => HttpResponse.json(memberSession)),
      http.get("*/v1/ui/overview", () => {
        overviewRequested = true;
        return overviewPromise;
      }),
    );

    window.location.hash = "#/compose";
    render(<App connect={() => () => {}} />);
    expect(await screen.findByText("Loading messages…")).toBeVisible();
    await waitFor(() => expect(overviewRequested).toBe(true));
    await hashIs("#/compose");

    await act(async () => {
      resolveOverview(HttpResponse.json({ ...sessionOverview, repositories }));
    });
    expect(await screen.findByRole("heading", { name: "Messages" })).toBeVisible();
    await viewIs("messages");
    await hashIs("#/messages");
    expect(document.getElementById("compose")).toBeNull();
  });

  it("restores the open activity thread on reload without reading it again", async () => {
    const user = userEvent.setup();
    let detailCalls = 0;
    let readCalls = 0;
    server.use(
      http.get("*/v1/ui/threads/:id", () => {
        detailCalls++;
        return HttpResponse.json(threadDetail);
      }),
      http.post("*/v1/ui/threads/:id/read/:message", () => {
        readCalls++;
        return HttpResponse.json({ read: 1 });
      }),
    );

    const first = render(<App connect={() => () => {}} />);
    await user.click(await screen.findByRole("button", { name: "All activity" }));
    await hashIs("#/activity");
    await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
    expect(await screen.findByRole("heading", { name: "Rollout check" })).toBeVisible();
    await hashIs("#/activity/thread/ms_root");
    expect(detailCalls).toBe(1);
    await waitFor(() => expect(readCalls).toBe(1));
    first.unmount();

    detailCalls = 0;
    readCalls = 0;
    render(<App connect={() => () => {}} />);
    expect(await screen.findByRole("heading", { name: "All activity" })).toBeVisible();
    expect(await screen.findByRole("heading", { name: "Rollout check" })).toHaveFocus();
    expect(detailCalls).toBe(1);
    expect(readCalls).toBe(0);

    window.history.back();
    await hashIs("#/activity");
    expect(await screen.findByText("Choose a conversation")).toBeVisible();
    expect(screen.getByRole("heading", { name: "Threads" })).toHaveFocus();
    expect(readCalls).toBe(0);
  });

  it("focuses a linked message outside the list without acknowledging it and restores it on Back", async () => {
    const user = userEvent.setup();
    const reads = observeThreadReads();
    const details = vi.fn();
    server.use(
      http.get("*/v1/ui/threads", () => HttpResponse.json({ threads: [] })),
      http.get("*/v1/ui/threads/:id", ({ params, request }) => {
        details(params.id, new URL(request.url).search);
        return HttpResponse.json({
          ...threadDetail,
          high_water_message_id: "",
          messages: [...threadDetail.messages, {
            ...threadDetail.messages[0],
            id: "ms_decision",
            body: "The decision is here.",
          }],
        });
      }),
    );
    window.history.replaceState(null, "", "#/messages/thread/ms_root/message/ms_decision");
    render(<App connect={() => () => {}} />);
    const first = await screen.findByText("The decision is here.");
    expect(first.closest("article")).toHaveFocus();
    expect(first.closest("article")).toHaveAttribute("data-linked-message", "yes");
    expect(details).toHaveBeenCalledExactlyOnceWith("ms_root", "");
    expect(reads()).toHaveLength(0);
    expect(screen.queryByText(englishTranslation.operator.readReload)).toBeNull();

    await user.click(screen.getByRole("button", { name: /^Fleet/ }));
    await hashIs("#/fleet");
    window.history.back();
    await hashIs("#/messages/thread/ms_root/message/ms_decision");
    expect((await screen.findByText("The decision is here.")).closest("article")).toHaveFocus();
    expect(reads()).toHaveLength(0);
    await user.click(screen.getByRole("button", { name: "Back to threads" }));
    await hashIs("#/messages");
    expect(screen.getByText("Choose a conversation")).toBeVisible();
    expect(screen.getByRole("heading", { name: "Threads" })).toHaveFocus();
  });

  it("restores a member's repository and reply draft when Back returns to a thread opened from the list", async () => {
    const user = userEvent.setup();
    const scopes: Array<string | null> = [];
    server.use(
      http.get("*/v1/ui/session", () => HttpResponse.json({
        ...operatorSession,
        account: { ...operatorSession.account, id: "ca_member", role: "member" },
      })),
      http.get("*/v1/ui/overview", () => HttpResponse.json({
        ...sessionOverview,
        repositories: [
          { ...sessionOverview.repositories[0]!, console_access: "rw" },
          { id: "rp_other", name: "other", aliases: [], console_access: "rw" },
        ],
      })),
      http.get("*/v1/ui/threads/:id", ({ request }) => {
        scopes.push(new URL(request.url).searchParams.get("repository_id"));
        return HttpResponse.json(threadDetail);
      }),
    );
    render(<App connect={() => () => {}} />);
    const repository = await screen.findByRole("combobox", { name: "Repository" });
    await user.selectOptions(repository, "rp_iris");
    await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
    await user.type(await screen.findByRole("textbox", { name: "Message" }), "Draft from Iris");
    expect(scopes).toEqual(["rp_iris"]);
    await user.click(screen.getByRole("button", { name: /^Fleet/ }));
    await hashIs("#/fleet");

    window.history.back();
    await hashIs("#/messages/thread/ms_root?repository_id=rp_iris");
    expect(await screen.findByRole("textbox", { name: "Message" })).toHaveValue("Draft from Iris");
    expect(repository).toHaveValue("rp_iris");
    expect(scopes).toEqual(["rp_iris", "rp_iris"]);

    await user.click(screen.getByRole("button", { name: "Back to threads" }));
    await hashIs("#/messages?repository_id=rp_iris");
    expect(screen.getByText("Choose a conversation")).toBeVisible();
    expect(repository).toHaveValue("rp_iris");
    expect(screen.getByRole("button", { name: /Open thread: Rollout check/ })).toHaveFocus();
  });

  it.each([404, 200])("falls back identically to the list with a neutral notice for missing or inaccessible threads (status %d)", async (status) => {
    const reads = observeThreadReads();
    server.use(
      http.get("*/v1/ui/session", () => HttpResponse.json({
        ...operatorSession,
        account: { ...operatorSession.account, id: "ca_member", role: "member" },
      })),
      http.get("*/v1/ui/threads/:id", () => HttpResponse.json(threadDetail, { status })),
    );
    window.history.replaceState(null, "", "#/messages/thread/ms_root/message/ms_hidden");
    render(<App connect={() => () => {}} />);
    expect(await screen.findByText("This link is unavailable.")).toHaveAttribute("role", "status");
    const heading = screen.getByRole("heading", { name: "Threads" });
    expect(heading).toHaveFocus();
    expect(heading).toHaveAccessibleDescription(expect.stringContaining("This link is unavailable."));
    await hashIs("#/messages");
    expect(screen.queryByText("All checks passed.")).toBeNull();
    expect(reads()).toHaveLength(0);
  });

  it("focuses the Threads heading in the same commit as the fallback notice before passive effects", async () => {
    let activeAtNoticeCommit: Element | null = null;
    const observer = new MutationObserver(() => {
      if (activeAtNoticeCommit === null && document.body.textContent?.includes("This link is unavailable.")) {
        activeAtNoticeCommit = document.activeElement;
      }
    });
    observer.observe(document.body, { childList: true, subtree: true });
    try {
      server.use(
        http.get("*/v1/ui/session", () => HttpResponse.json({
          ...operatorSession,
          account: { ...operatorSession.account, id: "ca_member", role: "member" },
        })),
        http.get("*/v1/ui/threads/:id", () => HttpResponse.json(threadDetail, { status: 404 })),
      );
      window.history.replaceState(null, "", "#/messages/thread/ms_root/message/ms_hidden");
      render(<App connect={() => () => {}} />);
      expect(await screen.findByText("This link is unavailable.")).toHaveAttribute("role", "status");
      const heading = screen.getByRole("heading", { name: "Threads" });
      expect(activeAtNoticeCommit).toBe(heading);
      expect(heading).toHaveFocus();
      expect(heading).toHaveAccessibleDescription(expect.stringContaining("This link is unavailable."));
    } finally {
      observer.disconnect();
    }
  });

  it("does not steal focus to the thread list on a later return to Messages after closing a thread via compose repository change", async () => {
    const user = userEvent.setup();
    render(<App connect={() => () => {}} />);
    await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
    expect(await screen.findByRole("heading", { name: "Rollout check" })).toHaveFocus();

    await user.click(screen.getByRole("button", { name: "+ New message" }));
    await user.selectOptions(screen.getByRole("combobox", { name: "Send from repository" }), "rp_iris");
    const myMessages = screen.getByRole("button", { name: /^My messages/ });
    await user.click(myMessages);
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    expect(myMessages).toHaveFocus();
    expect(screen.getByRole("heading", { name: "Threads" })).not.toHaveFocus();
    expect(screen.getByRole("button", { name: /Open thread: Rollout check/ })).not.toHaveFocus();

    // Even when returning via history without another button holding focus, the prior compose reset stays cleared.
    await user.click(screen.getByRole("button", { name: /Open thread: Rollout check/ }));
    expect(await screen.findByRole("heading", { name: "Rollout check" })).toHaveFocus();
    await user.click(screen.getByRole("button", { name: "+ New message" }));
    const composeRepo = screen.getByRole("combobox", { name: "Send from repository" });
    await user.selectOptions(composeRepo, "");
    act(() => {
      composeRepo.blur();
      window.history.replaceState(null, "", "#/messages");
      window.dispatchEvent(new PopStateEvent("popstate"));
    });
    expect(await screen.findByText("Choose a conversation")).toBeVisible();
    expect(document.body).toHaveFocus();
    expect(screen.getByRole("heading", { name: "Threads" })).not.toHaveFocus();
    expect(screen.getByRole("button", { name: /Open thread: Rollout check/ })).not.toHaveFocus();
  });

  it("discards a pending return-to-list focus request when leaving Messages for Account while the overview loads", async () => {
    const user = userEvent.setup();
    let releaseOverview!: () => void;
    const overviewReady = new Promise<void>((resolve) => {
      releaseOverview = resolve;
    });
    server.use(http.get("*/v1/ui/overview", async () => {
      await overviewReady;
      return HttpResponse.json(sessionOverview);
    }));
    window.history.replaceState(null, "", "#/messages/thread/ms_root/message/ms_hidden");
    render(<App connect={() => () => {}} />);
    expect(await screen.findByText("Loading messages…")).toBeVisible();
    act(() => {
      window.history.replaceState(null, "", "#/messages");
      window.dispatchEvent(new PopStateEvent("popstate"));
    });
    await user.click(screen.getByRole("button", { name: "Iris operator" }));
    await act(async () => {
      releaseOverview();
    });
    const displayName = await screen.findByRole("textbox", { name: "Display name" });
    await user.click(displayName);
    window.history.back();
    expect(await screen.findByRole("heading", { name: "My messages" })).toBeVisible();
    expect(document.body).toHaveFocus();
    expect(screen.getByRole("heading", { name: "Threads" })).not.toHaveFocus();
  });

  it("keeps focus on a top-bar control when overview resolves after returning to the list", async () => {
    const user = userEvent.setup();
    let releaseOverview!: () => void;
    const overviewReady = new Promise<void>((resolve) => {
      releaseOverview = resolve;
    });
    server.use(http.get("*/v1/ui/overview", async () => {
      await overviewReady;
      return HttpResponse.json(sessionOverview);
    }));
    window.history.replaceState(null, "", "#/messages/thread/ms_root/message/ms_hidden");
    render(<App connect={() => () => {}} />);
    expect(await screen.findByText("Loading messages…")).toBeVisible();
    act(() => {
      window.history.replaceState(null, "", "#/messages");
      window.dispatchEvent(new PopStateEvent("popstate"));
    });
    const sound = screen.getByRole("button", { name: /Notification sound/ });
    await user.click(sound);
    expect(sound).toHaveFocus();
    await act(async () => {
      releaseOverview();
    });
    expect(await screen.findByRole("heading", { name: "Threads" })).toBeVisible();
    expect(sound).toHaveFocus();
    expect(screen.getByRole("heading", { name: "Threads" })).not.toHaveFocus();
  });

  it("restores focus to the Threads heading when an unavailable-link fallback leaves focus on #content", async () => {
    const user = userEvent.setup();
    let releaseDetail!: () => void;
    const detailReady = new Promise<void>((resolve) => {
      releaseDetail = resolve;
    });
    server.use(
      http.get("*/v1/ui/threads/:id", async () => {
        await detailReady;
        return new HttpResponse(null, { status: 404 });
      }),
    );
    window.history.replaceState(null, "", "#/messages/thread/ms_root/message/ms_hidden");
    render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { name: "Threads" });
    await user.click(screen.getByRole("link", { name: "Skip to content" }));
    expect(screen.getByRole("main")).toHaveFocus();
    await act(async () => {
      releaseDetail();
    });
    expect(await screen.findByText("This link is unavailable.")).toHaveAttribute("role", "status");
    const heading = screen.getByRole("heading", { name: "Threads" });
    expect(heading).toHaveFocus();
    expect(heading).toHaveAccessibleDescription(expect.stringContaining("This link is unavailable."));
  });

  it("focuses the Search results heading with the unavailable-link notice when clicking a search result whose message is missing", async () => {
    const user = userEvent.setup();
    server.use(
      http.get("*/v1/ui/threads", ({ request }) => HttpResponse.json(
        new URL(request.url).searchParams.has("q")
          ? {
            threads: [{
              ...threadsPage.threads[0]!,
              match: {
                message_id: "ms_hidden",
                sender: "claude-host",
                created_at: "2026-11-06T10:05:00Z",
                snippet: "Matched snippet.",
              },
            }],
          }
          : threadsPage,
      )),
    );
    render(<App connect={() => () => {}} />);
    await user.type(await screen.findByRole("searchbox", { name: "Search mail" }), "Matched");
    await user.click(screen.getByRole("button", { name: "Search" }));
    await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
    expect(await screen.findByText("This link is unavailable.")).toHaveAttribute("role", "status");
    const heading = screen.getByRole("heading", { name: "Search results" });
    expect(heading).toHaveFocus();
    expect(heading).toHaveAccessibleDescription(expect.stringContaining("This link is unavailable."));
  });

  it("focuses the Threads heading when overview resolves after returning to the list", async () => {
    let releaseOverview!: () => void;
    const overviewReady = new Promise<void>((resolve) => {
      releaseOverview = resolve;
    });
    server.use(http.get("*/v1/ui/overview", async () => {
      await overviewReady;
      return HttpResponse.json(sessionOverview);
    }));
    window.history.replaceState(null, "", "#/messages/thread/ms_root/message/ms_hidden");
    render(<App connect={() => () => {}} />);
    expect(await screen.findByText("Loading messages…")).toBeVisible();
    act(() => {
      window.history.replaceState(null, "", "#/messages");
      window.dispatchEvent(new PopStateEvent("popstate"));
    });
    await act(async () => {
      releaseOverview();
    });
    expect(await screen.findByRole("heading", { name: "Threads" })).toHaveFocus();
  });

  it("focuses the list heading when an unavailable-link fallback completes while the overview is reloading after an error", async () => {
    const user = userEvent.setup();
    let onFrame: ((frame: WatchFrame) => void) | undefined;
    let overviewMode: "ok" | "error" | "deferred" = "ok";
    let releaseOverview!: () => void;
    const overviewReady = new Promise<void>((resolve) => {
      releaseOverview = resolve;
    });
    let releaseDetail!: () => void;
    const detailReady = new Promise<void>((resolve) => {
      releaseDetail = resolve;
    });
    server.use(
      http.get("*/v1/ui/overview", async () => {
        if (overviewMode === "error") {
          return new HttpResponse(null, { status: 500 });
        }
        if (overviewMode === "deferred") {
          await overviewReady;
        }
        return HttpResponse.json(sessionOverview);
      }),
      http.get("*/v1/ui/threads", ({ request }) => HttpResponse.json(
        new URL(request.url).searchParams.has("q")
          ? {
            threads: [{
              ...threadsPage.threads[0]!,
              match: {
                message_id: "ms_hidden",
                sender: "claude-host",
                created_at: "2026-11-06T10:05:00Z",
                snippet: "Matched snippet.",
              },
            }],
          }
          : threadsPage,
      )),
      http.get("*/v1/ui/threads/:id", async () => {
        await detailReady;
        return HttpResponse.json(threadDetail);
      }),
    );
    render(<App refreshGap={0} connect={(frame) => { onFrame = frame; return () => {}; }} />);
    await user.type(await screen.findByRole("searchbox", { name: "Search mail" }), "Matched");
    await user.click(screen.getByRole("button", { name: "Search" }));
    await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));

    overviewMode = "error";
    act(() => onFrame?.({ cursor: 2, kind: "changed" }));
    const retry = await screen.findByRole("button", { name: "Try again" });
    expect(screen.queryByRole("heading", { name: "Search results" })).toBeNull();

    await act(async () => {
      releaseDetail();
    });

    overviewMode = "deferred";
    await user.click(retry);
    await act(async () => {
      releaseOverview();
    });
    expect(await screen.findByText("This link is unavailable.")).toHaveAttribute("role", "status");
    expect(screen.getByRole("heading", { name: "Search results" })).toHaveFocus();
  });

  it("focuses the exact linked message after a failed first read is retried", async () => {
    const user = userEvent.setup();
    const reads = observeThreadReads();
    let first = true;
    server.use(http.get("*/v1/ui/threads/:id", () => {
      if (first) {
        first = false;
        return new HttpResponse(null, { status: 500 });
      }
      return HttpResponse.json(threadDetail);
    }));
    window.history.replaceState(null, "", "#/messages/thread/ms_root/message/ms_root");
    render(<App connect={() => () => {}} />);
    expect(await screen.findByRole("heading", { name: "Iris could not load this view." })).toHaveFocus();
    await user.click(screen.getByRole("button", { name: "Try again" }));
    const exact = (await screen.findByText("All checks passed.")).closest("article");
    expect(exact).toHaveAttribute("data-linked-message", "yes");
    expect(exact).toHaveFocus();
    expect(reads()).toHaveLength(0);
  });

  it("copies canonical links without the activity scope or page query and reports clipboard failure", async () => {
    const user = userEvent.setup();
    const clipboard = vi.spyOn(navigator.clipboard, "writeText")
      .mockResolvedValueOnce(undefined)
      .mockResolvedValueOnce(undefined)
      .mockRejectedValueOnce(new Error("blocked"));
    window.history.replaceState(null, "", "?example=omitted#/activity/thread/ms_root");
    render(<App connect={() => () => {}} />);
    await screen.findByRole("button", { name: /Open thread: Rollout check/ });
    await user.click(await screen.findByRole("button", { name: "Copy thread link" }));
    expect(clipboard).toHaveBeenNthCalledWith(1, `${window.location.origin}/#/messages/thread/ms_root`);
    expect(await screen.findByRole("status")).toHaveTextContent("Link copied.");

    const copy = screen.getByRole("button", { name: /^Copy message link claude-host / });
    await user.click(copy);
    expect(clipboard).toHaveBeenNthCalledWith(2, `${window.location.origin}/#/messages/thread/ms_root/message/ms_root`);
    await user.click(copy);
    expect(await screen.findByRole("status")).toHaveTextContent("Could not copy the link.");
    window.history.replaceState(null, "", "/");
  });

  it("names each message's copy-link button after its sender and time", async () => {
    const reply = { ...threadDetail.messages[0]!, id: "ms_reply", sender: "codex-host", created_at: "2026-05-02T09:30:00Z" };
    server.use(http.get("*/v1/ui/threads/:id", () => HttpResponse.json({ ...threadDetail, messages: [...threadDetail.messages, reply] })));
    window.history.replaceState(null, "", "#/messages/thread/ms_root");
    render(<App connect={() => () => {}} />);
    const first = await screen.findByRole("button", { name: /^Copy message link claude-host / });
    const second = screen.getByRole("button", { name: /^Copy message link codex-host / });
    expect(first).not.toBe(second);
    expect(second).toHaveAccessibleName(`Copy message link codex-host ${screen.getAllByRole("time").find((time) => time.getAttribute("datetime") === reply.created_at)!.textContent}`);
    window.history.replaceState(null, "", "/");
  });

  it("supports browser back and forward, runtime hashchange fallbacks, and skip-to-content without losing the view", async () => {
    const user = userEvent.setup();
    render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { name: "My messages" });
    await hashIs("#/messages");

    await user.click(screen.getByRole("button", { name: "All activity" }));
    await hashIs("#/activity");
    await user.click(screen.getByRole("button", { name: /^Fleet/ }));
    await hashIs("#/fleet");
    await user.click(screen.getByRole("link", { name: "Skip to content" }));
    expect(screen.getByRole("main")).toHaveFocus();
    await hashIs("#/fleet");
    await user.click(screen.getByRole("button", { name: /^Claims/ }));
    await hashIs("#/claims");

    window.history.back();
    await waitFor(() => expect(screen.getByRole("main")).toHaveAttribute("data-view", "fleet"));
    window.history.back();
    await waitFor(() => expect(within(screen.getByRole("navigation")).getByRole("button", { name: "All activity" })).toHaveAttribute("aria-current", "page"));
    window.history.back();
    await waitFor(() => expect(within(screen.getByRole("navigation")).getByRole("button", { name: /^My messages/ })).toHaveAttribute("aria-current", "page"));
    window.history.forward();
    await waitFor(() => expect(within(screen.getByRole("navigation")).getByRole("button", { name: "All activity" })).toHaveAttribute("aria-current", "page"));

    // An invalid hashchange while mounted falls back cleanly, and clearing hash restores the latched view.
    act(() => {
      window.location.hash = "#/not-a-view";
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });
    await hashIs("#/messages");
    await viewIs("messages");

    await user.click(screen.getByRole("button", { name: /^Fleet/ }));
    act(() => {
      window.history.replaceState(null, "", "/");
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });
    await hashIs("#/messages");
    await viewIs("messages");

    await user.click(screen.getByRole("button", { name: /^Fleet/ }));
    await hashIs("#/fleet");
    await user.click(screen.getByRole("link", { name: "Iris" }));
    await hashIs("#/messages");
    await viewIs("messages");
  });

  it("never triggers a thread read when navigating back to messages after leaving a deferred hidden open", async () => {
    const user = userEvent.setup({ delay: null });
    const changeVisibility = mockVisibility("hidden");
    const reads = observeThreadReads();
    render(<App connect={() => () => {}} />);
    await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
    expect(await screen.findByText("All checks passed.")).toBeVisible();
    await hashIs("#/messages/thread/ms_root");

    await user.click(screen.getByRole("button", { name: /^Fleet/ }));
    await hashIs("#/fleet");
    changeVisibility("visible");
    window.history.back();
    await waitFor(() => expect(screen.getByRole("main")).toHaveAttribute("data-view", "messages"));
    expect(await screen.findByText("All checks passed.")).toBeVisible();
    expect(reads()).toHaveLength(0);
  });

  it("persists all mailbox filters in the URL across reload and drops forbidden member parameters", async () => {
    const user = userEvent.setup();
    const ended = { ...sessionOverview.agents[0]!, id: "ag_ended", name: "codex-old", state: "ended" };
    const threadRequests: string[] = [];
    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json({ ...sessionOverview, agents: [...sessionOverview.agents, ended] })),
      http.get("*/v1/ui/threads", ({ request }) => {
        threadRequests.push(new URL(request.url).search);
        return HttpResponse.json(threadsPage);
      }),
    );

    const first = render(<App connect={() => () => {}} />);
    await user.click(await screen.findByRole("button", { name: "All activity" }));
    await user.selectOptions(screen.getByRole("combobox", { name: "Repository" }), "rp_iris");
    await user.click(screen.getByRole("checkbox", { name: "Include inactive agents" }));
    await user.selectOptions(screen.getByRole("combobox", { name: "Agent" }), "codex-old");
    await user.type(screen.getByRole("searchbox", { name: "Search mail" }), "release");
    await user.click(screen.getByRole("button", { name: "Search" }));
    await hashIs("#/activity?repository_id=rp_iris&agent=codex-old&q=release&inactive=1");
    first.unmount();

    threadRequests.length = 0;
    const second = render(<App connect={() => () => {}} />);
    expect(await screen.findByRole("heading", { name: "All activity" })).toBeVisible();
    expect(screen.getByRole("combobox", { name: "Repository" })).toHaveValue("rp_iris");
    expect(screen.getByRole("combobox", { name: "Agent" })).toHaveValue("codex-old");
    expect(screen.getByRole("checkbox", { name: "Include inactive agents" })).toBeChecked();
    expect(screen.getByRole("searchbox", { name: "Search mail" })).toHaveValue("release");
    await waitFor(() => expect(threadRequests.at(-1)).toContain("repository_id=rp_iris"));
    expect(threadRequests.at(-1)).toContain("agent=codex-old");
    expect(threadRequests.at(-1)).toContain("q=release");
    second.unmount();

    // Uncheck inactive while a thread is open in All activity.
    window.history.replaceState(null, "", "#/activity/thread/ms_root?repository_id=rp_iris&agent=codex-old&inactive=1");
    const third = render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { name: "Rollout check" });
    await user.click(screen.getByRole("checkbox", { name: "Include inactive agents" }));
    await hashIs("#/activity/thread/ms_root?repository_id=rp_iris&agent=codex-old");
    third.unmount();

    // A member loading forbidden agent/inactive params has them dropped cleanly.
    server.use(
      http.get("*/v1/ui/session", () => HttpResponse.json({
        ...operatorSession,
        account: { ...operatorSession.account, id: "ca_member", role: "member" },
      })),
    );
    window.history.replaceState(null, "", "#/messages?repository_id=rp_iris&agent=codex-old&q=check&inactive=1");
    render(<App connect={() => () => {}} />);
    expect(await screen.findByRole("heading", { name: "Messages" })).toBeVisible();
    await hashIs("#/messages?repository_id=rp_iris&q=check");
    expect(screen.getByRole("combobox", { name: "Repository" })).toHaveValue("rp_iris");
    expect(screen.getByRole("searchbox", { name: "Search mail" })).toHaveValue("check");
  });

  it("shows unread state and Mark as read for address-loaded and history-navigated threads without auto-acking", async () => {
    const user = userEvent.setup();
    const reads: { id: string; body: unknown }[] = [];
    let unread = 1;
    let acked = false;
    let readStatus = 200;
    let readCount = 1;
    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json({ ...sessionOverview, human_unread: unread })),
      http.get("*/v1/ui/threads", () => HttpResponse.json(threadsPage)),
      http.get("*/v1/ui/threads/:id", () => HttpResponse.json({
        ...threadDetail,
        messages: threadDetail.messages.map((message) => ({
          ...message,
          recipients: [{ name: "human", state: acked ? "acked" : "pending" }],
        })),
      })),
      http.post("*/v1/ui/threads/:id/read/:message", async ({ params, request }) => {
        reads.push({ id: String(params.id), body: await request.json() });
        if (readStatus !== 200) {
          return new HttpResponse(null, { status: readStatus });
        }
        acked = true;
        unread = 0;
        return HttpResponse.json({ read: readCount });
      }),
    );

    // 1. Reload / pasted link opens thread without acknowledging and shows Mark as read.
    window.history.replaceState(null, "", "#/messages/thread/ms_root");
    const first = render(<App connect={() => () => {}} />);
    const reader = within(await screen.findByRole("article", { name: "Rollout check" }));
    expect(reads).toHaveLength(0);
    expect(reader.getByText("1 unread")).toBeVisible();
    const markButton = reader.getByRole("button", { name: "Mark as read" });
    expect(markButton).toBeVisible();

    // 500 failure keeps button and surfaces error, then 400 triggers reload hint, then 200 marks read.
    readStatus = 500;
    await user.click(markButton);
    expect(await screen.findByRole("alert")).toHaveTextContent("Iris could not load this view.");
    expect(reader.getByRole("button", { name: "Mark as read" })).toBeEnabled();

    readStatus = 400;
    await user.click(markButton);
    expect(await screen.findByRole("alert")).toHaveTextContent("Reload the console to mark this thread read.");

    readStatus = 200;
    await user.click(markButton);
    await waitFor(() => expect(reader.queryByRole("button", { name: "Mark as read" })).toBeNull());
    expect(reads.at(-1)).toEqual({ id: "ms_root", body: { repository_id: "", last_message_id: "ms_root", message_ids: ["ms_root"] } });
    expect(await screen.findByRole("button", { name: /^My messages\s*0$/ })).toBeVisible();
    first.unmount();

    // 2. Explicit open -> Back to threads (same row focused) -> browser Back -> Mark as read with read: 0.
    acked = false;
    unread = 1;
    readCount = 0;
    reads.length = 0;
    window.history.replaceState(null, "", "#/messages");
    render(<App connect={() => () => {}} />);
    const row = await screen.findByRole("button", { name: /Open thread: Rollout check/ });
    await user.click(row);
    await waitFor(() => expect(reads).toHaveLength(1));
    await hashIs("#/messages/thread/ms_root");
    await user.click(screen.getByRole("button", { name: "Back to threads" }));
    await hashIs("#/messages");
    await waitFor(() => expect(row).toHaveFocus());

    // Browser Back re-opens the thread via popstate WITHOUT auto-acknowledging again.
    acked = false;
    unread = 1;
    reads.length = 0;
    window.history.back();
    await hashIs("#/messages/thread/ms_root");
    const restoredReader = within(await screen.findByRole("article", { name: "Rollout check" }));
    expect(reads).toHaveLength(0);
    await user.click(restoredReader.getByRole("button", { name: "Mark as read" }));
    await waitFor(() => expect(reads).toHaveLength(1));
    await waitFor(() => expect(restoredReader.queryByRole("button", { name: "Mark as read" })).toBeNull());

    // Browser Forward returns to the list at the same row.
    window.history.forward();
    await hashIs("#/messages");
    await waitFor(() => expect(row).toHaveFocus());
  });

  it("leaves unread the mail a merge adds to a shown thread until that mail is shown", async () => {
    const user = userEvent.setup();
    const shown = { ...threadDetail.messages[0]!, recipients: [{ name: "human", state: "pending" }] };
    // The source repository's older message, which this view could not see before the merge.
    const added = { ...shown, id: "ms_merged", body: "From the merged repository." };
    let messages = [shown];
    const reads: { path: string; ids?: string[] }[] = [];
    server.use(
      http.get("*/v1/ui/threads/:id", () => HttpResponse.json({ ...threadDetail, messages })),
      // The hub marks the messages named, and without names everything up to the watermark.
      http.post("*/v1/ui/threads/:id/read/:message", async ({ request }) => {
        const { message_ids: ids } = await request.json() as { message_ids?: string[] };
        reads.push({ path: new URL(request.url).pathname, ids });
        const marked = messages.filter((message) => message.recipients[0]!.state === "pending" && (ids === undefined || ids.includes(message.id)));
        messages = messages.map((message) => marked.includes(message) ? { ...message, recipients: [{ name: "human", state: "acked" }] } : message);
        return HttpResponse.json({ read: marked.length });
      }),
    );
    window.history.replaceState(null, "", "#/messages/thread/ms_root?repository_id=rp_iris");
    render(<App connect={() => () => {}} />);
    const reader = within(await screen.findByRole("article", { name: "Rollout check" }));
    const mark = await reader.findByRole("button", { name: "Mark as read" });

    // The merge happens while the console still shows what it loaded.
    messages = [added, shown];
    await user.click(mark);
    expect(await reader.findByText("From the merged repository.")).toBeVisible();
    expect(reader.getByText("1 unread")).toBeVisible();
    // The watermark is the same as before, and the added message is on the screen now.
    await user.click(reader.getByRole("button", { name: "Mark as read" }));
    await waitFor(() => expect(reader.queryByRole("button", { name: "Mark as read" })).toBeNull());
    expect(reader.queryByText("1 unread")).toBeNull();
    const path = "/v1/ui/threads/ms_root/read/ms_root";
    expect(reads).toEqual([{ path, ids: ["ms_root"] }, { path, ids: ["ms_merged"] }]);
  });

  it.each([undefined, ""])("shows reload hint when clicking Mark as read on an address-loaded thread without watermark (%s)", async (highWater) => {
    const user = userEvent.setup();
    server.use(
      http.get("*/v1/ui/threads/:id", () => HttpResponse.json({
        ...threadDetail,
        high_water_message_id: highWater,
      })),
    );
    window.history.replaceState(null, "", "#/messages/thread/ms_root");
    render(<App connect={() => () => {}} />);
    const reader = within(await screen.findByRole("article", { name: "Rollout check" }));
    await user.click(reader.getByRole("button", { name: "Mark as read" }));
    expect(reader.getByRole("alert")).toHaveTextContent(englishTranslation.operator.readReload);
  });

  it("canonicalizes non-canonical filter parameters on runtime hashchange", async () => {
    server.use(
      http.get("*/v1/ui/session", () => HttpResponse.json({
        ...operatorSession,
        account: { ...operatorSession.account, id: "ca_member", role: "member" },
      })),
    );
    render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { name: "Messages" });
    act(() => {
      window.location.hash = "#/messages?repository_id=rp_iris&agent=claude-host&inactive=1";
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });
    await hashIs("#/messages?repository_id=rp_iris");
  });

  it("clears the previous session's URL hash on sign-out without wiping an unauthenticated visitor's link", async () => {
    const user = userEvent.setup();
    server.use(
      http.post("*/v1/ui/logout", () => new HttpResponse(null, { status: 204 })),
    );
    window.history.replaceState(null, "", "#/compose");
    render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { level: 1, name: "New message" });
    await user.click(screen.getByRole("button", { name: "Sign out" }));
    await screen.findByLabelText("Username");
    expect(window.location.hash).toBe("");
  });
});
