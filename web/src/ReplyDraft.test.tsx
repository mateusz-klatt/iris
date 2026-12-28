import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { StrictMode } from "react";
import { beforeEach, describe, expect, it } from "vitest";
import { App } from "./App";
import type {
  ThreadDetail,
  ThreadMessage,
  WatchFrame,
  WatchStatus,
} from "./api";
import i18n from "./i18n";
import { reviewAndSend } from "./test/send";
import { server, threadDetail } from "./test/server";

beforeEach(async () => {
  document.documentElement.lang = "en";
  await i18n.changeLanguage("en");
});

function message(
  id: string,
  sender: string,
  to: string[],
  subject = "Rollout check",
): ThreadMessage {
  return {
    id,
    sender,
    recipients: to.map((name) => ({ name, state: "pending" })),
    subject,
    body: id,
    created_at: "2026-11-06T10:05:00Z",
  };
}

// serveThread answers the thread with the messages it holds at each request, and counts them.
function serveThread(messages: ThreadMessage[]) {
  const state = { messages, loads: 0 };
  server.use(
    http.get("*/v1/ui/threads/ms_root", () => {
      state.loads++;
      const detail: ThreadDetail = { id: "ms_root", high_water_message_id: state.messages.at(-1)?.id ?? "", messages: state.messages };
      return HttpResponse.json(detail);
    }),
  );
  return state;
}

function watched() {
  const feed: { send?: (frame: WatchFrame) => void } = {};
  const connect = (
    frame: (value: WatchFrame) => void,
    status?: (value: WatchStatus) => void,
  ) => {
    feed.send = frame;
    status?.("live");
    return () => undefined;
  };
  return { feed, connect };
}

async function openThread(
  connect: NonNullable<Parameters<typeof App>[0]>["connect"],
  refreshGap = 0,
) {
  render(<App refreshGap={refreshGap} connect={connect} />);
  await userEvent
    .setup({ delay: null })
    .click(await screen.findByRole("button", { name: /Rollout check/ }));
  return within(await screen.findByRole("article", { name: "Rollout check" }));
}

// Gap review A14: a live refresh must not take the reply from under the operator.
describe("console reply draft", () => {
  it("counts parsed addresses before review and preserves the reply while correcting the limit", async () => {
    const user = userEvent.setup({ delay: null });
    const sent: unknown[] = [];
    server.use(
      http.post("*/v1/ui/messages", async ({ request }) => {
        sent.push(await request.json());
        return new HttpResponse(null, { status: 204 });
      }),
    );
    serveThread(threadDetail.messages);
    const detail = await openThread(watched().connect);
    const to = detail.getByRole("textbox", { name: "Recipients" });
    const subject = detail.getByRole("textbox", { name: "Subject" });
    const body = detail.getByRole("textbox", { name: "Message" });
    fireEvent.change(subject, { target: { value: "Release handoff" } });
    await user.type(body, "The new build is ready.");

    fireEvent.change(to, { target: { value: " , ,  " } });
    const review = detail.getByRole("button", { name: "Review" });
    expect(to).toHaveAccessibleDescription("Selected 0 (maximum 100)");
    expect(review).toBeDisabled();
    fireEvent.submit(review.closest("form")!);
    expect(detail.queryByRole("button", { name: "Reply" })).not.toBeInTheDocument();

    const addresses = ["repo:atlas", "human:rp_atlas", ...Array.from({ length: 98 }, (_, index) => `agent-${index + 1}`)];
    fireEvent.change(to, { target: { value: "  , repo:atlas , " } });
    expect(to).toHaveAccessibleDescription("Selected 1 (maximum 100)");
    await user.click(review);
    expect(detail.getByRole("button", { name: "Reply" })).toBeEnabled();

    const atLimit = ` , ${addresses.join(" , ")} , , `;
    fireEvent.change(to, { target: { value: atLimit } });
    expect(to).toHaveAccessibleDescription("Selected 100 (maximum 100)");
    expect(detail.queryByRole("alert")).not.toBeInTheDocument();
    expect(detail.getByRole("button", { name: "Review" })).not.toHaveAttribute("aria-describedby");
    await user.click(detail.getByRole("button", { name: "Review" }));
    expect(detail.getByRole("button", { name: "Reply" })).toBeEnabled();

    const overLimit = `${atLimit} repo:atlas`;
    fireEvent.change(to, { target: { value: overLimit } });
    const count = detail.getByText("Selected 101 (maximum 100)");
    expect(count).not.toHaveAttribute("aria-live");
    expect(count).toHaveAttribute("aria-atomic", "true");
    expect(detail.getByRole("alert")).toBe(count);
    expect(count).toHaveClass("recipient-count-over");
    expect(detail.getByRole("button", { name: "Review" })).toHaveAccessibleDescription("Selected 101 (maximum 100)");
    const changedSelection = `${overLimit}, human:rp_atlas`;
    fireEvent.change(to, { target: { value: changedSelection } });
    expect(detail.getByText("Selected 102 (maximum 100)")).toBe(count);
    expect(to).toHaveAccessibleDescription("Selected 102 (maximum 100)");
    expect(detail.getByRole("button", { name: "Review" })).toBeDisabled();
    fireEvent.submit(to.closest("form")!);
    expect(detail.queryByRole("button", { name: "Reply" })).not.toBeInTheDocument();
    expect(to).toHaveValue(changedSelection);
    expect(subject).toHaveValue("Release handoff");
    expect(body).toHaveValue("The new build is ready.");
    expect(sent).toHaveLength(0);

    fireEvent.change(to, { target: { value: atLimit } });
    await reviewAndSend(user, detail, "Reply");
    await waitFor(() => expect(sent).toHaveLength(1));
    expect(sent[0]).toMatchObject({
      to: addresses,
      reply_to: "ms_root",
      subject: "Release handoff",
      body: "The new build is ready.",
    });
  });

  it("keeps what the operator typed when an unrelated event refreshes the thread", async () => {
    const user = userEvent.setup({ delay: null });
    const thread = serveThread(threadDetail.messages);
    const { feed, connect } = watched();
    const detail = await openThread(connect);
    await user.clear(detail.getByRole("textbox", { name: "Recipients" }));
    await user.type(
      detail.getByRole("textbox", { name: "Recipients" }),
      "codex-host",
    );
    await user.type(
      detail.getByRole("textbox", { name: "Message" }),
      "Half a thought",
    );
    const loads = thread.loads;
    thread.messages = [
      ...threadDetail.messages,
      message("ms_next", "claude-host", ["human"]),
    ];
    feed.send?.({ cursor: 200, kind: "changed" });
    await waitFor(() => expect(thread.loads).toBeGreaterThan(loads));
    await screen.findByText("ms_next");
    expect(detail.getByRole("textbox", { name: "Message" })).toHaveValue(
      "Half a thought",
    );
    expect(detail.getByRole("textbox", { name: "Recipients" })).toHaveValue(
      "codex-host",
    );
  });

  it("answers the newest message on refresh while the operator has not started a reply", async () => {
    const user = userEvent.setup({ delay: null });
    const bodies: unknown[] = [];
    server.use(
      http.post("*/v1/ui/messages", async ({ request }) => {
        bodies.push(await request.json());
        return new HttpResponse(null, { status: 204 });
      }),
    );
    const thread = serveThread(threadDetail.messages);
    const { feed, connect } = watched();
    const detail = await openThread(connect);
    thread.messages = [
      ...threadDetail.messages,
      message("ms_next", "claude-host", ["human"]),
    ];
    feed.send?.({ cursor: 200, kind: "changed" });
    await screen.findByText("ms_next");
    await user.type(
      detail.getByRole("textbox", { name: "Message" }),
      "Thanks.",
    );
    await reviewAndSend(user, detail, "Reply");
    await waitFor(() => expect(bodies).toHaveLength(1));
    expect(bodies[0]).toMatchObject({
      to: ["claude-host"],
      reply_to: "ms_next",
    });

    // After a send nothing of the operator's is left, so the next refresh answers the newest.
    thread.messages = [
      ...thread.messages,
      message("ms_mine", "human", ["claude-host"]),
      message("ms_third", "claude-host", ["human"]),
    ];
    feed.send?.({ cursor: 201, kind: "changed" });
    await screen.findByText("ms_third");
    await user.type(detail.getByRole("textbox", { name: "Message" }), "Again.");
    await reviewAndSend(user, detail, "Reply");
    await waitFor(() => expect(bodies).toHaveLength(2));
    expect(bodies[1]).toMatchObject({
      to: ["claude-host"],
      reply_to: "ms_third",
    });
  });

  it("addresses a follow-up to whom the operator wrote last, not to the agent that wrote before", async () => {
    const user = userEvent.setup({ delay: null });
    const bodies: unknown[] = [];
    server.use(
      http.post("*/v1/ui/messages", async ({ request }) => {
        bodies.push(await request.json());
        return new HttpResponse(null, { status: 204 });
      }),
    );
    serveThread([
      message("ms_root", "claude-host", ["human"]),
      message("ms_mine", "human", ["codex-host", "kimi-host"]),
    ]);
    const detail = await openThread(watched().connect);
    await user.type(detail.getByRole("textbox", { name: "Message" }), "And one more thing.");
    await reviewAndSend(user, detail, "Reply");
    await waitFor(() => expect(bodies).toHaveLength(1));
    expect(bodies[0]).toMatchObject({ to: ["codex-host", "kimi-host"], reply_to: "ms_mine" });
  });

  // After a mailbox handover one session has two of the addresses, and it would get a reply twice.
  it("leaves out the address whose copy a handover settled", async () => {
    serveThread([
      {
        ...message("ms_root", "human", []),
        recipients: [
          { name: "claude-host", state: "acked", duplicate_of: "claude-host-2" },
          { name: "claude-host-2", state: "acked" },
          { name: "codex-host", state: "pending" },
        ],
      },
    ]);
    const detail = await openThread(watched().connect);
    expect(detail.getByRole("textbox", { name: "Recipients" })).toHaveValue(
      "claude-host-2, codex-host",
    );
  });

  it("addresses a thread only the operator wrote to whoever they wrote to", async () => {
    serveThread([
      message("ms_root", "human", ["claude-host", "human", "codex-host"]),
    ]);
    const detail = await openThread(watched().connect);
    expect(detail.getByRole("textbox", { name: "Recipients" })).toHaveValue(
      "claude-host, codex-host",
    );
  });

  // StrictMode calls state updaters twice in development; the draft must come out the same.
  it("offers and refreshes the draft the same way under StrictMode", async () => {
    const user = userEvent.setup({ delay: null });
    const bodies: unknown[] = [];
    server.use(
      http.post("*/v1/ui/messages", async ({ request }) => {
        bodies.push(await request.json());
        return new HttpResponse(null, { status: 204 });
      }),
    );
    const thread = serveThread([...threadDetail.messages, message("ms_mine", "human", ["claude-host"])]);
    const { feed, connect } = watched();
    render(
      <StrictMode>
        <App refreshGap={0} connect={connect} />
      </StrictMode>,
    );
    await user.click(await screen.findByRole("button", { name: /Rollout check/ }));
    const detail = within(await screen.findByRole("article", { name: "Rollout check" }));
    await waitFor(() => expect(detail.getByRole("textbox", { name: "Recipients" })).toHaveValue("claude-host"));
    thread.messages = [...thread.messages, message("ms_next", "claude-host", ["human"])];
    feed.send?.({ cursor: 300, kind: "changed" });
    await screen.findByText("ms_next");
    await user.type(detail.getByRole("textbox", { name: "Message" }), "Kept.");
    feed.send?.({ cursor: 301, kind: "changed" });
    await waitFor(() => expect(thread.loads).toBeGreaterThan(2));
    expect(detail.getByRole("textbox", { name: "Message" })).toHaveValue("Kept.");
    await reviewAndSend(user, detail, "Reply");
    await waitFor(() => expect(bodies).toHaveLength(1));
    expect(bodies[0]).toMatchObject({ to: ["claude-host"], body: "Kept.", reply_to: "ms_next" });
  });
});
