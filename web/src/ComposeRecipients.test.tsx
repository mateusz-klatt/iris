import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { expect, it } from "vitest";
import { App } from "./App";
import type { OutgoingMessage, WatchFrame } from "./api";
import { agentsRoute, server, sessionOverview } from "./test/server";

it("requires a new selection when a reviewed recipient is recreated under the same name", async () => {
  let directory = sessionOverview;
  let onFrame: ((frame: WatchFrame) => void) | undefined;
  const sent: OutgoingMessage[] = [];
  server.use(
    http.get("*/v1/ui/overview", () => HttpResponse.json(directory)),
    agentsRoute(() => directory.agents),
    http.post("*/v1/ui/messages", async ({ request }) => {
      sent.push(await request.json() as OutgoingMessage);
      return new HttpResponse(null, { status: 204 });
    }),
  );
  const user = userEvent.setup({ delay: null });
  render(<App connect={(frame) => { onFrame = frame; return () => {}; }} />);
  await user.click(await screen.findByRole("button", { name: "+ New message" }));
  const compose = within(document.getElementById("compose")!);
  await user.click(compose.getByRole("checkbox", { name: /claude-host/ }));
  await user.type(compose.getByRole("textbox", { name: "Subject" }), "Identity check");
  await user.type(compose.getByRole("textbox", { name: "Message" }), "Original recipient only");
  await user.click(compose.getByRole("button", { name: "Review" }));
  expect(compose.getByText("claude-host (ag_claude)")).toBeVisible();
  directory = { ...sessionOverview, agents: [{ ...sessionOverview.agents[0]!, id: "ag_new" }] };
  onFrame?.({ cursor: 1, kind: "changed" });
  await waitFor(() => expect(compose.getByRole("alert")).toBeVisible());
  expect(compose.getByRole("button", { name: "Send" })).toBeDisabled();
  expect(compose.getByRole("checkbox", { name: /claude-host/ })).not.toBeChecked();
  expect(sent).toHaveLength(0);
  await user.click(compose.getByRole("button", { name: "Clear selection" }));
  expect(compose.queryByRole("heading", { name: "Check before sending" })).toBeNull();
  await user.click(compose.getByRole("checkbox", { name: /claude-host/ }));
  await user.click(compose.getByRole("button", { name: "Review" }));
  await user.click(compose.getByRole("button", { name: "Send" }));
  await waitFor(() => expect(sent).toHaveLength(1));
  expect(sent[0]?.to).toEqual(["ag_new"]);
});

it("reviews and sends only within the hub's recipient limit without losing the draft", async () => {
  const agents = Array.from({ length: 101 }, (_, index) => ({
    ...sessionOverview.agents[0]!,
    id: `ag_demo_${index + 1}`,
    name: `demo-agent-${index + 1}`,
  }));
  const sent: OutgoingMessage[] = [];
  server.use(
    http.get("*/v1/ui/overview", () => HttpResponse.json({ ...sessionOverview, agents })),
    http.post("*/v1/ui/messages", async ({ request }) => {
      sent.push(await request.json() as OutgoingMessage);
      return new HttpResponse(null, { status: 204 });
    }),
  );
  const user = userEvent.setup({ delay: null });
  render(<App connect={() => () => {}} />);
  await user.click(await screen.findByRole("button", { name: "+ New message" }));
  const compose = within(document.getElementById("compose")!);
  const subject = compose.getByRole("textbox", { name: "Subject" });
  const message = compose.getByRole("textbox", { name: "Message" });
  // Each keystroke and each single selection draws all 101 agents again. A paste and one press of
  // "Select all shown" reach the same state without the wait.
  await user.click(subject);
  await user.paste("Release notes");
  await user.click(message);
  await user.paste("Ready for review.");
  expect(compose.getByRole("group", { name: "Recipients" })).toHaveAccessibleDescription("Selected 0 (maximum 100)");
  expect(compose.getByRole("button", { name: "Review" })).toBeDisabled();

  const options = compose.getAllByRole("checkbox", { name: /demo-agent-/ });
  await user.click(options[0]!);
  expect(compose.getByText("Selected 1 (maximum 100)")).toBeVisible();
  await user.click(compose.getByRole("button", { name: "Review" }));
  expect(compose.getByRole("heading", { name: "Check before sending" })).toBeVisible();

  const extra = options[100]!;
  await user.click(compose.getByRole("button", { name: "Select all shown" }));
  await user.click(extra);
  expect(options.map((option) => (option as HTMLInputElement).checked)).toEqual(agents.map((_, index) => index < 100));
  const count = compose.getByText("Selected 100 (maximum 100)");
  expect(count).toBeVisible();
  expect(count).toHaveAttribute("aria-live", "polite");
  expect(count).not.toHaveClass("recipient-count-over");
  expect(compose.queryByRole("alert")).not.toBeInTheDocument();
  await user.click(compose.getByRole("button", { name: "Review" }));
  expect(compose.getByRole("button", { name: "Send" })).toBeEnabled();

  await user.click(extra);
  expect(compose.getByText("Selected 101 (maximum 100)")).toBe(count);
  expect(compose.getByRole("alert")).toBe(count);
  expect(count).not.toHaveAttribute("aria-live");
  expect(count).toHaveClass("recipient-count-over");
  const review = compose.getByRole("button", { name: "Review" });
  expect(review).toBeDisabled();
  expect(review).toHaveAccessibleDescription("Selected 101 (maximum 100)");
  fireEvent.submit(review.closest("form")!);
  expect(compose.queryByRole("button", { name: "Send" })).not.toBeInTheDocument();
  expect(subject).toHaveValue("Release notes");
  expect(message).toHaveValue("Ready for review.");
  expect(sent).toHaveLength(0);

  await user.click(extra);
  expect(compose.getByText("Selected 100 (maximum 100)")).toBe(count);
  expect(compose.queryByRole("alert")).not.toBeInTheDocument();
  expect(compose.getByRole("button", { name: "Review" })).not.toHaveAttribute("aria-describedby");
  await user.click(compose.getByRole("button", { name: "Review" }));
  await user.click(compose.getByRole("button", { name: "Send" }));
  await waitFor(() => expect(sent).toHaveLength(1));
  expect(sent[0]).toMatchObject({
    to: agents.slice(0, 100).map((agent) => agent.id),
    subject: "Release notes",
    body: "Ready for review.",
  });
}, 60000);

it("selects all shown recipients, warns past 100 without adding human, and states session budget on review", async () => {
  const agents = Array.from({ length: 101 }, (_, index) => ({
    ...sessionOverview.agents[0]!,
    id: `ag_bulk_${index + 1}`,
    name: `bulk-agent-${index + 1}`,
  }));
  server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({ ...sessionOverview, agents })));
  const user = userEvent.setup({ delay: null });
  render(<App connect={() => () => {}} />);
  await user.click(await screen.findByRole("button", { name: "+ New message" }));
  const compose = within(document.getElementById("compose")!);
  await user.click(compose.getByRole("textbox", { name: "Subject" }));
  await user.paste("Rebase notice");
  await user.click(compose.getByRole("textbox", { name: "Message" }));
  await user.paste("Please rebase.");

  await user.click(compose.getByRole("button", { name: "Select all shown" }));
  expect(compose.getByRole("checkbox", { name: /^human/ })).not.toBeChecked();
  expect(compose.getByRole("alert")).toHaveTextContent("Selected 101 (maximum 100)");
  expect(compose.getByRole("button", { name: "Review" })).toBeDisabled();

  await user.click(compose.getByRole("checkbox", { name: /bulk-agent-101/ }));
  await user.click(compose.getByRole("checkbox", { name: /^human/ }));
  expect(compose.getByText("Selected 101 (maximum 100)")).toBeVisible();
  expect(compose.getByRole("button", { name: "Review" })).toBeDisabled();

  await user.click(compose.getByRole("checkbox", { name: /bulk-agent-100/ }));
  expect(compose.getByText("Selected 100 (maximum 100)")).toBeVisible();
  await user.click(compose.getByRole("button", { name: "Review" }));
  const review = compose.getByRole("region", { name: "Check before sending" });
  expect(review).toHaveTextContent("Sessions receiving this message: 99.");
  expect(review).toHaveTextContent("Where wake is enabled, each session may be woken and spend model budget.");
});
