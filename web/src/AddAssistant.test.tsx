import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent, { type UserEvent } from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import * as accountApi from "./accountApi";
import { getSession, type AccountSession, type OwnAssistant } from "./accountApi";
import { App } from "./App";
import { ApiError, type WatchFrame, type WatchOptions, type WatchStatus } from "./api";
import Assistants from "./Assistants";
import { loadLocale } from "./i18n";
import { operatorSession, server, sessionOverview } from "./test/server";

const serverURL = "https://iris.example.test/mcp";
const callback = "https://chatgpt.com/connector/oauth/a1";
const password = "correct horse battery staple";
const secret = "synthetic-client-secret-".padEnd(64, "0");
const claude: OwnAssistant = {
  client_id: "cc_claude01234", name: "Claude", auth_method: "client_secret_post", redirect_uris: ["https://claude.ai/api/mcp/auth_callback"],
  created_ms: Date.UTC(2026, 11, 20, 9, 30), grants: 0,
};

let session: AccountSession;

beforeEach(async () => {
  await loadLocale("en");
  session = { ...await getSession(), connectors: true, connector_self_register: true, connector_mcp_url: serverURL };
});

afterEach(() => { vi.restoreAllMocks(); });

function setup() {
  const onSignedOut = vi.fn();
  const view = render(<Assistants session={session} onSignedOut={onSignedOut} />);
  return { onSignedOut, user: userEvent.setup(), ...view, update: (next: Partial<AccountSession>) => view.rerender(<Assistants session={{ ...session, ...next }} onSignedOut={onSignedOut} />) };
}

/** Lists assistants, and adds one as the hub does. Records what each request asked for. */
function hub(...clients: OwnAssistant[]) {
  const state = { clients, asked: [] as { body: Record<string, string>; csrf: string | null }[] };
  server.use(
    http.get("*/v1/ui/connector/clients", () => HttpResponse.json({ clients: state.clients })),
    http.post("*/v1/ui/connector/clients", async ({ request }) => {
      const body = await request.json() as Record<string, string>;
      state.asked.push({ body, csrf: request.headers.get("X-Iris-CSRF") });
      const client = { client_id: "cc_added567890", name: body.name!, auth_method: body.auth_method!, redirect_uris: [body.redirect_uri!], created_ms: Date.UTC(2026, 11, 23), grants: 0, owner_account_id: "ca_operator" };
      state.clients = [...state.clients, client];
      return HttpResponse.json({ client, client_secret: secret });
    }),
  );
  return state;
}

/** Makes the hub refuse or lose every request to add an assistant. */
function refuse(status: number, field?: string) {
  server.use(http.post("*/v1/ui/connector/clients", () => HttpResponse.json(field === undefined ? {} : { error: { details: { field } } }, { status })));
}

/** Holds the hub's answer to a request to add an assistant until the test gives one. */
function held() {
  let answer: (response: Response) => void = () => undefined;
  server.use(http.post("*/v1/ui/connector/clients", () => new Promise<Response>((resolve) => { answer = resolve; })));
  return (response: Response) => act(async () => answer(response));
}

const form = () => within(screen.getByRole("form", { name: "Add an assistant" }));
const field = (label: string) => form().getByLabelText<HTMLInputElement>(label);
const submit = () => form().getByRole("button", { name: /^Add/ });
/** The form's own status line. Copying the server URL has another one. */
const status = () => form().getAllByRole("status").at(-1)!;
const panel = (client: string) => screen.findByRole("group", { name: `${client} was added` });

/** Fills in what a person has to enter for ChatGPT, and sends it. */
async function send(user: UserEvent) {
  await user.type(field("Callback URL"), callback);
  await user.type(field("Current password"), password);
  await user.click(submit());
}

/** Everywhere a page can leave a value behind. */
const leftBehind = () => JSON.stringify([
  document.documentElement.outerHTML, Object.entries(localStorage), Object.entries(sessionStorage), document.cookie, window.location.href, document.title, window.history.state,
]);

it("offers the server URL first, because an assistant shows its callback URL only after it has that", () => {
  setup();
  const inputs = screen.getByRole("form", { name: "Add an assistant" }).textContent!;
  expect(inputs).toContain("In the assistant, start adding a connector with this server URL. Then copy the callback URL it shows and enter it here.");
  expect(inputs.indexOf(serverURL)).toBeGreaterThan(0);
  expect(inputs.indexOf(serverURL)).toBeLessThan(inputs.indexOf("Callback URL"));
  expect(form().getByRole("button", { name: "Copy Server URL" })).toBeVisible();
});

it("is not on the page when people cannot add assistants themselves", async () => {
  hub(claude);
  const { update } = setup();
  update({ connector_self_register: false });
  expect(await screen.findByRole("heading", { name: "Claude" })).toBeVisible();
  expect(screen.queryByRole("form", { name: "Add an assistant" })).toBeNull();
  // Without the server URL there is nothing to enter in the assistant.
  update({ connector_mcp_url: undefined });
  expect(screen.queryByRole("form", { name: "Add an assistant" })).toBeNull();
  update({});
  expect(screen.getByRole("form", { name: "Add an assistant" })).toBeVisible();
});

it("fills in what is known about each assistant, and starts again when the person chooses another", async () => {
  const { user } = setup();
  const values = () => [field("Name in Iris").value, field("Callback URL").value];
  expect(field("Assistant")).toHaveDisplayValue("ChatGPT");
  expect(within(field("Assistant")).getAllByRole("option").map((option) => option.textContent)).toEqual(["ChatGPT", "Claude", "Gemini", "Other"]);
  expect(values()).toEqual(["ChatGPT", ""]);
  await user.type(field("Name in Iris"), " at work");
  await user.type(field("Callback URL"), callback);
  await user.selectOptions(field("Assistant"), "Claude");
  expect(values()).toEqual(["Claude", "https://claude.ai/api/mcp/auth_callback"]);
  await user.selectOptions(field("Assistant"), "Gemini");
  expect(values()).toEqual(["Gemini", ""]);
  expect(form().queryByLabelText("Token authentication method")).toBeNull();
  await user.selectOptions(field("Assistant"), "Other");
  expect(values()).toEqual(["", ""]);
  expect(field("Token authentication method")).toHaveDisplayValue("client_secret_basic");
  expect(field("Token authentication method")).toHaveAccessibleDescription("Choose the one named in the assistant’s settings or documentation.");
});

it.each([
  { preset: "ChatGPT", name: "ChatGPT", redirect_uri: callback, auth_method: "client_secret_basic" },
  { preset: "Claude", name: "Claude", redirect_uri: "https://claude.ai/api/mcp/auth_callback", auth_method: "client_secret_post" },
  { preset: "Gemini", name: "My Gemini", redirect_uri: "https://gemini.google.com/callback/b2", auth_method: "client_secret_post" },
  { preset: "Other", name: "Notes", redirect_uri: "https://notes.example.test/callback", auth_method: "client_secret_post" },
])("asks the hub to add $preset with its values and nothing else", async ({ preset, ...values }) => {
  const { asked } = hub();
  const { user } = setup();
  await user.selectOptions(field("Assistant"), preset);
  await user.clear(field("Name in Iris"));
  await user.type(field("Name in Iris"), values.name);
  await user.clear(field("Callback URL"));
  await user.type(field("Callback URL"), values.redirect_uri);
  if (preset === "Other") await user.selectOptions(field("Token authentication method"), values.auth_method);
  await user.type(field("Current password"), password);
  await user.click(submit());
  const credentials = within(await panel(values.name));
  expect(asked).toEqual([{ body: { ...values, current_password: password }, csrf: operatorSession.csrf }]);
  // ChatGPT asks for the method by this name.
  expect(credentials.getByText("Token authentication method").parentElement).toHaveTextContent(values.auth_method);
});

it("takes the spaces around a copied callback URL away, and changes nothing else", async () => {
  const { asked } = hub();
  const { user } = setup();
  await user.selectOptions(field("Assistant"), "Other");
  await user.type(field("Name in Iris"), " Notes ");
  await user.click(field("Callback URL"));
  await user.paste(`\u00a0${callback}?for=two words \t`);
  await user.type(field("Current password"), ` ${password} `);
  await user.click(submit());
  await waitFor(() => expect(asked).toHaveLength(1));
  expect(asked[0]!.body).toMatchObject({ name: " Notes ", redirect_uri: `${callback}?for=two words`, current_password: ` ${password} ` });
});

it("asks for every field, and leaves the other rules to the hub", async () => {
  const { asked } = hub();
  const { user } = setup();
  await user.selectOptions(field("Assistant"), "Other");
  await user.click(submit());
  for (const label of ["Name in Iris", "Callback URL", "Current password"]) expect(field(label)).toBeInvalid();
  expect(asked).toEqual([]);
  await user.type(field("Name in Iris"), " \u202e ");
  await user.type(field("Callback URL"), "http://not-allowed#here");
  await user.type(field("Current password"), "x");
  await user.click(submit());
  await waitFor(() => expect(asked).toHaveLength(1));
  expect(asked[0]!.body).toMatchObject({ name: " \u202e ", redirect_uri: "http://not-allowed#here", current_password: "x" });
});

it("does not let a browser fill in or save the wrong things", () => {
  setup();
  expect(field("Name in Iris")).toHaveAttribute("autocomplete", "off");
  expect(field("Callback URL")).toHaveAttribute("autocomplete", "off");
  expect(field("Current password")).toHaveAttribute("type", "password");
  expect(field("Current password")).toHaveAttribute("autocomplete", "current-password");
  // The password belongs to this user name, not to the text field above it.
  const username = screen.getByRole<HTMLFormElement>("form", { name: "Add an assistant" }).querySelector("[autocomplete=username]");
  expect(username).toHaveValue("operator");
  expect(username).not.toBeVisible();
});

it("cannot be sent twice while the hub answers", async () => {
  const answer = held();
  const { user } = setup();
  await send(user);
  expect(submit()).toHaveTextContent("Adding…");
  expect(submit()).toBeDisabled();
  for (const label of ["Assistant", "Name in Iris", "Callback URL", "Current password"]) expect(field(label)).toBeDisabled();
  await answer(HttpResponse.json({}, { status: 409 }));
  expect(submit()).toHaveTextContent("Add assistant");
  expect(submit()).toBeEnabled();
  expect(form().getByText(/You have reached the limit/)).toBeVisible();
  // An answer that has not come yet cannot be the old one.
  await user.click(submit());
  expect(form().queryByText(/You have reached the limit/)).toBeNull();
  await answer(HttpResponse.json({}, { status: 409 }));
  expect(form().getByText(/You have reached the limit/)).toBeVisible();
});

it("shows the credentials once, in place of the form", async () => {
  hub(claude);
  const { user } = setup();
  await send(user);
  const group = await panel("ChatGPT");
  expect(group).toHaveFocus();
  expect(group).toHaveAccessibleDescription("Iris shows the client secret only this once. Copy it now.");
  expect(screen.queryByRole("form", { name: "Add an assistant" })).toBeNull();
  for (const [label, value] of [["Server URL", serverURL], ["Client ID", "cc_added567890"], ["Client secret", secret]]) {
    expect(within(group).getByText(label!).parentElement).toHaveTextContent(value!);
    expect(within(group).getByRole("button", { name: `Copy ${label}` })).toBeVisible();
  }
  // The new assistant joins the list while the credentials are open.
  expect(await screen.findByRole("button", { name: "Remove ChatGPT" })).toBeVisible();
  expect(group).toHaveFocus();
  expect(document.documentElement.outerHTML.split(secret)).toHaveLength(2);

  await user.click(within(group).getByRole("button", { name: "Done" }));
  expect(screen.getByRole("heading", { name: "Assistants you added" })).toHaveFocus();
  expect(field("Callback URL")).toHaveValue("");
  expect(field("Current password")).toHaveValue("");
  expect(leftBehind()).not.toContain(secret);
  expect(leftBehind()).not.toContain(password);
});

it("keeps the secret out of the browser's storage, and forgets it when the person leaves", async () => {
  hub();
  const logged = (["log", "info", "warn", "error", "debug"] as const).map((level) => vi.spyOn(console, level));
  const { user, unmount } = setup();
  await send(user);
  expect(await panel("ChatGPT")).toHaveTextContent(secret);
  expect(JSON.stringify([Object.entries(localStorage), Object.entries(sessionStorage), document.cookie, window.location.href, document.title, window.history.state])).not.toContain(secret);
  unmount();
  expect(leftBehind()).not.toContain(secret);
  expect(JSON.stringify(logged.flatMap((spy) => spy.mock.calls))).not.toContain(secret);
  setup();
  expect(await screen.findByRole("form", { name: "Add an assistant" })).toBeVisible();
  expect(leftBehind()).not.toContain(secret);
});

/** Adds an assistant on the Account page of the whole console, whose next refresh then fails. */
async function addThenFailToRefresh() {
  hub();
  server.use(http.get("*/v1/ui/session", () => HttpResponse.json(session)));
  let watch: { frame: (frame: WatchFrame) => void; status: (status: WatchStatus) => void; check: () => Promise<unknown> } | undefined;
  render(<App refreshGap={0} connect={(frame, status, options?: WatchOptions) => { watch = { frame, status: status!, check: options!.check! }; return () => undefined; }} />);
  const user = userEvent.setup();
  await user.click(await screen.findByRole("button", { name: "Account" }));
  await send(user);
  const group = await panel("ChatGPT");
  expect(group).toHaveTextContent(secret);
  const refuseRefresh = (status: number) => {
    server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({}, { status })));
    act(() => watch!.frame({ cursor: 2, kind: "changed" }));
  };
  refuseRefresh(503);
  expect(await screen.findByRole("alert")).toHaveTextContent("Iris could not load this view.");
  return { user, group, refuseRefresh, watch: watch! };
}

it("keeps the credentials when the console cannot refresh, and when it can again", async () => {
  const { user, group } = await addThenFailToRefresh();
  expect(group).toBeVisible();
  expect(group).toHaveTextContent(secret);
  server.use(http.get("*/v1/ui/overview", () => HttpResponse.json(sessionOverview)));
  await user.click(within(screen.getByRole("alert")).getByRole("button"));
  expect(await screen.findByRole("navigation")).toBeVisible();
  expect(screen.queryByRole("alert")).toBeNull();
  expect(group).toBeVisible();
  expect(group).toHaveTextContent(secret);
});

it.each<[string, (console: Awaited<ReturnType<typeof addThenFailToRefresh>>) => Promise<void> | void]>([
  ["the person signs out", ({ user }) => {
    server.use(http.post("*/v1/ui/logout", () => new HttpResponse(null, { status: 204 })));
    return user.click(screen.getByRole("button", { name: "Sign out" }));
  }],
  ["the session has ended", ({ refuseRefresh }) => refuseRefresh(401)],
  ["someone else has signed in with this browser", async ({ watch }) => {
    server.use(http.get("*/v1/ui/session", () => HttpResponse.json({ ...session, account: { ...session.account, id: "ca_other" }, csrf: "synthetic-other-csrf" })));
    await expect(watch.check()).rejects.toMatchObject({ status: 401 });
    act(() => watch.status("unauthorized"));
  }],
])("takes the credentials away at once when %s, also while the console cannot refresh", async (_, end) => {
  await end(await addThenFailToRefresh());
  expect(await screen.findByLabelText("Username")).toBeVisible();
  expect(leftBehind()).not.toContain(secret);
  expect(leftBehind()).not.toContain(password);
});

it("isolates the name that the person chose", async () => {
  hub();
  const { user } = setup();
  await user.clear(field("Name in Iris"));
  await user.type(field("Name in Iris"), "עוזר");
  await send(user);
  expect((await panel("עוזר")).querySelector("h3 bdi")).toHaveTextContent("עוזר");
});

it("copies each value, and says so each time", async () => {
  hub();
  const { user } = setup();
  await user.click(form().getByRole("button", { name: "Copy Server URL" }));
  expect(await form().findByText("Copied.")).toBeVisible();
  expect(await navigator.clipboard.readText()).toBe(serverURL);
  await send(user);
  const group = await panel("ChatGPT");
  for (const [label, value] of [["Server URL", serverURL], ["Client ID", "cc_added567890"], ["Client secret", secret]]) {
    await user.click(within(group).getByRole("button", { name: `Copy ${label}` }));
    expect(await within(within(group).getByText(label!).parentElement!).findByRole("status")).toHaveTextContent("Copied.");
    expect(await navigator.clipboard.readText()).toBe(value);
  }
  // A status that did not change would not be read out again.
  const status = within(within(group).getByText("Client secret").parentElement!).getByRole("status");
  const texts: string[] = [];
  const watch = new MutationObserver(() => { texts.push(status.textContent!); });
  watch.observe(status, { childList: true, characterData: true, subtree: true });
  let copied: () => void = () => undefined;
  vi.spyOn(navigator.clipboard, "writeText").mockReturnValue(new Promise((resolve) => { copied = resolve; }));
  await user.click(within(group).getByRole("button", { name: "Copy Client secret" }));
  expect(status).toBeEmptyDOMElement();
  await act(async () => copied());
  expect(status).toHaveTextContent("Copied.");
  watch.disconnect();
  expect(texts).toEqual(["", "Copied."]);
});

it("says when it cannot copy, and leaves the value on the page to select", async () => {
  hub();
  const { user } = setup();
  await send(user);
  const group = await panel("ChatGPT");
  vi.spyOn(navigator.clipboard, "writeText").mockRejectedValue(new DOMException("refused", "NotAllowedError"));
  await user.click(within(group).getByRole("button", { name: "Copy Client secret" }));
  const row = within(group).getByText("Client secret").parentElement!;
  await waitFor(() => expect(within(row).getByRole("status")).toHaveTextContent("Iris could not copy it. Select the text and copy it yourself."));
  expect(within(row).getByRole("status")).toHaveAttribute("data-state", "error");
  expect(within(row).getByText(secret)).toBeVisible();
});

it.each([
  ["name", "Name in Iris", "Iris cannot use this name. It is too long, has hidden characters, or starts or ends with a space."],
  ["redirect_uri", "Callback URL", "Iris cannot use this address. Check that it starts with https:// and that you copied all of it."],
  ["auth_method", "Token authentication method", "Iris cannot use this method. Choose the other one."],
])("shows a refused %s at its field and moves focus there", async (name, label, text) => {
  hub();
  const { user } = setup();
  await user.selectOptions(field("Assistant"), "Other");
  await user.type(field("Name in Iris"), "Notes");
  refuse(400, name);
  await send(user);
  await waitFor(() => expect(field(label)).toHaveFocus());
  expect(field(label)).toBeInvalid();
  expect(field(label)).toHaveAccessibleDescription(text);
  expect(status()).toHaveTextContent(text);
  for (const other of ["Name in Iris", "Callback URL", "Token authentication method", "Current password"]) {
    if (other !== label) expect(field(other)).toBeValid();
  }
  // Nothing has to be typed again, not even the password.
  expect([field("Name in Iris").value, field("Callback URL").value, field("Current password").value]).toEqual(["Notes", callback, password]);
  if (name === "auth_method") await user.selectOptions(field(label), "client_secret_post");
  else await user.type(field(label), "x");
  expect(field(label)).toBeValid();
  expect(field(label)).not.toHaveAccessibleDescription(text);
  expect(status()).toBeEmptyDOMElement();
});

it("gives https:// its own direction, because a right-to-left text would move its slashes", async () => {
  hub();
  refuse(400, "redirect_uri");
  const { user } = setup();
  await send(user);
  const texts = await form().findAllByText(/^Iris cannot use this address/);
  expect(texts.map((text) => text.querySelector("bdi")?.textContent)).toEqual(["https://", "https://"]);
});

it.each([
  ["that names no field", undefined],
  ["of a method that the form does not show", "auth_method"],
])("says that nothing was added after a refusal %s", async (_, name) => {
  hub();
  refuse(400, name);
  const { user } = setup();
  await send(user);
  expect(await form().findByText("Iris could not add the assistant. Try again.")).toBeVisible();
  for (const label of ["Name in Iris", "Callback URL", "Current password"]) expect(field(label)).toBeValid();
});

it.each([
  [404, "This hub does not let people add assistants now."],
  [409, "You have reached the limit. Remove an assistant first, then add this one."],
  [429, "Too many attempts. Wait before trying again."],
  [403, "Iris could not add the assistant. Try again."],
])("explains a refusal with %i and keeps what the person typed", async (status, text) => {
  const state = hub();
  refuse(status);
  const { user, onSignedOut } = setup();
  await send(user);
  expect(await form().findByText(text)).toBeVisible();
  expect([field("Name in Iris").value, field("Callback URL").value, field("Current password").value]).toEqual(["ChatGPT", callback, password]);
  expect(onSignedOut).not.toHaveBeenCalled();
  hub(...state.clients);
  await user.click(submit());
  expect(await panel("ChatGPT")).toBeVisible();
});

it("asks for the password again when it was wrong, and only for that", async () => {
  hub();
  refuse(401);
  const { user, onSignedOut } = setup();
  await send(user);
  await waitFor(() => expect(field("Current password")).toHaveFocus());
  expect(field("Current password")).toBeInvalid();
  expect(field("Current password")).toHaveAccessibleDescription("This is not your current password.");
  expect([field("Name in Iris").value, field("Callback URL").value, field("Current password").value]).toEqual(["ChatGPT", callback, ""]);
  expect(onSignedOut).not.toHaveBeenCalled();
});

it.each([
  ["the session has ended and the hub answers 401", 401, () => new HttpResponse(null, { status: 401 })],
  ["the session has ended and the hub answers 403", 403, () => new HttpResponse(null, { status: 401 })],
  ["the hub answers 401 and then does not answer", 401, () => HttpResponse.error()],
])("signs out when %s", async (_, status, answer) => {
  hub();
  refuse(status);
  const { user, onSignedOut } = setup();
  server.use(http.get("*/v1/ui/session", answer));
  await send(user);
  await waitFor(() => expect(onSignedOut).toHaveBeenCalledOnce());
  expect(screen.queryByText("This is not your current password.")).toBeNull();
});

it.each([
  ["fails", () => HttpResponse.json({}, { status: 503 })],
  ["cannot be reached", () => HttpResponse.error()],
  ["sends an answer that cannot be read", () => new HttpResponse("{", { headers: { "Content-Type": "application/json" } })],
])("says that the assistant may have been added when the hub %s, and loads the list again", async (_, answer) => {
  const state = hub();
  server.use(http.post("*/v1/ui/connector/clients", () => {
    state.clients = [claude];
    return answer();
  }));
  const { user } = setup();
  expect(await screen.findByText("You have no added assistants.")).toBeVisible();
  await send(user);
  expect(await form().findByText("Iris does not know whether the assistant was added. If it is in the list, its secret is lost: remove it and add it again.")).toBeVisible();
  expect(await screen.findByRole("button", { name: "Remove Claude" })).toBeVisible();
  expect(field("Callback URL")).toHaveValue(callback);
});

it.each([
  // Browsers take focus from a button that is disabled.
  ["nothing", () => { (document.activeElement as HTMLElement).blur(); }],
  // Safari focuses no button that is clicked, but what is around it.
  ["the page around it", (page: HTMLElement) => { page.tabIndex = -1; page.focus(); }],
])("returns focus from %s to the form when a refusal is about none of its fields", async (_, leave) => {
  const answer = held();
  const { user, container } = setup();
  await send(user);
  act(() => leave(container));
  expect(submit()).not.toHaveFocus();
  await answer(HttpResponse.json({}, { status: 409 }));
  expect(await form().findByText(/You have reached the limit/)).toBeVisible();
  expect(submit()).toHaveFocus();
});

it("announces a refused field and leaves focus where the person moved it while the hub answered", async () => {
  const answer = held();
  const { user } = setup();
  const elsewhere = document.body.appendChild(document.createElement("input"));
  await send(user);
  elsewhere.focus();
  await answer(HttpResponse.json({ error: { details: { field: "name" } } }, { status: 400 }));
  expect(field("Name in Iris")).toBeInvalid();
  expect(status()).toHaveTextContent("Iris cannot use this name.");
  expect(elsewhere).toHaveFocus();
  elsewhere.remove();
});

it("takes the report on a removed assistant away when the person adds one again", async () => {
  const state = hub(claude);
  server.use(http.post("*/v1/ui/connector/clients/remove", () => {
    state.clients = [];
    return HttpResponse.json({});
  }));
  const { user } = setup();
  await user.click(await screen.findByRole("button", { name: "Remove Claude" }));
  await user.click(screen.getByRole("button", { name: "Remove" }));
  expect(await screen.findByText(/was removed/)).toHaveTextContent("Claude was removed.");
  await user.selectOptions(field("Assistant"), "Claude");
  await user.type(field("Current password"), password);
  await user.click(submit());
  expect(await panel("Claude")).toBeVisible();
  expect(screen.queryByText(/was removed/)).toBeNull();
});

it("still shows the credentials when the hub stops taking new assistants meanwhile", async () => {
  const answer = held();
  const { user, update } = setup();
  await send(user);
  update({ connector_self_register: false });
  expect(screen.queryByRole("form", { name: "Add an assistant" })).toBeNull();
  await answer(HttpResponse.json({ client: claude, client_secret: secret }));
  const group = await panel("Claude");
  expect(group).toHaveTextContent(secret);
  expect(group).toHaveTextContent(serverURL);
  await user.click(within(group).getByRole("button", { name: "Done" }));
  expect(screen.getByRole("heading", { name: "Assistants you added" })).toHaveFocus();
  expect(screen.queryByRole("form", { name: "Add an assistant" })).toBeNull();
});

it.each([200, 401, 403])("does nothing to the person who left the page before the hub answers %i", async (status) => {
  let finish: () => void = () => undefined;
  server.use(http.post("*/v1/ui/connector/clients", async () => {
    await new Promise<void>((resolve) => { finish = resolve; });
    return HttpResponse.json({ client: claude, client_secret: secret }, { status });
  }));
  const { user, onSignedOut, unmount } = setup();
  await user.type(field("Callback URL"), callback);
  await user.type(field("Current password"), password);
  const checked = vi.spyOn(accountApi, "getSession");
  const added = vi.spyOn(accountApi, "addOwnAssistant");
  await user.click(submit());
  const answer = added.mock.results[0]!.value as Promise<unknown>;
  unmount();
  await waitFor(async () => { finish(); await answer.catch(() => undefined); });
  await new Promise((resolve) => setTimeout(resolve, 50));
  expect(checked).not.toHaveBeenCalled();
  expect(onSignedOut).not.toHaveBeenCalled();
  expect(leftBehind()).not.toContain(secret);
});

it("does not sign out the person who left the page during the session check", async () => {
  refuse(401);
  const { user, onSignedOut, unmount } = setup();
  await user.type(field("Callback URL"), callback);
  await user.type(field("Current password"), password);
  let end: (reason: unknown) => void = () => undefined;
  const checked = vi.spyOn(accountApi, "getSession").mockReturnValue(new Promise((_, reject) => { end = reject; }));
  await user.click(submit());
  await waitFor(() => expect(checked).toHaveBeenCalledOnce());
  unmount();
  await act(async () => end(new ApiError(401)));
  expect(onSignedOut).not.toHaveBeenCalled();
});
