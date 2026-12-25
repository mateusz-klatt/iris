import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "./App";
import type { Overview, WatchFrame } from "./api";
import * as sounds from "./notificationSound";
import { soundPreferenceKey } from "./notificationSound";
import { operatorSession, server, sessionOverview } from "./test/server";
import { toneGlobalGapMs } from "./toneThrottle";

type Mark = "unread" | "read" | undefined;
interface Mail { id: string; sender: string; shared: Mark; toYou: Mark; mailboxes: number }

/**
 * A hub that counts visible mail (ADR 048). It works out each answer from its messages, so the
 * fields always fit together as they do in one transaction of the real one.
 */
class CountingHub {
  mail: Mail[] = [];
  count = 0;
  /** Shown as the number of claims, so that a test can wait until the page shows this answer. */
  answers = 0;
  repositories = sessionOverview.repositories;

  /** Stores a message. The newest is first, as in the overview. */
  store(id: string, sender: string, { shared, toYou, mailboxes = 1 }: { shared?: Mark; toYou?: Mark; mailboxes?: number } = {}) {
    this.mail.unshift({ id, sender, shared, toYou, mailboxes });
  }

  /** A message that arrives while the account can see it. */
  arrive(...message: Parameters<CountingHub["store"]>) {
    this.store(...message);
    this.count++;
  }

  arriveMany(number: number, prefix: string) {
    for (let index = 0; index < number; index++) this.arrive(`${prefix}_${index}`, "codex-peer");
  }

  /** Somebody reads the messages in another tab, or on another computer. */
  read(kind: "shared" | "toYou", ...ids: string[]) {
    for (const mail of this.mail) if (ids.includes(mail.id)) mail[kind] = "read";
  }

  overview(): Overview {
    const shared = this.mail.filter((mail) => mail.shared === "unread");
    const toYou = this.mail.filter((mail) => mail.toYou === "unread");
    const newest = toYou[0];
    return {
      ...sessionOverview,
      repositories: this.repositories,
      claims: Array.from({ length: this.answers }, (_, fence) => ({ ...sessionOverview.claims[0]!, fence })),
      human_unread: shared.reduce((sum, mail) => sum + mail.mailboxes, 0),
      newest_mail: shared[0] && { id: shared[0].id, thread_id: "ms_root", sender: shared[0].sender },
      unread_to_you: toYou.length,
      newest_to_you: newest && {
        id: newest.id, thread_id: "ms_root", repository_id: "rp_iris",
        sender_account_id: `ca_${newest.sender}`, sender_username: newest.sender, sender_display_name: "",
      },
      visible_mail: this.count,
      recent_mail: this.mail.slice(0, 32).map(({ id, sender, toYou: mark }) => ({
        id, thread_id: "ms_root", sender,
        ...(mark === undefined ? {} : { to_you: { read_at: mark === "read" ? "2026-12-23T10:00:00Z" : null } }),
      })),
    };
  }
}

let hub: CountingHub;
let onFrame: (frame: WatchFrame) => void;

beforeEach(() => {
  delete document.body.dataset.humanUnread;
  hub = new CountingHub();
  server.use(
    http.get("*/v1/ui/overview", () => HttpResponse.json(hub.overview())),
    http.get("*/v1/ui/people", () => HttpResponse.json({ people: [] })),
  );
});

afterEach(() => {
  vi.restoreAllMocks();
  window.localStorage.removeItem(soundPreferenceKey);
});

/** Waits until the page has shown the hub's present answer and worked out its alerts. */
async function settled() {
  await within(screen.getByRole("navigation")).findByRole("button", { name: `Claims${hub.answers}` });
  await act(async () => { await Promise.resolve(); });
}

async function open() {
  render(<App connect={(frame) => { onFrame = frame; return () => {}; }} refreshGap={0} />);
  await screen.findByRole("button", { name: /Rollout check/ });
  await settled();
}

async function refresh(kind = "person_mail") {
  hub.answers++;
  act(() => onFrame({ cursor: hub.answers, kind }));
  await settled();
}

function listen(mode = "mine") {
  window.localStorage.setItem(soundPreferenceKey, mode);
  return vi.spyOn(sounds, "playNotificationTone").mockImplementation(() => {});
}

function signInAsMember() {
  server.use(http.get("*/v1/ui/session", () => HttpResponse.json({ ...operatorSession, account: { ...operatorSession.account, role: "member" } })));
}

// A changed permission has a status line of its own.
/** Moves the clock past every gap between two tones. A further tone then plays at once, so a test can hear it. */
function passToneGaps() {
  vi.spyOn(Date, "now").mockReturnValue(Date.now() + 60_000);
}

const alert = () => document.querySelector('[role="status"][aria-live="polite"]')?.textContent ?? null;

describe("an alert names a message that is new and still unread", () => {
  it.each([0, 32])("does not name an older sender when another tab read the new mail first, with %i messages in between", async (between) => {
    const play = listen();
    hub.store("ms_older", "olga", { toYou: "unread" });
    hub.store("ms_old", "otto", { toYou: "unread" });
    for (let index = 0; index < between; index++) hub.store(`ms_before_${index}`, "codex-peer");
    await open();
    hub.arrive("ms_new", "anna", { toYou: "unread" });
    // The other tab read the newest mail that this page knew too, so an even older one is the newest now.
    hub.read("toYou", "ms_new", "ms_old");
    await refresh("mail_to_you");
    expect(screen.getByRole("button", { name: "Mail to you1" })).toBeVisible();
    expect(alert()).toBeNull();
    expect(play).not.toHaveBeenCalled();
  });

  it("names the newest one still unread when several arrive and another tab read the last", async () => {
    const play = listen();
    hub.store("ms_old", "otto", { toYou: "unread" });
    await open();
    hub.arrive("ms_first", "anna", { toYou: "unread" });
    hub.arrive("ms_second", "bob", { toYou: "unread" });
    hub.read("toYou", "ms_second");
    await refresh("mail_to_you");
    expect(alert()).toBe("To you: anna wroteOpen the conversation");
    expect(play.mock.calls).toEqual([["chime"]]);
  });

  it("alerts for shared mail although as much old mail was read meanwhile", async () => {
    const play = listen();
    hub.store("ms_old", "otto", { shared: "unread" });
    await open();
    hub.arrive("ms_new", "claude-host", { shared: "unread" });
    hub.read("shared", "ms_old");
    await refresh();
    expect(alert()).toBe("claude-host wroteOpen the conversation");
    expect(play).toHaveBeenCalledTimes(1);
  });

  it("announces no old mail that a new grant reveals, and only the new one beside it", async () => {
    const play = listen();
    signInAsMember();
    hub.store("ms_known", "codex-peer");
    await open();
    hub.mail.push({ id: "ms_revealed_1", sender: "otto", shared: "unread", toYou: undefined, mailboxes: 1 });
    hub.mail.push({ id: "ms_revealed_2", sender: "olga", shared: "unread", toYou: undefined, mailboxes: 1 });
    await refresh();
    expect(document.body.dataset.humanUnread).toBe("2");
    expect(alert()).toBeNull();
    expect(play).not.toHaveBeenCalled();

    hub.mail.push({ id: "ms_revealed_3", sender: "otto", shared: "unread", toYou: undefined, mailboxes: 1 });
    hub.arrive("ms_new", "claude-host", { shared: "unread" });
    await refresh();
    expect(alert()).toBe("claude-host wroteOpen the conversation");
    expect(play).toHaveBeenCalledTimes(1);
  });

  it("alerts for mail to the reader that arrived while no frame could say so", async () => {
    listen();
    await open();
    hub.arrive("ms_new", "anna", { toYou: "unread" });
    await refresh("changed");
    expect(alert()).toBe("To you: anna wroteOpen the conversation");
  });

  it("alerts once for a message to the reader and to two shared mailboxes", async () => {
    const play = listen();
    await open();
    hub.arrive("ms_new", "anna", { shared: "unread", toYou: "unread", mailboxes: 2 });
    await refresh();
    expect(document.body.dataset.humanUnread).toBe("2");
    expect(alert()).toBe("To you: anna wroteOpen the conversation");
    await act(() => new Promise((resolve) => setTimeout(resolve, toneGlobalGapMs + 100)));
    expect(play).toHaveBeenCalledTimes(1);
  });
});

describe("an alert whose message was read", () => {
  it.each([
    { kind: "shared", both: "codex-peer wrote, 2 new", other: "claude-host wrote", left: "My messages1" },
    { kind: "toYou", both: "To you: codex-peer wrote", other: "To you: claude-host wrote", left: "Mail to you1" },
  ] as const)("passes on to the other new message without a sound, and goes with the last one ($kind)", async ({ kind, both, other, left }) => {
    const play = listen();
    hub.store("ms_old", "otto", { [kind]: "unread" });
    await open();
    hub.arrive("ms_first", "claude-host", { [kind]: "unread" });
    hub.arrive("ms_second", "codex-peer", { [kind]: "unread" });
    await refresh();
    expect(alert()).toBe(`${both}Open the conversation`);
    expect(play).toHaveBeenCalledTimes(1);

    passToneGaps();
    hub.read(kind, "ms_second");
    await refresh("changed");
    expect(alert()).toBe(`${other}Open the conversation`);
    hub.read(kind, "ms_first");
    await refresh("changed");
    expect(screen.getByRole("button", { name: left })).toBeVisible();
    expect(alert()).toBeNull();
    expect(play).toHaveBeenCalledTimes(1);
  });

  it("goes when the reader opens the conversation", async () => {
    server.use(
      http.post("*/v1/ui/threads/:id/read-to-you", () => {
        hub.read("toYou", "ms_root");
        return HttpResponse.json({ read: 1 });
      }),
      http.get("*/v1/ui/threads/ms_root", () => HttpResponse.json({
        id: "ms_root", high_water_message_id: "ms_root",
        messages: [{ id: "ms_root", sender: "human", repository_id: "rp_iris", recipients: [], to_you: { read_at: null }, subject: "Lunch", body: "At noon?", created_at: "2026-12-23T10:00:00Z" }],
      })),
    );
    await open();
    hub.arrive("ms_root", "anna", { toYou: "unread" });
    await refresh("mail_to_you");
    await userEvent.setup().click(within(screen.getByRole("status")).getByRole("button", { name: "Open the conversation" }));
    expect(await screen.findByRole("heading", { name: "Lunch" })).toBeVisible();
    await waitFor(() => expect(alert()).toBeNull());
  });

  describe("for shared mail that a member opens", () => {
    beforeEach(() => {
      signInAsMember();
      server.use(http.get("*/v1/ui/threads/ms_root", () => HttpResponse.json({
        id: "ms_root", high_water_message_id: "ms_root",
        messages: [{ id: "ms_root", sender: "codex-peer", repository_id: "rp_iris", recipients: [{ name: "human", state: "pending" }], subject: "Lunch", body: "At noon?", created_at: "2026-12-23T10:00:00Z" }],
      })));
    });
    const openConversation = async () => {
      await userEvent.setup().click(within(screen.getByRole("status")).getByRole("button", { name: "Open the conversation" }));
      expect(await screen.findByRole("heading", { name: "Lunch" })).toBeVisible();
    };

    it("goes and stays away, although the mail is still unread on the hub", async () => {
      await open();
      hub.store("ms_older", "olga", { shared: "unread" });
      hub.arrive("ms_root", "codex-peer", { shared: "unread" });
      await refresh();
      expect(alert()).toContain("codex-peer");
      await openConversation();
      await waitFor(() => expect(alert()).toBeNull());
      await refresh("changed");
      expect(document.body.dataset.humanUnread).toBe("2");
      expect(alert()).toBeNull();
      hub.arrive("ms_next", "anna", { shared: "unread" });
      await refresh();
      expect(alert()).toContain("anna");
    });

    it("leaves the alert for mail to the reader", async () => {
      await open();
      hub.arrive("ms_named", "anna", { toYou: "unread" });
      hub.arrive("ms_root", "codex-peer", { shared: "unread" });
      await refresh();
      const buttons = within(screen.getByRole("status")).getAllByRole("button", { name: "Open the conversation" });
      await userEvent.setup().click(buttons[1]!);
      expect(await screen.findByRole("heading", { name: "Lunch" })).toBeVisible();
      await waitFor(() => expect(alert()).toBe("To you: anna wroteOpen the conversation"));
    });

    it("stays when it counts more messages than the conversation shows", async () => {
      await open();
      hub.arrive("ms_other", "anna", { shared: "unread" });
      hub.arrive("ms_root", "codex-peer", { shared: "unread" });
      await refresh();
      const before = alert();
      await openConversation();
      await refresh("changed");
      expect(alert()).toBe(before);
    });

    it("stays when they open another message", async () => {
      await open();
      hub.arrive("ms_other", "anna", { shared: "unread" });
      await refresh();
      await openConversation();
      expect(alert()).toContain("anna");
      await refresh("changed");
      expect(alert()).toContain("anna");
    });
  });

  it("does not come back as shared mail once the reader has read it as their own", async () => {
    signInAsMember();
    await open();
    hub.arrive("ms_new", "anna", { shared: "unread", toYou: "unread" });
    await refresh();
    expect(alert()).toBe("To you: anna wroteOpen the conversation");
    // A member's read leaves the shared mailbox as it is.
    hub.read("toYou", "ms_new");
    await refresh("changed");
    expect(document.body.dataset.humanUnread).toBe("1");
    expect(alert()).toBeNull();
  });

  it("does not come for the shared copy of mail that the reader has read elsewhere as their own", async () => {
    const play = listen();
    signInAsMember();
    await open();
    hub.arrive("ms_new", "anna", { shared: "unread", toYou: "read" });
    await refresh();
    expect(document.body.dataset.humanUnread).toBe("1");
    expect(alert()).toBeNull();
    expect(play).not.toHaveBeenCalled();

    // The overview names only the newest shared message, so nobody can say whose the other one is.
    hub.arrive("ms_other", "claude-host", { shared: "unread" });
    hub.arrive("ms_newer", "anna", { shared: "unread", toYou: "read" });
    await refresh();
    expect(document.body.dataset.humanUnread).toBe("3");
    expect(alert()).toBe("New mail arrived");
    expect(play.mock.calls).toEqual([["chime"]]);
  });

  it("does not come when such mail went to two shared mailboxes", async () => {
    const play = listen();
    signInAsMember();
    await open();
    hub.arrive("ms_new", "anna", { shared: "unread", toYou: "read", mailboxes: 2 });
    await refresh();
    expect(document.body.dataset.humanUnread).toBe("2");
    expect(alert()).toBeNull();
    expect(play).not.toHaveBeenCalled();
  });

  it("comes for other new mail behind such a message, also when older mail was read meanwhile", async () => {
    const play = listen();
    hub.store("ms_old", "otto", { shared: "unread" });
    await open();
    hub.arrive("ms_other", "claude-host", { shared: "unread" });
    hub.arrive("ms_newer", "anna", { shared: "unread", toYou: "read" });
    hub.read("shared", "ms_old");
    await refresh();
    // The number rose by one, as if only the newer message had come.
    expect(document.body.dataset.humanUnread).toBe("2");
    expect(alert()).toBe("New mail arrived");
    expect(play.mock.calls).toEqual([["chime"]]);
  });

  it("goes when the only unread shared mail left is mail that the reader has read as their own", async () => {
    signInAsMember();
    await open();
    hub.arrive("ms_other", "claude-host", { shared: "unread" });
    await refresh();
    hub.arrive("ms_new", "anna", { shared: "unread", toYou: "read" });
    await refresh();
    expect(alert()).toBe("claude-host wroteOpen the conversation");
    // An operator reads the other one. A member can't, and the newest shared message stays unread.
    hub.read("shared", "ms_other");
    await refresh("changed");
    expect(document.body.dataset.humanUnread).toBe("1");
    expect(alert()).toBeNull();
  });

  it("goes in the same way when it named that message", async () => {
    signInAsMember();
    await open();
    hub.arrive("ms_other", "claude-host", { shared: "unread" });
    hub.arrive("ms_new", "anna", { shared: "unread", toYou: "unread" });
    await refresh();
    expect(alert()).toBe("To you: anna wroteOpen the conversationanna wrote, 2 newOpen the conversation");
    hub.read("toYou", "ms_new");
    hub.read("shared", "ms_other");
    await refresh("changed");
    expect(document.body.dataset.humanUnread).toBe("1");
    expect(alert()).toBeNull();
  });

  it("stays when the shared copy of mail comes that the reader has read elsewhere", async () => {
    const play = listen();
    signInAsMember();
    await open();
    hub.arrive("ms_new", "claude-host", { shared: "unread" });
    await refresh();
    passToneGaps();
    hub.arrive("ms_seen", "anna", { shared: "unread", toYou: "read" });
    await refresh();
    expect(document.body.dataset.humanUnread).toBe("2");
    expect(alert()).toBe("claude-host wroteOpen the conversation");
    // A grant that raises the number brings nothing new either.
    for (const id of ["ms_revealed_1", "ms_revealed_2"]) hub.mail.push({ id, sender: "otto", shared: "unread", toYou: undefined, mailboxes: 1 });
    await refresh("changed");
    expect(document.body.dataset.humanUnread).toBe("4");
    expect(alert()).toBe("claude-host wroteOpen the conversation");
    // Mail between agents leaves the seen message the newest shared one, which isn't new any more.
    hub.arriveMany(2, "ms_others");
    await refresh("changed");
    expect(alert()).toBe("claude-host wroteOpen the conversation");
    expect(play).toHaveBeenCalledTimes(1);
  });

  it("stays through an answer that comes late, and is not repeated after it", async () => {
    const play = listen();
    hub.store("ms_old", "otto", { shared: "unread" });
    await open();
    const late = { ...hub.overview() };
    hub.arrive("ms_first", "codex-peer", { shared: "unread" });
    hub.arrive("ms_new", "claude-host", { shared: "unread" });
    await refresh();
    expect(alert()).toBe("claude-host wrote, 2 newOpen the conversation");

    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({ ...late, claims: hub.overview().claims }), { once: true }));
    await refresh();
    expect(document.body.dataset.humanUnread).toBe("1");
    expect(alert()).toBe("claude-host wrote, 2 newOpen the conversation");
    passToneGaps();
    await refresh();
    expect(document.body.dataset.humanUnread).toBe("3");
    expect(alert()).toBe("claude-host wrote, 2 newOpen the conversation");
    // The late answer listed neither of them, but the page still knows the other one.
    hub.read("shared", "ms_new");
    await refresh("changed");
    expect(alert()).toBe("codex-peer wroteOpen the conversation");
    expect(play).toHaveBeenCalledTimes(1);
  });

  it("stays through two consecutive answers from an older state without repeating the alert or tone, while still announcing new mail", async () => {
    const play = listen();
    hub.store("ms_old", "otto", { shared: "unread" });
    await open();
    const older = { ...hub.overview() };
    hub.arrive("ms_first", "codex-peer", { shared: "unread" });
    hub.arrive("ms_new", "claude-host", { shared: "unread" });
    await refresh();
    expect(alert()).toBe("claude-host wrote, 2 newOpen the conversation");
    expect(play).toHaveBeenCalledTimes(1);

    // Two answers in a row from the older state keep the alert and prior knowledge (#864, point 23).
    server.use(
      http.get("*/v1/ui/overview", () => HttpResponse.json({ ...older, claims: hub.overview().claims }), { once: true }),
      http.get("*/v1/ui/overview", () => HttpResponse.json({ ...older, claims: hub.overview().claims }), { once: true }),
    );
    await refresh();
    expect(alert()).toBe("claude-host wrote, 2 newOpen the conversation");
    await refresh();
    expect(alert()).toBe("claude-host wrote, 2 newOpen the conversation");

    // Returning to the current state does not repeat the alert or play a second tone.
    passToneGaps();
    await refresh();
    expect(alert()).toBe("claude-host wrote, 2 newOpen the conversation");
    expect(play).toHaveBeenCalledTimes(1);

    // Even if a genuine new message arrives while visible_mail is below the previous high (e.g.
    // after restore or forget), it is still announced immediately.
    const dipped = new CountingHub();
    dipped.store("ms_old", "otto", { shared: "unread" });
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({ ...dipped.overview(), claims: hub.overview().claims }), { once: true }));
    await refresh();
    dipped.arrive("ms_after_dip", "anna", { shared: "unread" });
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({ ...dipped.overview(), claims: hub.overview().claims }), { once: true }));
    await refresh();
    expect(alert()).toBe("anna wroteOpen the conversation");
    expect(play).toHaveBeenCalledTimes(2);
  });
});

describe("more new messages than an overview lists", () => {
  it("names the newest unread one while the unread number shows that it is new", async () => {
    const play = listen();
    hub.store("ms_old", "otto", { shared: "unread", toYou: "unread" });
    await open();
    for (let index = 0; index < 34; index++) hub.arrive(`ms_shared_${index}`, "codex-peer", { shared: "unread" });
    hub.arrive("ms_shared_last", "claude-host", { shared: "unread" });
    hub.arrive("ms_own", "anna", { toYou: "unread" });
    hub.arriveMany(40, "ms_others");
    await refresh("changed");
    expect(alert()).toBe("To you: anna wroteOpen the conversationclaude-host wrote, 35 newOpen the conversation");
    await waitFor(() => expect(play).toHaveBeenCalledTimes(2));
  });

  it("names it too when as much old mail was read meanwhile as new mail came", async () => {
    hub.store("ms_old", "otto", { shared: "unread" });
    await open();
    hub.arrive("ms_new", "claude-host", { shared: "unread" });
    hub.arriveMany(40, "ms_others");
    hub.read("shared", "ms_old");
    await refresh("changed");
    expect(document.body.dataset.humanUnread).toBe("1");
    expect(alert()).toBe("claude-host wroteOpen the conversation");
  });

  it("names nobody where the message can be old, and offers no conversation", async () => {
    const play = listen();
    for (const kind of ["shared", "toYou"] as const) {
      for (const age of [1, 2, 3]) hub.store(`ms_${kind}_${age}`, "otto", { [kind]: "unread" });
    }
    // So the page has not seen which old mail is unread, only the newest of it.
    for (let index = 0; index < 32; index++) hub.store(`ms_before_${index}`, "codex-peer");
    await open();
    hub.arriveMany(40, "ms_others");
    hub.read("shared", "ms_shared_3");
    hub.read("toYou", "ms_toYou_3");
    await refresh("changed");
    expect(alert()).toBe("To you: New mail arrivedNew mail arrived");
    await waitFor(() => expect(play.mock.calls).toEqual([["chime"]]));

    // It says nothing more about the same mail, and names the next that is new.
    passToneGaps();
    await refresh("changed");
    expect(alert()).toBe("To you: New mail arrivedNew mail arrived");
    expect(play).toHaveBeenCalledTimes(1);
    hub.arrive("ms_new", "claude-host", { shared: "unread" });
    await refresh();
    expect(alert()).toBe("To you: New mail arrivedclaude-host wroteOpen the conversation");
  });

  it("announces nothing while the newest unread message is the one that the page knew", async () => {
    hub.store("ms_old", "otto", { shared: "unread", toYou: "unread" });
    for (let index = 0; index < 32; index++) hub.store(`ms_before_${index}`, "codex-peer");
    await open();
    hub.arriveMany(40, "ms_others");
    await refresh("changed");
    expect(alert()).toBeNull();
  });

  it("names nobody to a member who has just got another repository", async () => {
    signInAsMember();
    await open();
    hub.repositories = [...hub.repositories, { id: "rp_granted", name: "granted", aliases: [], console_access: "ro" }];
    hub.store("ms_revealed", "otto", { shared: "unread" });
    hub.arriveMany(40, "ms_others");
    await refresh("changed");
    expect(alert()).toBe("New mail arrived");
  });

  it("still names the sender to an operator when a repository is added", async () => {
    await open();
    hub.repositories = [...hub.repositories, { id: "rp_added", name: "added", aliases: [], console_access: "rw" }];
    hub.arrive("ms_new", "claude-host", { shared: "unread" });
    hub.arriveMany(40, "ms_others");
    await refresh("changed");
    expect(alert()).toBe("claude-host wroteOpen the conversation");
  });
});

describe("a hub that does not count visible mail", () => {
  it("alerts as before, and a frame from before a rollback announces nothing then", async () => {
    hub.store("ms_old", "otto", { toYou: "unread" });
    await open();
    hub.arrive("ms_new", "anna", { toYou: "unread" });
    hub.read("toYou", "ms_new");
    await refresh("mail_to_you");
    expect(alert()).toBeNull();

    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({ ...hub.overview(), visible_mail: undefined })));
    await refresh("changed");
    expect(alert()).toBeNull();
    hub.arrive("ms_shared", "claude-host", { shared: "unread" });
    await refresh("changed");
    expect(alert()).toBe("claude-host wroteOpen the conversation");
    // The alert stays after its message was read, because this hub's answer is not compared with the last.
    hub.read("shared", "ms_shared");
    await refresh("changed");
    expect(alert()).toBe("claude-host wroteOpen the conversation");
  });
});
