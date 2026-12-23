import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import * as accountApi from "./accountApi";
import { getSession, type AccountSession, type ConnectedAssistant, type OwnAssistant } from "./accountApi";
import Assistants from "./Assistants";
import { formatWhen, loadLocale } from "./i18n";
import { operatorSession, server } from "./test/server";

const claude: OwnAssistant = {
  client_id: "cc_claude01234", name: "Claude", auth_method: "client_secret_post", redirect_uris: ["https://claude.ai/api/mcp/auth_callback"],
  created_ms: Date.UTC(2026, 11, 20, 9, 30), grants: 1,
};
const chatgpt: OwnAssistant = {
  ...claude, client_id: "cc_chatgpt5678", name: "ChatGPT", auth_method: "client_secret_basic", redirect_uris: ["https://chatgpt.com/connector/oauth/a1"], grants: 0,
};
const connection: ConnectedAssistant = {
  id: "cg_claude", client_id: claude.client_id, client_name: "Claude", scopes: ["iris.read"], resource: "https://iris.example.test/mcp", created_ms: claude.created_ms,
};
// An assistant that the hub's owner added, so only its connection belongs to the person.
const shared: ConnectedAssistant = { ...connection, id: "cg_gemini", client_id: "cc_shared", client_name: "Gemini" };

let open: AccountSession;
let closed: AccountSession;

beforeEach(async () => {
  await loadLocale("en");
  closed = { ...await getSession(), connectors: true, connector_self_register: false, connector_mcp_url: "https://iris.example.test/mcp" };
  open = { ...closed, connector_self_register: true };
});

afterEach(() => { vi.restoreAllMocks(); });

/** Keeps both lists as the hub does: removing an assistant ends its connections, and ending one lowers its count. */
function hub(clients: OwnAssistant[], grants: ConnectedAssistant[] = []) {
  const state = { clients, grants, asked: [] as { path: string; body: unknown; csrf: string | null }[] };
  const asked = async (request: Request) => {
    const body = await request.json() as { id: string };
    state.asked.push({ path: new URL(request.url).pathname, body, csrf: request.headers.get("X-Iris-CSRF") });
    return body.id;
  };
  const remove = (id: string) => {
    state.clients = state.clients.filter((client) => client.client_id !== id);
    state.grants = state.grants.filter((grant) => grant.client_id !== id);
  };
  const revoke = (id: string) => {
    const ended = state.grants.find((grant) => grant.id === id);
    state.grants = state.grants.filter((grant) => grant !== ended);
    state.clients = state.clients.map((client) => client.client_id === ended?.client_id ? { ...client, grants: client.grants - 1 } : client);
  };
  server.use(
    http.get("*/v1/ui/connector/clients", () => HttpResponse.json({ clients: state.clients })),
    http.get("*/v1/ui/connector/grants", () => HttpResponse.json({ grants: state.grants })),
    http.post("*/v1/ui/connector/clients/remove", async ({ request }) => { remove(await asked(request)); return HttpResponse.json({}); }),
    http.post("*/v1/ui/connector/revoke", async ({ request }) => { revoke(await asked(request)); return HttpResponse.json({}); }),
  );
  return { state, remove, revoke };
}

/** Holds the hub's answer to a request until the test lets it go. */
function held(path: string, apply: () => void) {
  let answer: () => void = () => undefined;
  server.use(http.post(path, async () => {
    await new Promise<void>((resolve) => { answer = resolve; });
    apply();
    return HttpResponse.json({});
  }));
  return () => act(async () => answer());
}

function setup(session = open) {
  const onSignedOut = vi.fn();
  const view = render(<Assistants session={session} onSignedOut={onSignedOut} />);
  return { onSignedOut, user: userEvent.setup(), ...view };
}

const card = (name: string) => within(screen.getByRole("region", { name }));
const own = () => card("Assistants you added");
const connected = () => card("Connected assistants");

it("lists each assistant with its callback host, date, connections and short ID", async () => {
  hub([claude, chatgpt]);
  setup();
  expect(screen.getByText("Loading the assistants you added…")).toBeVisible();
  const row = (await own().findByRole("heading", { name: "Claude" })).closest("li")!;
  expect(row).toHaveTextContent(`Added: ${formatWhen(new Date(claude.created_ms).toISOString(), "en")} cc_claude01`);
  expect(row).toHaveTextContent("Callback host: claude.ai");
  expect(row).toHaveTextContent("Active connections: 1");
  expect(within(row).getByRole("button", { name: "Remove Claude" })).toHaveAccessibleDescription(/claude\.ai/);
  expect(own().getAllByRole("heading", { level: 3 }).map((heading) => heading.textContent)).toEqual(["Claude", "ChatGPT", "Add an assistant"]);
  expect(screen.queryByText("Loading the assistants you added…")).toBeNull();
});

it("takes no focus when the lists arrive, since the person can be reading something else", async () => {
  hub([claude], [connection]);
  setup();
  expect(await own().findByRole("heading", { name: "Claude" })).toBeVisible();
  expect(await connected().findByRole("heading", { name: "Claude" })).toBeVisible();
  expect(document.body).toHaveFocus();
});

// A password change ends every connection but removes no assistant, also none that someone else added
// with the old password (ADR 050).
const review = "They stay registered when you change your password. Remove any that you do not recognise.";

it("asks the person to look through the list for as long as there is something in it", async () => {
  hub([claude], [connection]);
  const { user } = setup(closed);
  expect(await screen.findByText(review)).toBeVisible();
  expect(own().getByText(review).nextElementSibling).toBe(own().getByRole("list"));
  expect(await connected().findByRole("heading", { name: "Claude" })).toBeVisible();
  expect(connected().queryByText(review)).toBeNull();
  await user.click(own().getByRole("button", { name: "Remove Claude" }));
  await user.click(own().getByRole("button", { name: "Remove" }));
  expect(await own().findByText("You have no added assistants.")).toBeVisible();
  expect(own().queryByText(review)).toBeNull();
});

it("does not ask the person to look through a list that is loading or could not be loaded", async () => {
  server.use(http.get("*/v1/ui/connector/clients", () => new HttpResponse(null, { status: 503 })));
  setup();
  expect(own().getByText("Loading the assistants you added…")).toBeVisible();
  expect(own().queryByText(review)).toBeNull();
  expect(await own().findByRole("alert")).toBeVisible();
  expect(own().queryByText(review)).toBeNull();
});

it("shows a callback that the browser cannot read as it is, and isolates it and the name", async () => {
  const name = "\u202eevil";
  hub([{ ...claude, name, redirect_uris: ["https://claude.ai/callback", "https://\u202e"] }]);
  const { user } = setup(closed);
  const heading = await screen.findByRole("heading", { level: 3 });
  expect(heading.querySelector("bdi")).toHaveTextContent(name);
  const hosts = [...heading.closest("li")!.querySelectorAll("bdi")].find((element) => element.textContent === "claude.ai, https://\u202e");
  expect(hosts).toBeDefined();
  await user.click(own().getByRole("button", { name: `Remove ${name}` }));
  expect([...screen.getByText(/It loses access to Iris at once/).querySelectorAll("bdi")].map((element) => element.textContent)).toContain(name);
});

it("removes an assistant only after the person confirms", async () => {
  const { state } = hub([claude, chatgpt]);
  const { user } = setup();
  await user.click(await own().findByRole("button", { name: "Remove Claude" }));
  expect(screen.getByRole("group", { name: "Remove Claude cc_claude01? It loses access to Iris at once, and its client ID and secret stop working. To use it again, add it again." })).toBeVisible();
  expect(state.asked).toEqual([]);
  await user.click(own().getByRole("button", { name: "Remove" }));
  expect(await screen.findByText(/was removed/)).toHaveTextContent("Claude was removed.");
  expect(state.asked).toEqual([{ path: "/v1/ui/connector/clients/remove", body: { id: claude.client_id }, csrf: operatorSession.csrf }]);
  expect(own().queryByRole("heading", { name: "Claude" })).toBeNull();
  expect(own().getByRole("heading", { name: "ChatGPT" })).toBeVisible();
  expect(screen.getByRole("heading", { name: "Assistants you added" })).toHaveFocus();
});

it("keeps the assistant when the person declines, and a second Enter does not remove it", async () => {
  const { state } = hub([claude]);
  const { user } = setup();
  (await own().findByRole("button", { name: "Remove Claude" })).focus();
  await user.keyboard("{Enter}");
  expect(own().getByRole("button", { name: "Keep" })).toHaveFocus();
  await user.keyboard("{Enter}");
  expect(own().getByRole("button", { name: "Remove Claude" })).toHaveFocus();
  expect(state.asked).toEqual([]);
});

it("leaves focus in the form when the person went on to it during a removal", async () => {
  const { remove } = hub([claude]);
  const answer = held("*/v1/ui/connector/clients/remove", () => remove(claude.client_id));
  const { user } = setup();
  await user.click(await own().findByRole("button", { name: "Remove Claude" }));
  await user.click(own().getByRole("button", { name: "Remove" }));
  await user.type(own().getByLabelText("Callback URL"), "https://");
  await answer();
  expect(await screen.findByText(/was removed/)).toBeVisible();
  expect(own().getByLabelText("Callback URL")).toHaveFocus();
  expect(own().getByLabelText("Callback URL")).toHaveValue("https://");
});

it("treats an assistant that is already gone as removed", async () => {
  const { remove } = hub([claude]);
  const { user } = setup();
  await user.click(await own().findByRole("button", { name: "Remove Claude" }));
  remove(claude.client_id);
  server.use(http.post("*/v1/ui/connector/clients/remove", () => HttpResponse.json({}, { status: 404 })));
  await user.click(own().getByRole("button", { name: "Remove" }));
  expect(await screen.findByText(/was removed/)).toHaveTextContent("Claude was removed.");
  expect(own().getByText("You have no added assistants.")).toBeVisible();
});

it("keeps the question open so the person can try again when the hub fails", async () => {
  hub([claude]);
  server.use(http.post("*/v1/ui/connector/clients/remove", () => HttpResponse.json({}, { status: 503 })));
  const { user, onSignedOut } = setup();
  await user.click(await own().findByRole("button", { name: "Remove Claude" }));
  await user.click(own().getByRole("button", { name: "Remove" }));
  expect(await screen.findByText(/Iris could not remove/)).toHaveTextContent("Iris could not remove Claude. Try again.");
  expect(own().getByRole("button", { name: "Remove" })).toBeEnabled();
  expect(onSignedOut).not.toHaveBeenCalled();
});

it.each([401, 403])("signs out when the session has ended and the removal gets %i", async (status) => {
  hub([claude]);
  server.use(http.post("*/v1/ui/connector/clients/remove", () => HttpResponse.json({}, { status })));
  const { user, onSignedOut } = setup();
  await user.click(await own().findByRole("button", { name: "Remove Claude" }));
  server.use(http.get("*/v1/ui/session", () => new HttpResponse(null, { status: 401 })));
  await user.click(own().getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(onSignedOut).toHaveBeenCalledOnce());
});

it("is not on the page when the hub takes no new assistants and the person has none", async () => {
  const listed = vi.spyOn(accountApi, "listOwnAssistants");
  setup(closed);
  expect(await screen.findByText("No assistant is connected.")).toBeVisible();
  await act(async () => { await listed.mock.results[0]!.value; });
  expect(screen.queryByRole("region", { name: "Assistants you added" })).toBeNull();
});

it("still lists and removes what the person has when the hub takes no new assistants", async () => {
  hub([claude]);
  const { user } = setup(closed);
  await user.click(await screen.findByRole("button", { name: "Remove Claude" }));
  expect(screen.queryByRole("form", { name: "Add an assistant" })).toBeNull();
  await user.click(own().getByRole("button", { name: "Remove" }));
  // The card stays when its last row goes, so that the report can be read.
  expect(await screen.findByText(/was removed/)).toHaveTextContent("Claude was removed.");
  expect(own().getByText("You have no added assistants.")).toBeVisible();
  expect(screen.getByRole("heading", { name: "Assistants you added" })).toHaveFocus();
});

it("does not hide a list that it could not load", async () => {
  server.use(http.get("*/v1/ui/connector/clients", () => HttpResponse.json({}, { status: 503 })));
  const { user } = setup(closed);
  expect(await screen.findByRole("alert")).toHaveTextContent("Iris could not load the assistants you added.");
  hub([]);
  await user.click(own().getByRole("button", { name: "Try again" }));
  // The button went away with the alert, so focus goes to the card that the person is in.
  expect(screen.getByRole("heading", { name: "Assistants you added" })).toHaveFocus();
  expect(await own().findByText("You have no added assistants.")).toBeVisible();
  expect(screen.queryByRole("alert")).toBeNull();
});

it("loads both lists again when the person tries again in one card", async () => {
  server.use(
    http.get("*/v1/ui/connector/clients", () => HttpResponse.json({}, { status: 503 })),
    http.get("*/v1/ui/connector/grants", () => HttpResponse.json({}, { status: 503 })),
  );
  const { user } = setup();
  await waitFor(() => expect(screen.getAllByRole("alert")).toHaveLength(2));
  hub([claude], [connection]);
  await user.click(own().getByRole("button", { name: "Try again" }));
  expect(await own().findByRole("heading", { name: "Claude" })).toBeVisible();
  expect(await connected().findByRole("heading", { name: "Claude" })).toBeVisible();
  expect(screen.queryByRole("alert")).toBeNull();
});

it("takes the connections of a removed assistant off the other card", async () => {
  hub([claude, chatgpt], [connection, shared]);
  const { user } = setup();
  await connected().findByRole("heading", { name: "Claude" });
  await user.click(await own().findByRole("button", { name: "Remove Claude" }));
  await user.click(own().getByRole("button", { name: "Remove" }));
  expect(await screen.findByText(/was removed/)).toHaveTextContent("Claude was removed.");
  await waitFor(() => expect(connected().queryByRole("heading", { name: "Claude" })).toBeNull());
  expect(connected().getByRole("heading", { name: "Gemini" })).toBeVisible();
  // The person did nothing in that card, so it reports nothing.
  expect(connected().getByRole("status")).toBeEmptyDOMElement();
});

it("counts the connections again when one ends in the other card, without closing an open question", async () => {
  const { revoke } = hub([claude, chatgpt], [connection]);
  const answer = held("*/v1/ui/connector/revoke", () => revoke(connection.id));
  const { user } = setup();
  await user.click(await connected().findByRole("button", { name: "Disconnect Claude" }));
  await user.click(connected().getByRole("button", { name: "Disconnect" }));
  await user.click(await own().findByRole("button", { name: "Remove Claude" }));
  expect(own().getByText("Active connections: 1")).toBeVisible();
  const seen: string[] = [];
  const watch = new MutationObserver(() => { seen.push(screen.getByRole("region", { name: "Assistants you added" }).textContent!); });
  watch.observe(document.body, { childList: true, characterData: true, subtree: true });
  await answer();
  expect(await screen.findByText(/is no longer connected/)).toHaveTextContent("Claude is no longer connected.");
  await waitFor(() => expect(own().getAllByText("Active connections: 0")).toHaveLength(2));
  watch.disconnect();
  // The list stayed on the page, so the person lost neither the question nor their place.
  expect(seen.filter((text) => text.includes("Loading"))).toEqual([]);
  expect(own().getByRole("button", { name: "Keep" })).toHaveFocus();
});

it("moves focus to the card's heading when the row that a person is in goes away", async () => {
  const { remove } = hub([claude], [connection, shared]);
  const answer = held("*/v1/ui/connector/clients/remove", () => remove(claude.client_id));
  const { user } = setup();
  await user.click(await own().findByRole("button", { name: "Remove Claude" }));
  await user.click(own().getByRole("button", { name: "Remove" }));
  await user.click(await connected().findByRole("button", { name: "Disconnect Claude" }));
  expect(connected().getByRole("button", { name: "Keep connected" })).toHaveFocus();
  await answer();
  await waitFor(() => expect(connected().queryByRole("heading", { name: "Claude" })).toBeNull());
  expect(screen.getByRole("heading", { name: "Connected assistants" })).toHaveFocus();
});

it("shows no old list when it cannot load the change that the other card made", async () => {
  hub([claude], [connection, shared]);
  const { user } = setup();
  await user.click(await connected().findByRole("button", { name: "Disconnect Gemini" }));
  await user.click(await own().findByRole("button", { name: "Remove Claude" }));
  server.use(http.get("*/v1/ui/connector/grants", () => HttpResponse.json({}, { status: 503 })));
  await user.click(own().getByRole("button", { name: "Remove" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("Iris could not load your assistants.");
  expect(connected().queryByRole("heading", { level: 3 })).toBeNull();
  hub([], [shared]);
  await user.click(connected().getByRole("button", { name: "Try again" }));
  // The question that was open went with the old list.
  expect(await connected().findByRole("button", { name: "Disconnect Gemini" })).toBeVisible();
  expect(connected().queryByRole("group")).toBeNull();
});

it("takes back a report that no longer holds after a change in the other card", async () => {
  hub([claude], [connection]);
  server.use(http.post("*/v1/ui/connector/revoke", () => HttpResponse.json({}, { status: 503 })));
  const { user } = setup();
  await user.click(await connected().findByRole("button", { name: "Disconnect Claude" }));
  await user.click(connected().getByRole("button", { name: "Disconnect" }));
  expect(await screen.findByText(/Iris could not disconnect/)).toBeVisible();
  await user.click(own().getByRole("button", { name: "Remove Claude" }));
  await user.click(own().getByRole("button", { name: "Remove" }));
  expect(await screen.findByText(/was removed/)).toBeVisible();
  expect(await connected().findByText("No assistant is connected.")).toBeVisible();
  expect(screen.queryByText(/Iris could not disconnect/)).toBeNull();
});
