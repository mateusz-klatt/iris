import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { describe, expect, it } from "vitest";

import { App } from "./App";
import type { AccountSession } from "./accountApi";
import { operatorSession, server, sessionOverview, threadDetail, threadsPage } from "./test/server";

function labeledOverview(label: string, tone: string) {
  return {
    ...sessionOverview,
    agents: [{ ...sessionOverview.agents[0]!, label, tone }],
    claims: [{ ...sessionOverview.claims[0]!, holder_label: label }],
  };
}

describe("console agent labels", () => {
  it("shows a label beside the hub name, searches by the hub name, and lets an operator replace it", async () => {
    let label = "Zebra";
    let tone = "bell";
    let posted: unknown;
    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json(labeledOverview(label, tone))),
      http.get("*/v1/ui/threads", () => HttpResponse.json({
        threads: [{ ...threadsPage.threads[0]!, participant_labels: { "claude-host": "Zebra" } }],
      })),
      http.get("*/v1/ui/threads/:id", () => HttpResponse.json({
        ...threadDetail,
        messages: [{
          ...threadDetail.messages[0]!,
          sender_label: "Zebra",
          recipients: [{ name: "human", state: "pending", label: "Desk" }],
        }],
      })),
      http.post("*/v1/ui/agents/:id/presence", async ({ request, params }) => {
        const body = await request.json() as { label: string; tone: string };
        posted = { id: params.id, ...body };
        label = body.label;
        tone = body.tone;
        return new HttpResponse(null, { status: 204 });
      }),
    );
    const user = userEvent.setup();
    render(<App connect={() => () => {}} />);
    const thread = await screen.findByRole("button", { name: /Rollout check/ });
    expect(thread).toHaveTextContent("claude-host · Zebra");
    expect(thread).toHaveTextContent("human");
    await user.click(thread);
    expect(await screen.findByText("claude-host · Zebra", { selector: "strong" })).toBeVisible();
    expect(document.body).toHaveTextContent("human · Desk");

    await user.click(within(screen.getByRole("navigation")).getByRole("button", { name: /Fleet/ }));
    const header = screen.getByRole("rowheader", { name: "claude-host · Zebra" });
    expect(header.querySelector("*")).toBeNull();
    const search = screen.getByRole("searchbox", { name: "Find an agent" });
    await user.type(search, "Zebra");
    expect(screen.getByText("No agents match these filters.")).toBeVisible();
    expect(screen.queryByRole("rowheader", { name: /claude-host/ })).toBeNull();
    await user.clear(search);
    expect(screen.getByRole("rowheader", { name: "claude-host · Zebra" })).toBeVisible();

    await user.clear(screen.getByRole("textbox", { name: "Label" }));
    await user.type(screen.getByRole("textbox", { name: "Label" }), "Ada");
    await user.selectOptions(screen.getByRole("combobox", { name: "Tone" }), "click");
    await user.click(screen.getByRole("button", { name: "Save label and tone" }));
    expect(await screen.findByText("Label and tone saved.")).toBeVisible();
    expect(posted).toEqual({ id: "ag_claude", label: "Ada", tone: "click" });
    expect(await screen.findByRole("rowheader", { name: "claude-host · Ada" })).toBeVisible();

    await user.click(within(screen.getByRole("navigation")).getByRole("button", { name: /Claims/ }));
    expect(screen.getByRole("listitem")).toHaveTextContent("claude-host · Ada");
  });

  it("shows a member the label and no way to change it", async () => {
    const member: AccountSession = {
      ...operatorSession,
      account: { ...operatorSession.account, id: "ca_member", username: "member", role: "member" },
    };
    server.use(
      http.get("*/v1/ui/session", () => HttpResponse.json(member)),
      http.get("*/v1/ui/overview", () => HttpResponse.json(labeledOverview("Zebra", "bell"))),
    );
    const user = userEvent.setup();
    render(<App connect={() => () => {}} />);
    await user.click(await screen.findByRole("button", { name: /Fleet/ }));
    expect(screen.getByRole("rowheader", { name: "claude-host · Zebra" })).toBeVisible();
    expect(screen.queryByRole("button", { name: "Save label and tone" })).toBeNull();
    expect(screen.queryByRole("textbox", { name: "Label" })).toBeNull();
  });
});
