import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent, { type UserEvent } from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import * as accountApi from "./accountApi";
import { getSession, type AccountSession, type IssuedHostCode, type OwnHost, type OwnHostEnrollment } from "./accountApi";
import Computers, { codeCheckInterval, failedChecksLimit } from "./Computers";
import { formatWhen, loadLocale } from "./i18n";
import { operatorSession, server } from "./test/server";

const password = "correct horse battery staple";
const code = "synthetic-enrollment-code";
const expires = Date.UTC(2026, 11, 24, 12, 5);
const laptop: OwnHost = { name: "ht_laptop0123456", label: "Work laptop", host_id: "h_laptop01", created_ms: Date.UTC(2026, 11, 20, 9, 30), last_used_ms: Date.UTC(2026, 11, 23, 18, 0) };
const desktop: OwnHost = { ...laptop, name: "ht_desktop987654", label: "Desktop", host_id: "h_desktop9", last_used_ms: null };
const kitchen: OwnHostEnrollment = { enrollment_id: "he_kitchen01234", host_id: "h_kitchen1", label: "Kitchen laptop", expires_ms: expires };
const connected: OwnHost = { ...desktop, name: "ht_kitchen56789", label: kitchen.label, host_id: kitchen.host_id };
const when = (ms: number) => formatWhen(new Date(ms).toISOString(), "en");

let open: AccountSession;
let closed: AccountSession;

beforeEach(async () => {
  await loadLocale("en");
  closed = { ...await getSession(), host_self_register: false };
  open = { ...closed, host_self_register: true };
});

afterEach(() => { vi.restoreAllMocks(); });

/** Lists, makes and removes as the hub does. Records what each request asked for. */
function hub(hosts: OwnHost[] = [], enrollments: OwnHostEnrollment[] = [], extra: Partial<IssuedHostCode> = {}) {
  const state = { hosts, enrollments, lists: 0, asked: [] as { path: string; body: Record<string, string>; csrf: string | null }[] };
  const asked = async (request: Request) => {
    const body = await request.json() as Record<string, string>;
    state.asked.push({ path: new URL(request.url).pathname, body, csrf: request.headers.get("X-Iris-CSRF") });
    return body;
  };
  server.use(
    http.get("*/v1/ui/hosts", () => { state.lists++; return HttpResponse.json({ hosts: state.hosts, enrollments: state.enrollments }); }),
    http.post("*/v1/ui/hosts/enroll", async ({ request }) => {
      const made = { ...kitchen, label: (await asked(request)).label! };
      state.enrollments = [...state.enrollments, made];
      return HttpResponse.json({ ...made, created_ms: expires - 300_000, code, ...extra });
    }),
    http.post("*/v1/ui/hosts/revoke", async ({ request }) => {
      const body = await asked(request);
      state.hosts = state.hosts.filter((host) => host.name !== body.name);
      state.enrollments = state.enrollments.filter((made) => made.enrollment_id !== body.enrollment_id);
      return HttpResponse.json({});
    }),
  );
  return state;
}

/** What the hub has after a computer used the code. */
function use(state: ReturnType<typeof hub>) {
  state.enrollments = [];
  state.hosts = [...state.hosts, connected];
}

/** Makes the hub refuse or lose every request for a code. */
function refuse(status: number, field?: string) {
  server.use(http.post("*/v1/ui/hosts/enroll", () => HttpResponse.json(field === undefined ? {} : { error: { details: { field } } }, { status })));
}

function setup(session = open) {
  const onSignedOut = vi.fn();
  const view = render(<><Computers session={session} onSignedOut={onSignedOut} /><button type="button">Elsewhere</button></>);
  return { onSignedOut, user: userEvent.setup(), ...view };
}

const card = () => within(screen.getByRole("region", { name: "Your computers" }));
const form = () => within(screen.getByRole("form", { name: "Add a computer" }));
const row = async (label: string) => within((await card().findByRole("heading", { name: label })).closest("li")!);
const panel = () => screen.findByRole("group", { name: "Code for Kitchen laptop" });

async function send(user: UserEvent, label = "Kitchen laptop") {
  await user.type(form().getByLabelText("Name of the computer"), label);
  await user.type(form().getByLabelText("Current password"), password);
  await user.click(form().getByRole("button", { name: "Make a code" }));
}

/** Holds the card's timers for the next look at the list, and `run` lets them run out. No library that the tests use has a timer with this delay. */
function holdChecks() {
  const checks = new Map<number, () => void>();
  const { setTimeout: set, clearTimeout: clear } = window;
  let last = -1;
  vi.spyOn(window, "setTimeout").mockImplementation(((callback: () => void, delay?: number, ...rest: unknown[]) => {
    if (delay !== codeCheckInterval) return set(callback, delay, ...rest);
    checks.set(last--, callback);
    return last + 1;
  }) as typeof window.setTimeout);
  vi.spyOn(window, "clearTimeout").mockImplementation((id) => { if (!checks.delete(id as number)) clear(id); });
  const run = () => act(async () => {
    const due = [...checks.values()];
    checks.clear();
    for (const callback of due) callback();
  });
  return { checks, run };
}

it("lists each computer with its dates, its computer ID and the name of its token", async () => {
  hub([laptop, desktop]);
  setup();
  expect(screen.getByText("Loading your computers…")).toBeVisible();
  const first = (await card().findByRole("heading", { name: "Work laptop" })).closest("li")!;
  expect(first).toHaveTextContent(`Added: ${when(laptop.created_ms)} ht_laptop01`);
  expect(first).toHaveTextContent("Computer ID: h_laptop01");
  expect(first).toHaveTextContent(`Last used: ${when(laptop.last_used_ms!)}`);
  expect((await card().findByRole("heading", { name: "Desktop" })).closest("li")).toHaveTextContent("Not used yet");
  expect(card().getByText("They keep their access when you change your password. Remove any that you do not recognise.")).toBeVisible();
});

it("lists a code that no computer has used as one, with the time until which it works", async () => {
  hub([], [kitchen]);
  setup();
  expect((await card().findByRole("heading", { name: "Kitchen laptop" })).closest("li")).toHaveTextContent(`Not added yet. The code works until ${when(expires)}. he_kitchen0`);
  expect(card().queryByText(/Computer ID/)).toBeNull();
  // A new password ends the code.
  expect(card().queryByText(/They keep their access when you change your password/)).toBeNull();
});

it("removes a computer only after the person confirms", async () => {
  const state = hub([laptop, desktop]);
  const { user } = setup();
  await user.click((await row("Work laptop")).getByRole("button", { name: "Remove Work laptop" }));
  expect(screen.getByRole("group", { name: "Remove Work laptop ht_laptop01? Its agents lose access to Iris at once. To use it again, add it again." })).toBeVisible();
  expect(state.asked).toEqual([]);
  await user.click(card().getByRole("button", { name: "Remove" }));
  expect(await screen.findByText(/was removed/)).toHaveTextContent("Work laptop was removed.");
  expect(state.asked).toEqual([{ path: "/v1/ui/hosts/revoke", body: { name: laptop.name }, csrf: operatorSession.csrf }]);
  expect(card().queryByRole("heading", { name: "Work laptop" })).toBeNull();
  expect(card().getByRole("heading", { name: "Desktop" })).toBeVisible();
});

it("cancels a code by its own ID and in words of its own", async () => {
  const state = hub([laptop], [kitchen]);
  const { user } = setup();
  await user.click((await row("Kitchen laptop")).getByRole("button", { name: "Cancel code Kitchen laptop" }));
  expect(screen.getByRole("group", { name: "Cancel the code for Kitchen laptop he_kitchen0? No computer can use it then." })).toBeVisible();
  expect(card().getByRole("button", { name: "Keep" })).toHaveFocus();
  await user.click(card().getByRole("button", { name: "Cancel code" }));
  expect(await screen.findByText(/was cancelled/)).toHaveTextContent("The code for Kitchen laptop was cancelled.");
  expect(state.asked).toEqual([{ path: "/v1/ui/hosts/revoke", body: { enrollment_id: kitchen.enrollment_id }, csrf: operatorSession.csrf }]);
});

it("says that it could not cancel a code, and not that it could not remove a computer", async () => {
  hub([], [kitchen]);
  server.use(http.post("*/v1/ui/hosts/revoke", () => HttpResponse.json({}, { status: 503 })));
  const { user } = setup();
  await user.click(await card().findByRole("button", { name: "Cancel code Kitchen laptop" }));
  await user.click(card().getByRole("button", { name: "Cancel code" }));
  expect(await screen.findByText(/could not cancel/)).toHaveTextContent("Iris could not cancel the code for Kitchen laptop. Try again.");
});

it("does not say that a code was cancelled when a computer had just used it", async () => {
  const state = hub([], [kitchen]);
  const { user } = setup();
  await user.click(await card().findByRole("button", { name: "Cancel code Kitchen laptop" }));
  use(state);
  server.use(http.post("*/v1/ui/hosts/revoke", () => HttpResponse.json({}, { status: 404 })));
  await user.click(card().getByRole("button", { name: "Cancel code" }));
  expect(await card().findByRole("button", { name: "Remove Kitchen laptop" })).toBeVisible();
  expect(screen.queryByText(/was cancelled/)).toBeNull();
});

it("is not on the page when the hub takes no computers and the person has none", async () => {
  const listed = vi.spyOn(accountApi, "listOwnHosts");
  hub();
  setup(closed);
  await waitFor(() => expect(listed).toHaveBeenCalled());
  await act(async () => { await listed.mock.results[0]!.value; });
  expect(screen.queryByRole("region")).toBeNull();
});

it.each([["takes no new computers", false], ["is older and does not say whether it takes computers", undefined]])("still lists what the person has when the hub %s", async (_, takes) => {
  hub([laptop]);
  setup({ ...open, host_self_register: takes });
  expect(await screen.findByRole("button", { name: "Remove Work laptop" })).toBeVisible();
  expect(screen.queryByRole("form")).toBeNull();
});

it("shows the command and, apart from it, the code", async () => {
  const state = hub([], [], { hub_url: "https://iris.example.test" });
  const { user } = setup();
  await send(user);
  const shown = await panel();
  expect(shown).toHaveFocus();
  expect(shown).toHaveAccessibleDescription(`Iris shows this code only this once. It works for one computer, until ${when(expires)}.`);
  expect([...shown.querySelectorAll("code")].map((element) => element.textContent)).toEqual(["iris setup --hub https://iris.example.test --enroll", code]);
  expect(state.asked).toEqual([{ path: "/v1/ui/hosts/enroll", body: { label: "Kitchen laptop", current_password: password }, csrf: operatorSession.csrf }]);
  expect(screen.queryByRole("form")).toBeNull();
  await user.click(within(shown).getByRole("button", { name: "Copy Command" }));
  expect(await navigator.clipboard.readText()).toBe("iris setup --hub https://iris.example.test --enroll");
  await user.click(within(shown).getByRole("button", { name: "Copy Code" }));
  expect(await navigator.clipboard.readText()).toBe(code);
});

it("names its own address when the hub does not know its own", async () => {
  hub();
  const { user } = setup();
  await send(user);
  expect(within(await panel()).getByText(`iris setup --hub ${window.location.origin} --enroll`)).toBeVisible();
});

it("forgets the code when the person closes it, and offers the form again", async () => {
  hub();
  const { user, container } = setup();
  await send(user);
  await user.click(within(await panel()).getByRole("button", { name: "Done" }));
  expect(screen.getByRole("heading", { name: "Your computers" })).toHaveFocus();
  expect(container.innerHTML).not.toContain(code);
  expect(form().getByLabelText("Name of the computer")).toHaveValue("");
  expect(form().getByLabelText("Current password")).toHaveValue("");
});

it("takes the space after a name away, which a phone's keyboard leaves there", async () => {
  const state = hub();
  const { user } = setup();
  await send(user, "Kitchen laptop ");
  await panel();
  expect(state.asked[0]!.body.label).toBe("Kitchen laptop");
});

it("says that the computer was added as soon as the hub lists it, and then stops asking", async () => {
  const { checks, run } = holdChecks();
  const state = hub();
  const { user } = setup();
  await send(user);
  const shown = await panel();
  await card().findByRole("button", { name: "Cancel code Kitchen laptop" });
  // The code is still open, so the card asks again after this answer too.
  await run();
  await waitFor(() => expect(checks.size).toBe(1));
  expect(shown).toHaveTextContent(code);
  within(shown).getByRole("button", { name: "Copy Code" }).focus();
  use(state);
  await run();
  expect(await within(shown).findByText(/was added/)).toHaveTextContent("Kitchen laptop was added.");
  // The button that had focus went away with the code.
  expect(shown).toHaveFocus();
  expect(shown).not.toHaveTextContent(code);
  expect(await card().findByRole("button", { name: "Remove Kitchen laptop" })).toBeVisible();
  expect(checks.size).toBe(0);
});

it("says that the code no longer works when the hub has neither it nor the computer, and leaves focus alone", async () => {
  const { run } = holdChecks();
  const state = hub();
  const { user } = setup();
  await send(user);
  const shown = await panel();
  await card().findByRole("button", { name: "Cancel code Kitchen laptop" });
  const elsewhere = screen.getByRole("button", { name: "Elsewhere" });
  elsewhere.focus();
  state.enrollments = [];
  await run();
  expect(await within(shown).findByText(/no longer works/)).toHaveTextContent("The code for Kitchen laptop no longer works. If you still need one, make a new one.");
  expect(shown).not.toHaveTextContent(code);
  expect(elsewhere).toHaveFocus();
});

it("closes the panel of a code that the person cancels in the list", async () => {
  hub();
  const { user } = setup();
  await send(user);
  await panel();
  await user.click(await card().findByRole("button", { name: "Cancel code Kitchen laptop" }));
  await user.click(card().getByRole("button", { name: "Cancel code" }));
  expect(await screen.findByText(/was cancelled/)).toBeVisible();
  expect(screen.queryByRole("group")).toBeNull();
  expect(screen.getByRole("form", { name: "Add a computer" })).toBeVisible();
});

it("leaves the panel of a code alone when the person removes another computer", async () => {
  hub([laptop]);
  const { user } = setup();
  await send(user);
  const shown = await panel();
  await user.click(await card().findByRole("button", { name: "Remove Work laptop" }));
  await user.click(card().getByRole("button", { name: "Remove" }));
  expect(await screen.findByText(/was removed/)).toBeVisible();
  expect(shown).toHaveTextContent(code);
});

it("does not take an answer that arrives after the person left", async () => {
  const { checks } = holdChecks();
  let answer: (hosts: accountApi.OwnHosts) => void = () => undefined;
  vi.spyOn(accountApi, "listOwnHosts").mockImplementation(() => new Promise((resolve) => { answer = resolve; }));
  const { unmount, onSignedOut } = setup();
  unmount();
  await act(async () => answer({ hosts: [], enrollments: [kitchen] }));
  expect(checks.size).toBe(0);
  expect(onSignedOut).not.toHaveBeenCalled();
});

it("goes on asking by itself after requests that fail, and takes the message away when one arrives", async () => {
  const { checks, run } = holdChecks();
  const state = hub();
  const { user } = setup();
  await card().findByText("You have not added a computer.");
  let lost = 0;
  const lose = http.get("*/v1/ui/hosts", () => { lost++; return HttpResponse.error(); });
  server.use(lose);
  await send(user);
  const shown = await panel();
  // Not even the first list with the code arrives.
  expect(await card().findByText("Iris could not load your computers.")).toBeVisible();
  for (let request = 2; request <= 3; request++) {
    await waitFor(() => expect(checks.size).toBe(1));
    await run();
    await waitFor(() => expect(lost).toBe(request));
  }
  await waitFor(() => expect(checks.size).toBe(1));
  expect(shown).toHaveTextContent(code);
  use(state);
  server.use(http.get("*/v1/ui/hosts", () => HttpResponse.json({ hosts: state.hosts, enrollments: state.enrollments })));
  await run();
  expect(await within(shown).findByText(/was added/)).toBeVisible();
  expect(card().queryByText("Iris could not load your computers.")).toBeNull();
  expect(checks.size).toBe(0);
});

it("goes on asking when a request fails while the list shows a code, until as many failed as fit into its time", async () => {
  const { checks, run } = holdChecks();
  hub([], [kitchen]);
  setup();
  await waitFor(() => expect(checks.size).toBe(1));
  const list = vi.spyOn(accountApi, "listOwnHosts").mockRejectedValue(new Error("offline"));
  for (let failed = 0; failed < failedChecksLimit; failed++) {
    expect(checks.size).toBe(1);
    await run();
  }
  expect(checks.size).toBe(0);
  expect(list).toHaveBeenCalledTimes(failedChecksLimit);
  // The person can still ask, and an answer starts it again.
  list.mockRestore();
  await userEvent.setup().click(card().getByRole("button", { name: "Try again" }));
  await waitFor(() => expect(checks.size).toBe(1));
});

it("waits for an answer that takes long, since asking again would only cancel the request", async () => {
  const { checks } = holdChecks();
  const state = hub();
  let answer: () => void = () => undefined;
  let requests = 0;
  server.use(http.get("*/v1/ui/hosts", async () => {
    requests++;
    await new Promise<void>((resolve) => { answer = resolve; });
    return HttpResponse.json({ hosts: state.hosts, enrollments: state.enrollments });
  }));
  const { user } = setup();
  await waitFor(() => expect(requests).toBe(1));
  // The new code cancels the first request, which is no failure.
  await send(user);
  await panel();
  await waitFor(() => expect(requests).toBe(2));
  expect(checks.size).toBe(0);
  answer();
  await waitFor(() => expect(checks.size).toBe(1));
});

it("asks no more after a failure when no code is open, or when the session is over", async () => {
  const { checks } = holdChecks();
  hub([laptop]);
  server.use(http.get("*/v1/ui/hosts", () => HttpResponse.error()));
  const first = setup();
  expect(await card().findByRole("button", { name: "Try again" })).toBeVisible();
  expect(checks.size).toBe(0);
  first.unmount();
  hub([], [kitchen]);
  const { onSignedOut } = setup();
  await waitFor(() => expect(checks.size).toBe(1));
  server.use(http.get("*/v1/ui/hosts", () => new HttpResponse(null, { status: 401 })));
  const due = [...checks.values()];
  checks.clear();
  await act(async () => { for (const callback of due) callback(); });
  await waitFor(() => expect(onSignedOut).toHaveBeenCalledOnce());
  expect(checks.size).toBe(0);
});

it("stops asking when the person leaves while a code is open", async () => {
  const { checks } = holdChecks();
  hub([], [kitchen]);
  const { unmount } = setup();
  await waitFor(() => expect(checks.size).toBe(1));
  unmount();
  expect(checks.size).toBe(0);
});

it.each([
  [400, "label", "Iris cannot use this name. It is too long, has hidden characters, or starts or ends with a space."],
  [400, undefined, "Iris could not make a code. Try again."],
  [404, undefined, "This hub does not let people add computers now."],
  [409, undefined, "You have reached the limit. Remove a computer or cancel a code first."],
])("says why there is no code when the hub answers %i for %s", async (status, field, text) => {
  hub();
  refuse(status, field);
  const { user, onSignedOut } = setup();
  await send(user);
  expect((await form().findAllByText(text)).at(-1)).toBeVisible();
  expect(field === undefined ? form().getByRole("button", { name: "Make a code" }) : form().getByLabelText("Name of the computer")).toHaveFocus();
  expect(form().getByLabelText("Name of the computer")).toHaveAttribute("aria-invalid", String(field !== undefined));
  expect(onSignedOut).not.toHaveBeenCalled();
});

it("looks at the list again when it does not know whether the hub made a code", async () => {
  const state = hub();
  const { user } = setup();
  expect(await card().findByText("You have not added a computer.")).toBeVisible();
  server.use(http.post("*/v1/ui/hosts/enroll", () => { state.enrollments = [kitchen]; return HttpResponse.error(); }));
  await send(user);
  expect((await form().findAllByText("Iris does not know whether it made a code. If there is one in the list, cancel it and make a new one.")).at(-1)).toBeVisible();
  expect(await card().findByRole("button", { name: "Cancel code Kitchen laptop" })).toBeVisible();
});

it("signs out when the browser session is over", async () => {
  hub();
  const { user, onSignedOut } = setup();
  refuse(401);
  server.use(http.get("*/v1/ui/session", () => new HttpResponse(null, { status: 401 })));
  await send(user);
  await waitFor(() => expect(onSignedOut).toHaveBeenCalledOnce());
});

it("isolates a name that the person chose", async () => {
  const name = "\u05d0\u05d1";
  hub([{ ...laptop, label: name }]);
  const { user } = setup();
  expect((await card().findByRole("heading", { name })).querySelector("bdi")).toHaveTextContent(name);
  fireEvent.change(form().getByLabelText("Name of the computer"), { target: { value: name } });
  await user.type(form().getByLabelText("Current password"), password);
  await user.click(form().getByRole("button", { name: "Make a code" }));
  expect((await screen.findByRole("heading", { name: `Code for ${name}` })).querySelector("bdi")).toHaveTextContent(name);
});
