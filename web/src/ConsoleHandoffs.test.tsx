import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { beforeEach, describe, expect, it } from "vitest";

import { App } from "./App";
import type { WatchFrame } from "./api";
import { handoffDetail, handoffsPage, operatorSession, server, sessionOverview } from "./test/server";

let asked: string[];
let onFrame: (frame: WatchFrame) => void;

beforeEach(() => {
  asked = [];
  server.use(
    http.post("*/v1/ui/handoffs/list", () => {
      asked.push("list");
      return HttpResponse.json(handoffsPage);
    }),
    http.post("*/v1/ui/handoffs/read", () => {
      asked.push("read");
      return HttpResponse.json(handoffDetail);
    }),
  );
});

function open(hash: string, session: { notes?: boolean; role?: string } = { notes: true }) {
  const { role = "operator", ...rest } = session;
  server.use(http.get("*/v1/ui/session", () => HttpResponse.json({ ...operatorSession, ...rest, account: { ...operatorSession.account, role } })));
  window.history.replaceState(null, "", `/${hash}`);
  return render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={0} />);
}

const hashIs = (hash: string) => waitFor(() => expect(window.location.hash).toBe(hash));
const menuItem = () => within(screen.getByRole("navigation")).getByRole("button", { name: "Handoffs" });
const follow = (hash: string) => act(() => {
  window.history.pushState(null, "", `/${hash}`);
  window.dispatchEvent(new Event("popstate"));
});

describe("the page of handoffs", () => {
  it("opens from the menu, and has the repository and the note in its address, but never the task", async () => {
    const user = userEvent.setup();
    open("");
    await screen.findByRole("heading", { level: 1, name: "My messages" });
    expect(menuItem()).not.toHaveAttribute("aria-current");
    await user.click(menuItem());
    await hashIs("#/handoffs");
    expect(menuItem()).toHaveAttribute("aria-current", "page");
    expect(screen.getByRole("heading", { level: 1, name: "Handoffs" })).toBeVisible();
    expect(screen.getByText("One short note for each task, for whoever goes on with it.")).toBeVisible();
    expect(asked).toEqual([]);

    await user.selectOptions(screen.getByRole("combobox", { name: "Repository" }), "iris");
    await hashIs("#/handoffs?repository_id=rp_iris");
    await user.click(await screen.findByRole("button", { name: "issue-42" }));
    await hashIs("#/handoffs?repository_id=rp_iris&note_id=nt_42");
    expect(await screen.findByRole("heading", { name: "issue-42" })).toBeVisible();

    act(() => window.history.back());
    expect(await screen.findByRole("button", { name: "issue-42" })).toBeVisible();
    await hashIs("#/handoffs?repository_id=rp_iris");
  });

  it("opens a member's link to one handoff, and its menu item leads to that repository's list", async () => {
    const user = userEvent.setup();
    open("#/handoffs?repository_id=rp_iris&note_id=nt_42", { notes: true, role: "member" });
    expect(await screen.findByRole("heading", { name: "issue-42" })).toBeVisible();
    expect(asked).toEqual(["read"]);
    await user.click(menuItem());
    expect(await screen.findByRole("button", { name: "issue-42" })).toBeVisible();
    await hashIs("#/handoffs?repository_id=rp_iris");
  });

  it("keeps the repository while another page is open, and reads the list again on the way back", async () => {
    const user = userEvent.setup();
    open("#/handoffs?repository_id=rp_iris");
    await screen.findByRole("button", { name: "issue-42" });
    follow("#/fleet");
    expect(await screen.findByRole("heading", { level: 1, name: "Fleet" })).toBeVisible();
    await user.click(menuItem());
    await hashIs("#/handoffs?repository_id=rp_iris");
    expect(await screen.findByRole("button", { name: "issue-42" })).toBeVisible();
    expect(asked).toEqual(["list", "list"]);
  });

  it("does not read again when the hub reports a change", async () => {
    open("#/handoffs?repository_id=rp_iris");
    await screen.findByRole("button", { name: "issue-42" });
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({ ...sessionOverview, human_unread: 9 })));
    act(() => onFrame({ cursor: 2, kind: "changed" }));
    expect(await screen.findByRole("button", { name: "My messages9" })).toBeVisible();
    expect(asked).toEqual(["list"]);
  });
});

it("signs out when a read of handoffs says that the session is over", async () => {
  const user = userEvent.setup();
  open("#/handoffs?repository_id=rp_iris");
  await screen.findByRole("button", { name: "issue-42" });
  server.use(http.post("*/v1/ui/handoffs/list", () => new HttpResponse(null, { status: 401 })));
  await user.click(screen.getByRole("button", { name: "Refresh" }));
  expect(await screen.findByLabelText("Username")).toBeVisible();
  expect(screen.queryByRole("button", { name: "issue-42" })).toBeNull();
});

it("gives a member no tools of an operator", async () => {
  server.use(http.post("*/v1/ui/handoffs/list", () => HttpResponse.json({ ...handoffsPage, can_manage: false })));
  open("#/handoffs?repository_id=rp_iris&note_id=nt_42", { notes: true, role: "member" });
  expect(await screen.findByRole("button", { name: "Update" })).toBeVisible();
  expect(screen.queryByRole("button", { name: "Delete" })).toBeNull();
});

describe("a hub with handoffs turned off", () => {
  it("leaves an operator the page, with one tool only", async () => {
    const user = userEvent.setup();
    open("", { notes: false });
    await screen.findByRole("heading", { level: 1, name: "My messages" });
    await user.click(menuItem());
    await hashIs("#/handoffs");
    expect(screen.getByText("Handoffs are turned off on this hub. You can still delete all handoffs of a repository.")).toBeVisible();
    await user.selectOptions(screen.getByRole("combobox", { name: "Repository" }), "iris");
    expect(await screen.findByRole("button", { name: "Delete all" })).toBeVisible();
    expect(asked).toEqual([]);
  });
});

describe("a hub without handoffs", () => {
  it.each([{ notes: false, role: "member" }, { notes: false, role: "viewer" }, {}])("does not offer the page, and leaves its address (session: %j)", async (session) => {
    open("#/handoffs?repository_id=rp_iris", session);
    expect(await screen.findByRole("heading", { level: 1, name: /^(My messages|Messages)$/ })).toBeVisible();
    await hashIs("#/messages");
    expect(screen.queryByRole("button", { name: "Handoffs" })).toBeNull();
    follow("#/handoffs");
    await hashIs("#/messages");
    expect(asked).toEqual([]);
  });
});
