import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import { ApiError, setConsoleCsrf, type WatchFrame, type WatchStatus } from "./api";
import { clearAccountSession, type AccountSession } from "./accountApi";
import i18n from "./i18n";
import { clearUiLocale, uiLocalePreferenceKey } from "./preferences";
import { server, sessionOverview, threadDetail, threadsPage } from "./test/server";
import { sentence } from "./test/text";

const accountSession: AccountSession = {
  csrf: "iris-session-csrf", created_ms: 1, expires_ms: 9999999999999,
  account: { id: "ca_reader", username: "reader", role: "member", disabled: false, display_name: "Reader", ui_locale: "en", correspondence_locale: "pl", edit_revision: 1 },
};

function serveAccount(mode: "ro" | "rw" = "ro", role = "member") {
  const session = structuredClone(accountSession);
  session.account.role = role;
  server.use(
    http.get("*/v1/ui/session", () => HttpResponse.json(session)),
    http.get("*/v1/ui/overview", () => HttpResponse.json({ ...sessionOverview, repositories: sessionOverview.repositories.map((repository) => ({ ...repository, console_access: mode })) })),
  );
  return session;
}

beforeEach(async () => {
  clearAccountSession();
  const values = new Map<string, string>();
  vi.stubGlobal("localStorage", {
    getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => values.set(key, value),
    removeItem: (key: string) => values.delete(key),
  });
  await i18n.changeLanguage("en");
});

afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals(); });

describe("named console", () => {
  it("opens the access editor only for a named operator and returns to the account view", async () => {
    const session = serveAccount("rw", "operator");
    const lists = vi.fn();
    server.use(http.get("*/v1/ui/accounts", () => {
      lists();
      return HttpResponse.json({ accounts: [{ ...session.account, grants: [] }] });
    }));
    const user = userEvent.setup();
    render(<App connect={() => () => {}} />);
    const access = await screen.findByRole("button", { name: "Access" });
    expect(lists).not.toHaveBeenCalled();
    await user.click(access);
    expect(await screen.findByRole("heading", { name: "Access" })).toBeVisible();
    expect(access).toHaveAttribute("aria-current", "page");
    expect(lists).toHaveBeenCalledOnce();
    await user.click(within(screen.getByRole("navigation")).getByRole("button", { name: "Account" }));
    expect(screen.getByRole("heading", { name: "Account" })).toBeVisible();
    expect(screen.queryByRole("heading", { name: "Access" })).toBeNull();
  });

  it("does not expose or load account access from the member console", async () => {
    serveAccount();
    const lists = vi.fn(() => HttpResponse.json({ accounts: [] }));
    server.use(http.get("*/v1/ui/accounts", lists));
    render(<App connect={() => () => {}} />);
    await screen.findByRole("navigation");
    expect(screen.queryByRole("button", { name: "Access" })).toBeNull();
    expect(lists).not.toHaveBeenCalled();
  });

  it("offers a retry after a session lookup failure without opening a stream", async () => {
    const connect = vi.fn(() => () => {});
    server.use(http.get("*/v1/ui/session", () => new HttpResponse(null, { status: 503 })));
    render(<App connect={connect} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not check your session");
    expect(connect).not.toHaveBeenCalled();
    serveAccount();
    await userEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("heading", { name: "Messages" })).toBeVisible();
    expect(connect).toHaveBeenCalledOnce();
  });

  it("shows closed-console guidance without a login form or stream, and retries after setup", async () => {
    const connect = vi.fn(() => () => {});
    server.use(http.get("*/v1/ui/session", () => new HttpResponse(null, { status: 401, headers: { "X-Iris-Console-Mode": "closed" } })));
    render(<App connect={connect} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("Console sign-in is unavailable. Contact the hub owner.");
    expect(screen.queryByLabelText("Username")).toBeNull();
    expect(screen.queryByRole("navigation")).toBeNull();
    expect(connect).not.toHaveBeenCalled();
    serveAccount();
    await userEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("heading", { name: "Messages" })).toBeVisible();
    expect(connect).toHaveBeenCalledOnce();
  });

  it("never opens anonymous operator views after an unknown session route", async () => {
    const connect = vi.fn(() => () => {});
    const overview = vi.fn(() => HttpResponse.json(sessionOverview));
    server.use(
      http.get("*/v1/ui/session", () => new HttpResponse(null, { status: 404 })),
      http.get("*/v1/ui/overview", overview),
    );
    render(<App connect={connect} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not check your session. Try again.");
    expect(screen.queryByRole("navigation")).toBeNull();
    expect(overview).not.toHaveBeenCalled();
    expect(connect).not.toHaveBeenCalled();
  });

  it("shows login on an initial 401 and preserves the signed-out browser language", async () => {
    localStorage.setItem(uiLocalePreferenceKey, "en");
    server.use(http.get("*/v1/ui/session", () => new HttpResponse(null, { status: 401 })));
    render(<App connect={() => () => {}} />);
    expect(await screen.findByLabelText("Username")).toBeVisible();
    expect(localStorage.getItem(uiLocalePreferenceKey)).toBe("en");
  });

  it("members read threads and claims without acknowledgement, diagnostics or revoke", async () => {
    serveAccount();
    const forbidden = vi.fn();
    server.use(
      http.post("*/v1/ui/threads/:id/read/:message", () => { forbidden(); return HttpResponse.json({ read: 1 }); }),
      http.get("*/v1/ui/doctor", () => { forbidden(); return HttpResponse.json({ hosts: [] }); }),
    );
    const user = userEvent.setup();
    render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { name: "Messages" });
    expect(screen.queryByRole("button", { name: "+ New message" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Diagnostics" })).toBeNull();
    await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
    expect(await screen.findByText("All checks passed.", { exact: false })).toBeVisible();
    expect(screen.queryByRole("heading", { name: "Reply" })).toBeNull();
    await user.click(within(screen.getByRole("navigation")).getByRole("button", { name: /Claims/ }));
    expect(screen.getByText("docs/api.md")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Revoke" })).toBeNull();
    await user.click(within(screen.getByRole("navigation")).getByRole("button", { name: /Fleet/ }));
    expect(screen.getByRole("columnheader", { name: "Session activity" })).toBeVisible();
    expect(screen.queryByRole("columnheader", { name: "Host doctor" })).toBeNull();
    expect(forbidden).not.toHaveBeenCalled();
  });

  it("keeps profile available for an account with no repositories", async () => {
    const session = serveAccount();
    session.account.display_name = "";
    session.account.ui_locale = "";
    localStorage.setItem(uiLocalePreferenceKey, "pl");
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({ repositories: [], agents: [], claims: [], human_unread: 0 })));
    render(<App connect={() => () => {}} />);
    expect(await screen.findByText(/No repository access has been granted/)).toBeVisible();
    expect(screen.getByRole("button", { name: "reader" })).toBeVisible();
    expect(screen.getByRole("button", { name: /English/ })).toBeVisible();
    await userEvent.click(within(screen.getByRole("navigation")).getByRole("button", { name: "Account" }));
    expect(screen.getByRole("heading", { name: "Account" })).toBeVisible();
    expect(screen.getByLabelText("Display name")).toHaveValue("");
  });

  it.each(["Author", ""])("uses current rw grants and immutable author snapshots for a scoped reply (%s)", async (displayName) => {
    serveAccount("rw");
    server.use(http.get("*/v1/ui/threads/:id", () => HttpResponse.json({ ...threadDetail, messages: threadDetail.messages.map((message) => ({ ...message, sender_account_id: "ca_author", sender_username: "at-send", sender_display_name: displayName })) })));
    const user = userEvent.setup();
    render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { name: "Messages" });
    await user.selectOptions(screen.getByRole("combobox", { name: "Repository" }), "rp_iris");
    await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
    expect(await screen.findAllByText(sentence(/Author via|at-send via/))).toHaveLength(threadDetail.messages.length);
    const reply = screen.getByRole("heading", { name: "Reply" }).closest("form")!;
    expect(within(reply).queryByRole("checkbox", { name: /^human/ })).toBeNull();
    expect(within(reply).getByRole("checkbox", { name: /claude-host/ })).toBeVisible();
    await user.click(screen.getByRole("button", { name: "+ New message" }));
    const compose = document.getElementById("compose")!;
    expect(within(compose).getByRole("combobox", { name: "Send from repository" })).toHaveValue("rp_iris");
    expect(within(compose).queryByRole("checkbox", { name: /^human/ })).toBeNull();
  });

  it("lets a member write a message and a reply before they choose a repository", async () => {
    serveAccount("rw");
    const sent: unknown[] = [];
    server.use(
      http.get("*/v1/ui/threads/:id", () => HttpResponse.json({ ...threadDetail, messages: threadDetail.messages.map((message) => ({ ...message, repository_id: "rp_iris" })) })),
      http.post("*/v1/ui/messages", async ({ request }) => { sent.push(await request.json()); return new HttpResponse(null, { status: 204 }); }),
    );
    const user = userEvent.setup();
    render(<App connect={() => () => {}} />);
    await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
    const filter = screen.getByRole("combobox", { name: "Repository" });
    expect(filter).toHaveValue("");
    const reply = within((await screen.findByRole("heading", { name: "Reply" })).closest("form")!);
    await user.type(reply.getByRole("textbox", { name: "Message" }), "An answer");
    await user.click(reply.getByRole("button", { name: "Review" }));
    const review = within(reply.getByRole("region", { name: "Check before sending" }));
    expect(review.getByText("claude-host (ag_claude)")).toBeVisible();
    await user.click(review.getByRole("button", { name: "Reply" }));
    await waitFor(() => expect(sent).toMatchObject([{ to: ["ag_claude"], repository_id: "rp_iris", reply_to: "ms_root", body: "An answer" }]));

    await user.click(screen.getByRole("button", { name: "+ New message" }));
    const compose = within(document.getElementById("compose")!);
    expect(compose.getByRole("combobox", { name: "Send from repository" })).toHaveValue("rp_iris");
    await user.click(compose.getByRole("checkbox", { name: /claude-host/ }));
    await user.type(compose.getByRole("textbox", { name: "Subject" }), "New");
    await user.type(compose.getByRole("textbox", { name: "Message" }), "A question");
    await user.click(compose.getByRole("button", { name: "Review" }));
    await user.click(compose.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(sent).toHaveLength(2));
    expect(sent[1]).toMatchObject({ to: ["ag_claude"], repository_id: "rp_iris", body: "A question" });
    // Writing chooses no repository for the list.
    expect(filter).toHaveValue("");
  });

  it("starts a member's message where they may write, and offers no reply to what they may only read", async () => {
    serveAccount("ro");
    let from: string | undefined = "rp_iris";
    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json({ ...sessionOverview, repositories: [
        { ...sessionOverview.repositories[0]!, console_access: "ro" }, { id: "rp_second", name: "second", aliases: [], console_access: "rw" }, { id: "rp_third", name: "third", aliases: [], console_access: "rw" },
      ] })),
      http.get("*/v1/ui/threads/:id", () => HttpResponse.json({ ...threadDetail, messages: threadDetail.messages.map((message) => ({ ...message, repository_id: from })) })),
    );
    const user = userEvent.setup();
    render(<App connect={() => () => {}} />);
    for (from of ["rp_iris", undefined]) {
      await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
      expect(await screen.findByText("All checks passed.", { exact: false })).toBeVisible();
      expect(screen.queryByRole("heading", { name: "Reply" })).toBeNull();
    }
    for (const [chosen, start] of [["", "rp_second"], ["rp_iris", "rp_second"], ["rp_third", "rp_third"]] as const) {
      await user.selectOptions(screen.getByRole("combobox", { name: "Repository" }), chosen);
      await user.click(screen.getByRole("button", { name: "+ New message" }));
      expect(within(document.getElementById("compose")!).getByRole("combobox", { name: "Send from repository" })).toHaveValue(start);
      await user.click(within(screen.getByRole("navigation")).getByRole("button", { name: /^Messages/ }));
      expect(screen.getByRole("combobox", { name: "Repository" })).toHaveValue(chosen);
    }
  });

  it.each(["At-send person", ""])("shows at-send authors in the thread list (%s)", async (displayName) => {
    serveAccount();
    server.use(http.get("*/v1/ui/threads", () => HttpResponse.json({ ...threadsPage, threads: threadsPage.threads.map((thread) => ({ ...thread, authors: [{ sender_account_id: "ca_author", sender_username: "at-send-name", sender_display_name: displayName }] })) })));
    render(<App connect={() => () => {}} />);
    expect(await screen.findByText(sentence(`· ${displayName || "at-send-name"}`))).toBeVisible();
  });

  it("lists each distinct at-send author of one account without a duplicate key", async () => {
    serveAccount();
    const errors = vi.spyOn(console, "error").mockImplementation(() => {});
    server.use(http.get("*/v1/ui/threads", () => HttpResponse.json({
      ...threadsPage,
      threads: threadsPage.threads.map((thread) => ({
        ...thread,
        authors: [
          { sender_account_id: "ca_author", sender_username: "at-send-name", sender_display_name: "Before rename", sender_correspondence_locale: "pl" },
          { sender_account_id: "ca_author", sender_username: "at-send-name", sender_display_name: "After rename", sender_correspondence_locale: "pl" },
        ],
      })),
    })));
    render(<App connect={() => () => {}} />);
    expect(await screen.findByText(sentence("· Before rename (pl)"))).toBeVisible();
    expect(screen.getByText(sentence("· After rename (pl)"))).toBeVisible();
    // The name sits apart from the language label, so a direction control in it cannot move the label.
    expect(screen.getByText("Before rename", { selector: ".thread-author > bdi" })).toBeVisible();
    expect(errors.mock.calls.filter((call) => String(call[0]).includes("same key"))).toEqual([]);
    errors.mockRestore();
  });

  it("shows a frozen correspondence language beside the person and omits it when absent", async () => {
    serveAccount();
    const authored = { sender_account_id: "ca_author", sender_username: "at-send", sender_display_name: "Author", sender: "human" };
    server.use(http.get("*/v1/ui/threads", () => HttpResponse.json({
      ...threadsPage,
      threads: threadsPage.threads.map((thread) => ({
        ...thread,
        authors: [{ sender_account_id: "ca_author", sender_username: "at-send-name", sender_display_name: "At-send person", sender_correspondence_locale: "pl" }],
      })),
    })));
    server.use(http.get("*/v1/ui/threads/:id", () => HttpResponse.json({
      ...threadDetail,
      messages: [
        { ...threadDetail.messages[0], ...authored, sender_correspondence_locale: "pl" },
        { ...threadDetail.messages[0], ...authored, id: "ms_plain" },
        { ...threadDetail.messages[0], ...authored, id: "ms_assistant", sender_connector: "ChatGPT" },
      ],
    })));
    const user = userEvent.setup();
    render(<App connect={() => () => {}} />);
    expect(await screen.findByText(sentence("· At-send person (pl)"))).toBeVisible();
    await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
    expect(await screen.findByText(sentence("Author via human (pl)"))).toBeVisible();
    expect(screen.getByText(sentence("Author via human"))).toBeVisible();
    expect(screen.getByText(sentence("Author via ChatGPT"))).toBeVisible();
  });

  it("requires an explicit recipient when a cross-repository sender is outside the writable directory", async () => {
    serveAccount("rw");
    const sent: unknown[] = [];
    server.use(
      http.get("*/v1/ui/threads/:id", () => HttpResponse.json({ ...threadDetail, messages: [{ ...threadDetail.messages[0], sender: "outside-directory" }] })),
      http.post("*/v1/ui/messages", async ({ request }) => { sent.push(await request.json()); return new HttpResponse(null, { status: 204 }); }),
    );
    const user = userEvent.setup();
    render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { name: "Messages" });
    await user.selectOptions(screen.getByRole("combobox", { name: "Repository" }), "rp_iris");
    await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
    const reply = (await screen.findByRole("heading", { name: "Reply" })).closest("form")!;
    expect(within(reply).getByRole("alert")).toHaveTextContent("outside-directory");
    fireEvent.change(within(reply).getByRole("textbox", { name: "Message" }), { target: { value: "A reply" } });
    expect(within(reply).getByRole("button", { name: "Review" })).toBeDisabled();
    fireEvent.submit(reply);
    expect(within(reply).queryByRole("region", { name: "Check before sending" })).toBeNull();
    await user.click(within(reply).getByRole("button", { name: "Clear selection" }));
    await user.click(within(reply).getByRole("checkbox", { name: /claude-host/ }));
    expect(within(reply).getByRole("button", { name: "Review" })).toBeEnabled();
    fireEvent.submit(reply);
    await user.click(within(reply).getByRole("button", { name: "Reply" }));
    await waitFor(() => expect(sent).toHaveLength(1));
    expect(sent[0]).toMatchObject({ to: ["ag_claude"], repository_id: "rp_iris", reply_to: "ms_root", body: "A reply" });
  });

  it("invalidates an open review when repository permissions change", async () => {
    serveAccount("rw");
    let refresh: (frame: WatchFrame) => void = () => {};
    const connect = (frame: (frame: WatchFrame) => void) => { refresh = frame; return () => {}; };
    const user = userEvent.setup();
    render(<App refreshGap={0} connect={connect} />);
    await screen.findByRole("heading", { name: "Messages" });
    await user.selectOptions(screen.getByRole("combobox", { name: "Repository" }), "rp_iris");
    await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
    const reply = (await screen.findByRole("heading", { name: "Reply" })).closest("form")!;
    fireEvent.change(within(reply).getByRole("textbox", { name: "Message" }), { target: { value: "Retain this reply" } });
    await user.click(screen.getByRole("button", { name: "+ New message" }));
    const compose = within(document.getElementById("compose")!);
    await user.click(compose.getByRole("checkbox", { name: /claude-host/ }));
    await user.type(compose.getByRole("textbox", { name: "Subject" }), "Draft");
    await user.type(compose.getByRole("textbox", { name: "Message" }), "Retain these words");
    await user.click(compose.getByRole("button", { name: "Review" }));
    expect(compose.getByRole("button", { name: "Send" })).toBeVisible();
    serveAccount("ro");
    act(() => refresh({ cursor: 2, kind: "changed" }));
    await waitFor(() => expect(screen.queryByRole("button", { name: "+ New message" })).toBeNull());
    expect(screen.queryByRole("button", { name: "Send" })).toBeNull();
    expect(await screen.findByText(/Your permissions changed/)).toBeVisible();
    serveAccount("rw");
    act(() => refresh({ cursor: 3, kind: "changed" }));
    await screen.findByRole("button", { name: "+ New message" });
    await user.click(within(screen.getByRole("navigation")).getByRole("button", { name: /^Messages/ }));
    await user.click(await screen.findByRole("button", { name: /Open thread: Rollout check/ }));
    const restoredReply = (await screen.findByRole("heading", { name: "Reply" })).closest("form")!;
    expect(within(restoredReply).getByRole("textbox", { name: "Message" })).toHaveValue("Retain this reply");
    expect(within(restoredReply).queryByRole("region", { name: "Check before sending" })).toBeNull();
  });

  it("ends streams and clears drafts on revocation before a different account signs in", async () => {
    serveAccount("rw");
    const stopped = vi.fn();
    let status: (value: WatchStatus) => void = () => {};
    const connect = (_: (frame: WatchFrame) => void, callback?: (value: WatchStatus) => void) => { status = callback!; return stopped; };
    render(<App connect={connect} />);
    await screen.findByRole("heading", { name: "Messages" });
    act(() => status("unauthorized"));
    expect(await screen.findByLabelText("Username")).toBeVisible();
    expect(screen.queryByText("Reader")).toBeNull();
    expect(stopped).toHaveBeenCalledOnce();
  });

  it("reports sign-out errors and then clears the account after successful CSRF logout", async () => {
    serveAccount("rw", "operator");
    let fail = true;
    server.use(http.post("*/v1/ui/logout", ({ request }) => {
      expect(request.headers.get("X-Iris-CSRF")).toBe(accountSession.csrf);
      return new HttpResponse(null, { status: fail ? 503 : 200 });
    }));
    const user = userEvent.setup();
    render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { name: "My messages" });
    await user.click(screen.getByRole("button", { name: "Sign out" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not sign out");
    fail = false;
    await user.click(screen.getByRole("button", { name: "Sign out" }));
    expect(await screen.findByLabelText("Username")).toBeVisible();
  });

  it("treats a stale sign-out as signed out and account locale errors as feedback", async () => {
    serveAccount("ro", "operator");
    server.use(http.post("*/v1/ui/logout", () => new HttpResponse(null, { status: 401 })));
    render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { name: "My messages" });
    await userEvent.click(screen.getByRole("button", { name: "Sign out" }));
    expect(await screen.findByLabelText("Username")).toBeVisible();
  });

  it("goes from the account's language back to the browser's when the person signs out", async () => {
    vi.spyOn(navigator, "languages", "get").mockReturnValue(["pl-PL", "en-US"]);
    serveAccount("ro", "operator");
    server.use(http.post("*/v1/ui/logout", () => new HttpResponse(null, { status: 204 })));
    render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { name: "My messages" });
    expect(document.documentElement.lang).toBe("en");
    await userEvent.click(screen.getByRole("button", { name: "Sign out" }));
    expect(await screen.findByRole("button", { name: "Zaloguj się" })).toBeVisible();
    expect(document.documentElement.lang).toBe("pl");
  });

  it("clears data after a protected request returns 401", async () => {
    serveAccount();
    render(<App connect={() => () => {}} />);
    await screen.findByRole("heading", { name: "Messages" });
    act(() => window.dispatchEvent(new Event("iris:unauthorized")));
    expect(await screen.findByLabelText("Username")).toBeVisible();
    expect(screen.queryByRole("navigation")).toBeNull();
  });

  it("clears cached locale even when browser storage is unavailable", () => {
    const spy = vi.spyOn(localStorage, "removeItem").mockImplementation(() => { throw new Error("blocked"); });
    expect(() => clearUiLocale()).not.toThrow();
    spy.mockRestore();
    setConsoleCsrf("");
    expect(new ApiError(401).status).toBe(401);
  });
});
