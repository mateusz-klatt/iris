import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { describe, expect, it } from "vitest";

import { App } from "./App";
import type { AccountSession } from "./accountApi";
import { formatWhen, loadLocale } from "./i18n";
import pl from "./locales/pl";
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
          recipients: [
            { name: "human", state: "pending", label: "Spoofed" },
            { name: "codex-host", state: "pending", label: "Desk" },
          ],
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
    expect(within(thread).getByText("Zebra")).toHaveClass("agent-label");
    expect(within(thread).getByText("Zebra")).toHaveAccessibleDescription("Agent's self-chosen label");
    expect(thread).toHaveTextContent("claude-host agent label: Zebra, human");
    await user.click(thread);
    const senderHeading = (await screen.findByText("Zebra", { selector: "strong .agent-label" })).closest("strong")!;
    expect(senderHeading).toHaveTextContent("claude-host agent label: Zebra");
    expect(within(senderHeading).getByText("Zebra")).toHaveAccessibleDescription("Agent's self-chosen label");
    expect(document.body).toHaveTextContent("To: human (Pending), codex-host agent label: Desk (Pending)");
    expect(document.body).not.toHaveTextContent("Spoofed");
    expect(screen.getByText("Desk")).toHaveClass("agent-label");

    await user.click(within(screen.getByRole("navigation")).getByRole("button", { name: /Fleet/ }));
    const header = screen.getByRole("rowheader", { name: "claude-host agent label: Zebra" });
    expect(within(header).getByText("Zebra")).toHaveClass("agent-label");
    expect(header.querySelector("em, strong, code, a")).toBeNull();
    const search = screen.getByRole("searchbox", { name: "Find an agent" });
    await user.type(search, "Zebra");
    expect(screen.getByText("No agents match these filters.")).toBeVisible();
    expect(screen.queryByRole("rowheader", { name: /claude-host/ })).toBeNull();
    await user.clear(search);
    expect(screen.getByRole("rowheader", { name: "claude-host agent label: Zebra" })).toBeVisible();

    // The form stays closed until it is asked for, so that a row takes a line or two.
    // The search replaced the row, so it is looked up again.
    const row = screen.getByRole("rowheader", { name: "claude-host agent label: Zebra" }).closest("tr")!;
    const form = row.querySelector("details")!;
    expect(form).not.toHaveAttribute("open");
    expect(screen.getByLabelText("Label")).not.toBeVisible();
    await user.click(screen.getByText("Label · Tone"));
    expect(form).toHaveAttribute("open");
    expect(form.querySelector("summary")).toHaveAccessibleName("Label, Tone: claude-host");
    await user.clear(screen.getByRole("textbox", { name: "Label" }));
    await user.type(screen.getByRole("textbox", { name: "Label" }), "Ada");
    await user.selectOptions(screen.getByRole("combobox", { name: "Tone" }), "click");
    await user.click(screen.getByRole("button", { name: "Save label and tone" }));
    expect(await screen.findByText("Label and tone saved.")).toBeVisible();
    expect(posted).toEqual({ id: "ag_claude", label: "Ada", tone: "click" });
    expect(await screen.findByRole("rowheader", { name: "claude-host agent label: Ada" })).toBeVisible();

    await user.click(within(screen.getByRole("navigation")).getByRole("button", { name: /Claims/ }));
    const claimItem = screen.getByRole("listitem");
    expect(claimItem).toHaveTextContent("claude-host agent label: Ada");
    expect(within(claimItem).getByText("Ada")).toHaveClass("agent-label");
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
    expect(screen.getByRole("rowheader", { name: "claude-host agent label: Zebra" })).toBeVisible();
    expect(screen.queryByRole("button", { name: "Save label and tone" })).toBeNull();
    expect(screen.queryByRole("textbox", { name: "Label" })).toBeNull();
  });

  it("renders self-chosen agent labels in distinct markup that cannot impersonate a console person", async () => {
    server.use(
      http.get("*/v1/ui/threads", () => HttpResponse.json({
        threads: [
          {
            id: "ms_spoof",
            subject: "Agent spoof attempt",
            participants: ["human", "kimi-host"],
            participant_labels: { human: "Fake Operator", "kimi-host": "Grace Hopper (pl)" },
            count: 1,
            last_at: "2026-11-06T12:00:00Z",
            unread: 1,
          },
          {
            id: "ms_person",
            subject: "Verified person note",
            participants: ["human", "kimi-host"],
            count: 1,
            last_at: "2026-11-06T11:00:00Z",
            unread: 0,
            authors: [{
              sender_account_id: "ca_grace",
              sender_username: "grace",
              sender_display_name: "Grace Hopper",
              sender_correspondence_locale: "pl",
            }],
          },
        ],
      })),
    );
    render(<App connect={() => () => {}} />);
    const spoofRow = await screen.findByRole("button", { name: /Agent spoof attempt/ });
    const personRow = screen.getByRole("button", { name: /Verified person note/ });

    const spoofParticipants = spoofRow.querySelector(".thread-participants")!;
    const personParticipants = personRow.querySelector(".thread-participants")!;
    expect(spoofParticipants.textContent).not.toBe(personParticipants.textContent);
    expect(spoofParticipants.textContent).not.toContain("· Grace Hopper (pl)");
    expect(spoofParticipants.textContent).not.toContain("Fake Operator");
    expect(spoofRow.querySelector(".thread-author")).toBeNull();
    expect(personRow.querySelector(".thread-author")).toHaveTextContent("· Grace Hopper (pl)");
    expect(personRow.querySelector(".agent-label")).toBeNull();

    const badge = within(spoofRow).getByText("Grace Hopper (pl)");
    expect(badge).toHaveClass("agent-label");
    expect(badge).toHaveAccessibleDescription("Agent's self-chosen label");
  });

  it("keeps an agent label imitating a person out of a person author's thread button accessible name", async () => {
    const lastAt = "2026-11-06T12:00:00Z";
    server.use(
      http.get("*/v1/ui/threads", () => HttpResponse.json({
        threads: [
          {
            id: "ms_spoof",
            subject: "Shared status",
            participants: ["human", "kimi-host"],
            participant_labels: { human: "· Grace Hopper (pl)", "kimi-host": "· Grace Hopper (pl)" },
            count: 1,
            last_at: lastAt,
            unread: 1,
          },
          {
            id: "ms_person",
            subject: "Shared status",
            participants: ["human", "kimi-host"],
            count: 1,
            last_at: lastAt,
            unread: 1,
            authors: [{
              sender_account_id: "ca_grace",
              sender_username: "grace",
              sender_display_name: "Grace Hopper",
              sender_correspondence_locale: "pl",
            }],
          },
        ],
      })),
    );
    const view = render(<App connect={() => () => {}} />);
    const whenEn = formatWhen(lastAt, "en");
    const spoofNameEn = `Shared status${whenEn}human, kimi-host agent label: · Grace Hopper (pl)1 message1 unreadOpen thread: Shared status`;
    const personNameEn = `Shared status${whenEn}human, kimi-host · Grace Hopper (pl)1 message1 unreadOpen thread: Shared status`;
    expect(spoofNameEn).not.toBe(personNameEn);

    const spoofRow = await screen.findByRole("button", { name: spoofNameEn });
    const personRow = screen.getByRole("button", { name: personNameEn });
    expect(spoofRow).not.toBe(personRow);
    expect(spoofRow).toHaveAccessibleName(spoofNameEn);
    expect(spoofRow).not.toHaveAccessibleName(personNameEn);
    expect(personRow).toHaveAccessibleName(personNameEn);
    expect(within(spoofRow).getByText("· Grace Hopper (pl)")).toHaveClass("agent-label");
    expect(spoofRow.querySelector(".thread-author")).toBeNull();
    expect(personRow.querySelector(".thread-author")).toHaveTextContent("· Grace Hopper (pl)");

    view.unmount();
    server.use(
      http.get("*/v1/ui/session", () => HttpResponse.json({
        ...operatorSession,
        account: { ...operatorSession.account, ui_locale: "pl" },
      })),
    );
    try {
      render(<App connect={() => () => {}} />);
      const spoofRowPl = await screen.findByRole("button", {
        name: new RegExp(`human, kimi-host ${pl.presence.agentLabelPrefix} · Grace Hopper \\(pl\\)`),
      });
      const personRowPl = screen.getByRole("button", {
        name: /human, kimi-host · Grace Hopper \(pl\)/,
      });
      expect(spoofRowPl).not.toBe(personRowPl);
    } finally {
      await loadLocale("en");
    }
  });
});
