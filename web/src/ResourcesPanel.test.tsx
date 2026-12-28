import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, describe, expect, it, vi } from "vitest";

import { App } from "./App";
import type { Resource } from "./api";
import { loadLocale } from "./i18n";
import pl from "./locales/pl";
import { ResourcesPanel } from "./ResourcesPanel";
import { operatorSession, server, sessionOverview } from "./test/server";

const now = Date.parse("2026-12-28T10:00:00Z");
const held: Resource = {
  resource: "home/heavy",
  fence: 7,
  holder: "claude-home-sample",
  holder_label: "Zebra",
  repository_id: "rp_sample",
  host: "home",
  expires_at: "2026-12-28T10:00:45Z",
  waiting: 2,
};
const alone: Resource = { ...held, resource: "home/browser-9222", fence: 8, holder: "codex-home-iris", holder_label: undefined, waiting: undefined };
const free: Resource = { resource: "laptop/heavy" };

const row = (name: string) => screen.getByText(name).closest("li")!;
const button = (name: string, label: string) => within(row(name)).getByRole("button", { name: label });

afterEach(async () => {
  vi.useRealTimers();
  await loadLocale("en");
});

describe("ResourcesPanel", () => {
  function show(resources: Resource[], changing: number | string | null = null) {
    const onRevoke = vi.fn();
    const onRemove = vi.fn();
    const view = render(<ResourcesPanel resources={resources} projectName={(id) => `project ${id}`} changing={changing} onRevoke={onRevoke} onRemove={onRemove} />);
    return { ...view, onRevoke, onRemove };
  }

  it("says who holds a resource, where, how long and how many wait, and which ones are free", () => {
    vi.useFakeTimers({ now, toFake: ["Date", "setInterval", "clearInterval"] });
    show([alone, held, free]);
    expect(row("home/heavy")).toHaveTextContent(/^home\/heavyproject rp_sample · claude-home-sample agent label: Zebra · on home · Waiting: 2in 45 secondsRevoke$/);
    expect(row("home/browser-9222")).toHaveTextContent(/^home\/browser-9222project rp_sample · codex-home-iris · on homein 45 secondsRevoke$/);
    expect(row("laptop/heavy")).toHaveTextContent(/^laptop\/heavyFreeRemove$/);
    act(() => {
      vi.advanceTimersByTime(45_000);
    });
    expect(within(row("home/heavy")).getByText("Expired")).toBeVisible();
  });

  it("counts nothing down while every resource is free", () => {
    vi.useFakeTimers({ now, toFake: ["Date", "setInterval", "clearInterval"] });
    show([free]);
    expect(vi.getTimerCount()).toBe(0);
  });

  it("says that there are none, and that a reservation is only an agreement", () => {
    show([]);
    const section = within(screen.getByRole("article", { name: "Shared resources" }));
    expect(section.getByText("None yet.")).toBeVisible();
    expect(section.getByText(/A reservation is only an agreement: it keeps nobody out, and revoking it does not stop the holder's work\./)).toBeVisible();
  });

  it("revokes by fence and removes by name, and each button says which resource it is for", async () => {
    const user = userEvent.setup();
    const { onRevoke, onRemove } = show([held, free]);
    expect(button("home/heavy", "Revoke")).toHaveAccessibleDescription("home/heavy");
    expect(button("laptop/heavy", "Remove")).toHaveAccessibleDescription("laptop/heavy");
    await user.click(button("home/heavy", "Revoke"));
    await user.click(button("laptop/heavy", "Remove"));
    expect(onRevoke.mock.calls).toEqual([[7]]);
    expect(onRemove.mock.calls).toEqual([["laptop/heavy"]]);
  });

  it("locks only the button that waits for the hub", () => {
    const { unmount } = show([alone, held, free], 7);
    expect(button("home/heavy", "Revoking…")).toBeDisabled();
    expect(button("home/browser-9222", "Revoke")).toBeEnabled();
    expect(button("laptop/heavy", "Remove")).toBeEnabled();
    unmount();
    show([alone, held, free], "laptop/heavy");
    expect(button("laptop/heavy", "Remove")).toBeDisabled();
    expect(button("home/heavy", "Revoke")).toBeEnabled();
  });
});

describe("shared resources in the console", () => {
  const live = (resource: Resource) => ({ ...resource, expires_at: new Date(Date.now() + 30 * 60 * 1000).toISOString() });

  // open serves these resources, which a test can change, and goes to the reservations.
  async function open(resources: Resource[] | undefined, locale = "en") {
    const state = { resources };
    server.use(
      http.get("*/v1/ui/session", () => HttpResponse.json({ ...operatorSession, account: { ...operatorSession.account, ui_locale: locale } })),
      http.get("*/v1/ui/overview", () => HttpResponse.json({
        ...sessionOverview,
        repositories: [...sessionOverview.repositories, { id: "rp_sample", name: "sample", aliases: [] }],
        resources: state.resources,
      })),
    );
    const user = userEvent.setup();
    render(<App connect={() => () => {}} />);
    await user.click(await screen.findByRole("button", { name: new RegExp(`^(Claims|${pl.operator.claims}) ?\\d`) }));
    return { state, user };
  }

  it("lists them above the files and counts the reserved ones among the claims", async () => {
    await open([live(held), free]);
    const [resources, files] = screen.getAllByRole("article");
    expect(within(resources!).getByRole("heading", { name: "Shared resources" })).toBeVisible();
    expect(within(files!).getByRole("heading", { name: "File reservations" })).toBeVisible();
    expect(row("home/heavy")).toHaveTextContent("sample · claude-home-sample");
    expect(screen.getByRole("button", { name: /^Claims/ })).toHaveTextContent(`Claims${sessionOverview.claims.length + 1}`);
    expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("Claims");
  });

  it("shows no section to a member or with an older hub, which send no list", async () => {
    await open(undefined);
    expect(screen.queryByRole("heading", { name: "Shared resources" })).toBeNull();
    expect(screen.getByRole("heading", { name: "File reservations" })).toBeVisible();
    expect(screen.getByRole("button", { name: /^Claims/ })).toHaveTextContent(`Claims${sessionOverview.claims.length}`);
  });

  it("revokes a reservation and removes a free name", async () => {
    const { state, user } = await open([live(held), free]);
    const removed: unknown[] = [];
    server.use(
      http.post("*/v1/ui/claims/7/revoke", () => {
        state.resources = [{ resource: "home/heavy" }, free];
        return HttpResponse.json({ fence: 7, revoked: true });
      }),
      http.post("*/v1/ui/resources/remove", async ({ request }) => {
        removed.push(await request.json());
        state.resources = [{ resource: "home/heavy" }];
        return HttpResponse.json({});
      }),
    );
    await user.click(button("home/heavy", "Revoke"));
    await waitFor(() => expect(row("home/heavy")).toHaveTextContent(/^home\/heavyFreeRemove$/));
    await user.click(button("laptop/heavy", "Remove"));
    await waitFor(() => expect(screen.queryByText("laptop/heavy")).toBeNull());
    expect(removed).toEqual([{ resource: "laptop/heavy" }]);
  });

  it("shows who reserved a name that was free a moment ago, instead of an error", async () => {
    const { state, user } = await open([{ resource: "home/heavy" }]);
    server.use(http.post("*/v1/ui/resources/remove", () => {
      state.resources = [live(held)];
      return HttpResponse.json({ error: { code: "conflict" } }, { status: 409 });
    }));
    await user.click(button("home/heavy", "Remove"));
    await waitFor(() => expect(row("home/heavy")).toHaveTextContent("claude-home-sample"));
    expect(screen.queryByText("Iris could not load this view.")).toBeNull();
  });

  it("drops a name that somebody else has removed, instead of an error", async () => {
    const { state, user } = await open([{ resource: "home/heavy" }, free]);
    server.use(http.post("*/v1/ui/resources/remove", () => {
      state.resources = [free];
      return HttpResponse.json({ error: { code: "unknown_resource" } }, { status: 404 });
    }));
    await user.click(button("home/heavy", "Remove"));
    await waitFor(() => expect(screen.queryByText("home/heavy")).toBeNull());
    expect(screen.queryByText("Iris could not load this view.")).toBeNull();
  });

  it("speaks the console's language", async () => {
    await open([live(held), free], "pl");
    expect(await screen.findByRole("article", { name: pl.resources.title })).toHaveTextContent(pl.resources.hint);
    expect(row("home/heavy")).toHaveTextContent("Czeka: 2");
    expect(row("laptop/heavy")).toHaveTextContent(`${pl.resources.free}${pl.ownAssistants.remove}`);
  });
});
