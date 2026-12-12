import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import Assistants from "./Assistants";
import { getSession, type AccountSession, type ConnectedAssistant } from "./accountApi";
import { formatWhen, loadLocale } from "./i18n";
import { operatorSession, server } from "./test/server";

const claude: ConnectedAssistant = {
  id: "cg_claude", client_id: "cc_claude", client_name: "Claude", scopes: ["iris.read", "iris.send", "iris.people", "offline_access"],
  resource: "https://iris.example.test/mcp", created_ms: Date.UTC(2026, 11, 12, 9, 30),
};
const gemini: ConnectedAssistant = { ...claude, id: "cg_gemini", client_id: "cc_gemini", client_name: "Gemini", scopes: ["iris.read", "iris.future"] };

let session: AccountSession;

beforeEach(async () => {
  await loadLocale("en");
  session = await getSession();
});

afterEach(() => { vi.restoreAllMocks(); });

function grants(...list: ConnectedAssistant[]) {
  server.use(http.get("*/v1/ui/connector/grants", () => HttpResponse.json({ grants: list })));
}

function setup() {
  const onSignedOut = vi.fn();
  const view = render(<Assistants session={session} onSignedOut={onSignedOut} />);
  return { onSignedOut, user: userEvent.setup(), ...view };
}

/** Answers revocations with a status and records what each one asked for. */
function revocations(status = 200) {
  const asked: { body: unknown; csrf: string | null }[] = [];
  server.use(http.post("*/v1/ui/connector/revoke", async ({ request }) => {
    asked.push({ body: await request.json(), csrf: request.headers.get("X-Iris-CSRF") });
    return HttpResponse.json({}, { status });
  }));
  return asked;
}

it("lists each assistant with its date and what it can do", async () => {
  grants(claude, gemini);
  setup();
  expect(screen.getByText("Loading your assistants…")).toBeVisible();
  const row = within((await screen.findByRole("heading", { name: "Claude" })).closest("li")!);
  expect(row.getByText(`Connected: ${formatWhen(new Date(claude.created_ms).toISOString(), "en")}`)).toBeVisible();
  expect(row.getAllByRole("listitem").map((item) => item.textContent)).toEqual([
    "Read the fleet, threads and messages you can see",
    "Send messages as you where you can send",
    "Also send messages to people, not only to agents",
    "Stay connected for up to 90 days without asking you again",
  ]);
  // A scope this console does not know is still shown.
  expect(screen.getByText("iris.future")).toBeVisible();
  expect(screen.queryByText("Loading your assistants…")).toBeNull();
});

it("keeps an assistant's chosen name from reordering the text around it", async () => {
  const name = "‮evil";
  grants({ ...claude, client_name: name });
  const { user } = setup();
  expect((await screen.findByRole("heading", { level: 3 })).querySelector("bdi")).toHaveTextContent(name);
  await user.click(screen.getByRole("button", { name: `Disconnect ${name}` }));
  expect(screen.getByText(/It loses access to Iris at once/).querySelector("bdi")).toHaveTextContent(name);
});

it("says when no assistant is connected", async () => {
  setup();
  expect(await screen.findByText("No assistant is connected.")).toBeVisible();
});

it("disconnects an assistant only after the person confirms", async () => {
  grants(claude, gemini);
  const asked = revocations();
  const { user } = setup();
  await user.click(await screen.findByRole("button", { name: "Disconnect Claude" }));
  expect(screen.getByRole("group", { name: /^Disconnect Claude\?/ })).toBeVisible();
  expect(asked).toEqual([]);
  await user.click(screen.getByRole("button", { name: "Disconnect" }));
  expect(await screen.findByText(/is no longer connected/)).toHaveTextContent("Claude is no longer connected.");
  expect(asked).toEqual([{ body: { id: "cg_claude" }, csrf: operatorSession.csrf }]);
  expect(screen.queryByRole("heading", { name: "Claude" })).toBeNull();
  expect(screen.getByRole("heading", { name: "Gemini" })).toBeVisible();
  expect(screen.getByRole("heading", { name: "Connected assistants" })).toHaveFocus();
});

it("keeps the assistant when the person declines, and a second Enter does not disconnect it", async () => {
  grants(claude);
  const asked = revocations();
  const { user } = setup();
  (await screen.findByRole("button", { name: "Disconnect Claude" })).focus();
  await user.keyboard("{Enter}");
  expect(screen.getByRole("button", { name: "Keep connected" })).toHaveFocus();
  await user.keyboard("{Enter}");
  expect(screen.getByRole("button", { name: "Disconnect Claude" })).toBeVisible();
  expect(screen.getByRole("heading", { name: "Connected assistants" })).toHaveFocus();
  expect(asked).toEqual([]);
});

it("cannot be answered twice while a disconnection is under way", async () => {
  grants(claude, gemini);
  let finish: () => void = () => undefined;
  server.use(http.post("*/v1/ui/connector/revoke", async () => {
    await new Promise<void>((resolve) => { finish = resolve; });
    return HttpResponse.json({});
  }));
  const { user } = setup();
  await user.click(await screen.findByRole("button", { name: "Disconnect Claude" }));
  await user.click(screen.getByRole("button", { name: "Disconnect" }));
  expect(screen.getByRole("button", { name: "Disconnect" })).toBeDisabled();
  expect(screen.getByRole("button", { name: "Keep connected" })).toBeDisabled();
  expect(screen.getByRole("button", { name: "Disconnect Gemini" })).toBeDisabled();
  await act(async () => finish());
  expect(await screen.findByText(/is no longer connected/)).toBeVisible();
  expect(screen.getByRole("button", { name: "Disconnect Gemini" })).toBeEnabled();
});

it("treats an assistant that is already gone as disconnected", async () => {
  grants(claude);
  revocations(404);
  const { user } = setup();
  await user.click(await screen.findByRole("button", { name: "Disconnect Claude" }));
  await user.click(screen.getByRole("button", { name: "Disconnect" }));
  expect(await screen.findByText(/is no longer connected/)).toBeVisible();
  expect(screen.getByText("No assistant is connected.")).toBeVisible();
});

it.each([
  ["the hub fails", () => HttpResponse.json({}, { status: 503 })],
  ["the hub cannot be reached", () => HttpResponse.error()],
  ["the hub refuses a session that is still valid", () => HttpResponse.json({}, { status: 403 })],
])("keeps the question open so the person can try again when %s", async (_, answer) => {
  grants(claude);
  server.use(http.post("*/v1/ui/connector/revoke", answer));
  const { user, onSignedOut } = setup();
  await user.click(await screen.findByRole("button", { name: "Disconnect Claude" }));
  await user.click(screen.getByRole("button", { name: "Disconnect" }));
  expect(await screen.findByText(/Iris could not disconnect/)).toHaveTextContent("Iris could not disconnect Claude. Try again.");
  expect(screen.getByRole("button", { name: "Disconnect" })).toBeEnabled();
  expect(onSignedOut).not.toHaveBeenCalled();
});

it.each([401, 403])("signs out when the session has ended and the revocation gets %i", async (status) => {
  grants(claude);
  revocations(status);
  const { user, onSignedOut } = setup();
  await screen.findByRole("heading", { name: "Claude" });
  server.use(http.get("*/v1/ui/session", () => new HttpResponse(null, { status: 401 })));
  await user.click(screen.getByRole("button", { name: "Disconnect Claude" }));
  await user.click(screen.getByRole("button", { name: "Disconnect" }));
  await waitFor(() => expect(onSignedOut).toHaveBeenCalledOnce());
});

it("does not sign the person out when the session check itself fails", async () => {
  grants(claude);
  revocations(403);
  const { user, onSignedOut } = setup();
  await screen.findByRole("heading", { name: "Claude" });
  server.use(http.get("*/v1/ui/session", () => HttpResponse.error()));
  await user.click(screen.getByRole("button", { name: "Disconnect Claude" }));
  await user.click(screen.getByRole("button", { name: "Disconnect" }));
  expect(await screen.findByText(/Iris could not disconnect/)).toBeVisible();
  expect(onSignedOut).not.toHaveBeenCalled();
});

it("offers another try when the list cannot be loaded", async () => {
  server.use(http.get("*/v1/ui/connector/grants", () => HttpResponse.json({}, { status: 503 })));
  const { user, onSignedOut } = setup();
  expect(await screen.findByRole("alert")).toHaveTextContent("Iris could not load your assistants.");
  expect(screen.queryByText("No assistant is connected.")).toBeNull();
  grants(claude);
  await user.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByRole("heading", { name: "Claude" })).toBeVisible();
  expect(screen.queryByRole("alert")).toBeNull();
  expect(onSignedOut).not.toHaveBeenCalled();
});

it("signs out when the list is refused because the session ended", async () => {
  server.use(http.get("*/v1/ui/connector/grants", () => new HttpResponse(null, { status: 401 })));
  const { onSignedOut } = setup();
  await waitFor(() => expect(onSignedOut).toHaveBeenCalledOnce());
  expect(screen.queryByRole("alert")).toBeNull();
});

it("finishes quietly when the person leaves the page during a disconnection", async () => {
  grants(claude);
  let finish: () => void = () => undefined;
  const answered = vi.fn();
  server.use(http.post("*/v1/ui/connector/revoke", async () => {
    await new Promise<void>((resolve) => { finish = resolve; });
    answered();
    return HttpResponse.json({});
  }));
  const { user, onSignedOut, unmount } = setup();
  await user.click(await screen.findByRole("button", { name: "Disconnect Claude" }));
  await user.click(screen.getByRole("button", { name: "Disconnect" }));
  unmount();
  await act(async () => finish());
  await waitFor(() => expect(answered).toHaveBeenCalledOnce());
  await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
  expect(onSignedOut).not.toHaveBeenCalled();
});

it("ignores a list that arrives after the person left the page", async () => {
  server.use(http.get("*/v1/ui/connector/grants", () => new HttpResponse(null, { status: 401 })));
  const { onSignedOut, unmount } = setup();
  unmount();
  await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
  expect(onSignedOut).not.toHaveBeenCalled();
});
