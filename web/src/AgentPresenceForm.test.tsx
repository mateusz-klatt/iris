import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { describe, expect, it, vi } from "vitest";

import { AgentPresenceForm } from "./AgentPresenceForm";
import type { Agent } from "./api";
import { server, sessionOverview } from "./test/server";
import "./i18n";

const agent: Agent = { ...sessionOverview.agents[0]!, label: "Zebra", tone: "bell" };

describe("agent presence form", () => {
  it("sends the label and tone and shows that they were saved", async () => {
    let body: unknown;
    server.use(http.post("*/v1/ui/agents/:id/presence", async ({ request, params }) => {
      body = { id: params.id, ...(await request.json() as object) };
      return new HttpResponse(null, { status: 204 });
    }));
    const onSaved = vi.fn();
    const user = userEvent.setup();
    const view = render(<AgentPresenceForm agent={agent} onSaved={onSaved} onUnauthorized={vi.fn()} />);
    await user.clear(screen.getByRole("textbox", { name: "Label" }));
    await user.type(screen.getByRole("textbox", { name: "Label" }), "Ada");
    await user.selectOptions(screen.getByRole("combobox", { name: "Tone" }), "click");
    await user.click(screen.getByRole("button", { name: "Save label and tone" }));
    expect(await screen.findByRole("status")).toHaveTextContent("Label and tone saved.");
    expect(body).toEqual({ id: "ag_claude", label: "Ada", tone: "click" });
    expect(onSaved).toHaveBeenCalledOnce();
    view.rerender(<AgentPresenceForm agent={{ ...agent, label: "Ada", tone: "click" }} onSaved={onSaved} onUnauthorized={vi.fn()} />);
    expect(screen.getByRole("textbox", { name: "Label" })).toHaveValue("Ada");
    expect(screen.getByRole("combobox", { name: "Tone" })).toHaveValue("click");
  });

  it("says the save failed and leaves a signed-out session to the console", async () => {
    const onUnauthorized = vi.fn();
    const user = userEvent.setup();
    const { rerender } = render(<AgentPresenceForm agent={agent} onSaved={vi.fn()} onUnauthorized={onUnauthorized} />);
    server.use(http.post("*/v1/ui/agents/:id/presence", () => new HttpResponse(null, { status: 500 })));
    await user.click(screen.getByRole("button", { name: "Save label and tone" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("The label and tone could not be saved.");
    expect(onUnauthorized).not.toHaveBeenCalled();

    server.use(http.post("*/v1/ui/agents/:id/presence", () => new HttpResponse(null, { status: 401 })));
    rerender(<AgentPresenceForm agent={{ ...agent, label: undefined, tone: undefined }} onSaved={vi.fn()} onUnauthorized={onUnauthorized} />);
    await user.click(screen.getByRole("button", { name: "Save label and tone" }));
    expect(onUnauthorized).toHaveBeenCalledOnce();
  });

  it("reports a failure that never reached the hub", async () => {
    const fetchSpy = vi.spyOn(window, "fetch").mockRejectedValueOnce(new Error("network"));
    const user = userEvent.setup();
    render(<AgentPresenceForm agent={agent} onSaved={vi.fn()} onUnauthorized={vi.fn()} />);
    await user.click(screen.getByRole("button", { name: "Save label and tone" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("The label and tone could not be saved.");
    fetchSpy.mockRestore();
  });
});
