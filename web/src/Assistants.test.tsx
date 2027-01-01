import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import Assistants from "./Assistants";
import * as accountApi from "./accountApi";
import { ApiError } from "./api";
import { getSession, type AccountSession, type ConnectedAssistant } from "./accountApi";
import { formatWhen, loadLocale } from "./i18n";
import { operatorSession, server } from "./test/server";

const claude: ConnectedAssistant = {
  id: "cg_claude", client_id: "cc_claude", client_name: "Claude",
  scopes: ["iris.read", "iris.send", "iris.people", "iris.mark_read", "iris.operate", "iris.access", "iris.handoffs.read", "iris.handoffs.update", "offline_access"],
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
function revocations(status = 200, left: ConnectedAssistant[] = []) {
  const asked: { body: unknown; csrf: string | null }[] = [];
  server.use(http.post("*/v1/ui/connector/revoke", async ({ request }) => {
    asked.push({ body: await request.json(), csrf: request.headers.get("X-Iris-CSRF") });
    if (status === 200 || status === 404) grants(...left);
    return HttpResponse.json({}, { status });
  }));
  return asked;
}

it("lists each assistant with its date and what it can do", async () => {
  grants(claude, gemini);
  setup();
  expect(screen.getByText("Loading your assistants…")).toBeVisible();
  const row = within((await screen.findByRole("heading", { name: "Claude" })).closest("li")!);
  expect(row.getByText(new RegExp(`Connected: ${formatWhen(new Date(claude.created_ms).toISOString(), "en")}`))).toHaveTextContent("cg_claude");
  expect(row.getAllByRole("listitem").map((item) => item.textContent)).toEqual([
    "Read the fleet, threads and messages you can see",
    "Send messages as you where you can send",
    "Also send messages to people, not only to agents",
    "Mark messages as read",
    "Read host doctor reports, release agent claims and edit agent labels",
    "View console accounts and change other accounts’ roles and repository access",
    "Read handoffs: short notes about unfinished work, with their earlier versions",
    "Also leave and update handoffs in your name",
    "Stay connected for up to 90 days without asking you again",
  ]);
  // A scope this console does not know is still shown.
  expect(screen.getByText("iris.future")).toBeVisible();
  expect(screen.queryByText("Loading your assistants…")).toBeNull();
});

it("keeps an assistant's chosen name from reordering the text around it", async () => {
  const name = "\u202eevil";
  grants({ ...claude, client_name: name });
  const { user } = setup();
  expect((await screen.findByRole("heading", { level: 3 })).querySelector("bdi")).toHaveTextContent(name);
  await user.click(screen.getByRole("button", { name: `Disconnect ${name}` }));
  // Its name cannot reorder the ID beside it either.
  const question = screen.getByText(/It loses access to Iris at once/);
  const isolated = [...question.querySelectorAll("bdi")].find((element) => element.textContent === name);
  expect(isolated).toBeDefined();
  expect(isolated).not.toContainElement(question.querySelector("code"));
});

it("says when no assistant is connected", async () => {
  setup();
  expect(await screen.findByText("No assistant is connected.")).toBeVisible();
});

it("disconnects an assistant only after the person confirms", async () => {
  grants(claude, gemini);
  const asked = revocations(200, [gemini]);
  const { user } = setup();
  await user.click(await screen.findByRole("button", { name: "Disconnect Claude" }));
  expect(screen.getByRole("group", { name: /^Disconnect Claude cg_claude\?/ })).toBeVisible();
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
  expect(screen.getByRole("button", { name: "Disconnect Claude" })).toHaveFocus();
  expect(asked).toEqual([]);
});

it("cannot be answered twice while a disconnection is under way", async () => {
  grants(claude, gemini);
  let finish: () => void = () => undefined;
  server.use(http.post("*/v1/ui/connector/revoke", async () => {
    await new Promise<void>((resolve) => { finish = resolve; });
    grants(gemini);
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

it.each([200, 401, 403])("does nothing to the person who left the page before a revocation answers %i", async (status) => {
  grants(claude);
  let finish: () => void = () => undefined;
  server.use(http.post("*/v1/ui/connector/revoke", async () => {
    await new Promise<void>((resolve) => { finish = resolve; });
    return HttpResponse.json({}, { status });
  }));
  const { user, onSignedOut, unmount } = setup();
  await user.click(await screen.findByRole("button", { name: "Disconnect Claude" }));
  const sessionChecked = vi.spyOn(accountApi, "getSession");
  const revoked = vi.spyOn(accountApi, "revokeAssistant");
  await user.click(screen.getByRole("button", { name: "Disconnect" }));
  const answer = revoked.mock.results[0]!.value as Promise<void>;
  unmount();
  finish();
  await answer.catch(() => undefined);
  await new Promise((resolve) => setTimeout(resolve, 50));
  expect(sessionChecked).not.toHaveBeenCalled();
  expect(onSignedOut).not.toHaveBeenCalled();
});

it("ignores a refused list after the person left the page", async () => {
  let refuse: (reason: unknown) => void = () => undefined;
  vi.spyOn(accountApi, "listAssistants").mockReturnValue(new Promise((_, reject) => { refuse = reject; }));
  const { onSignedOut, unmount } = setup();
  unmount();
  await act(async () => refuse(new ApiError(401)));
  expect(onSignedOut).not.toHaveBeenCalled();
});

it("shows a newer approval of the same assistant instead of calling it disconnected", async () => {
  grants(claude);
  const { user } = setup();
  await user.click(await screen.findByRole("button", { name: "Disconnect Claude" }));
  const newer = { ...claude, id: "cg_newer", created_ms: claude.created_ms + 86_400_000 };
  revocations(404, [newer]);
  await user.click(screen.getByRole("button", { name: "Disconnect" }));
  expect(await screen.findByText(new RegExp(formatWhen(new Date(newer.created_ms).toISOString(), "en")))).toBeVisible();
  expect(screen.queryByText(/is no longer connected/)).toBeNull();
});

it("asks for another try when the hub cannot list what is left", async () => {
  grants(claude, gemini);
  const { user } = setup();
  await user.click(await screen.findByRole("button", { name: "Disconnect Claude" }));
  server.use(
    http.post("*/v1/ui/connector/revoke", () => HttpResponse.json({})),
    http.get("*/v1/ui/connector/grants", () => HttpResponse.json({}, { status: 503 })),
  );
  await user.click(screen.getByRole("button", { name: "Disconnect" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("Iris could not load your assistants.");
  expect(screen.queryByRole("heading", { name: "Gemini" })).toBeNull();
  grants(gemini);
  await user.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByText(/is no longer connected/)).toHaveTextContent("Claude is no longer connected.");
  expect(screen.getByRole("heading", { name: "Gemini" })).toBeVisible();
});

it("tells apart two approvals of one assistant", async () => {
  grants({ ...claude, id: "cg_11111111aa" }, { ...claude, id: "cg_22222222bb" });
  const { user } = setup();
  const second = (await screen.findAllByRole("button", { name: "Disconnect Claude" }))[1]!;
  expect(second).toHaveAccessibleDescription(/cg_22222222/);
  await user.click(second);
  expect(screen.getByRole("group", { name: /^Disconnect Claude cg_22222222\?/ })).toBeVisible();
});

it("leaves focus where the person moved it during a disconnection", async () => {
  grants(claude);
  let finish: () => void = () => undefined;
  server.use(http.post("*/v1/ui/connector/revoke", async () => {
    await new Promise<void>((resolve) => { finish = resolve; });
    return HttpResponse.json({});
  }));
  const { user } = setup();
  const elsewhere = document.body.appendChild(document.createElement("input"));
  await user.click(await screen.findByRole("button", { name: "Disconnect Claude" }));
  await user.click(screen.getByRole("button", { name: "Disconnect" }));
  elsewhere.focus();
  grants();
  await act(async () => finish());
  expect(await screen.findByText(/is no longer connected/)).toBeVisible();
  expect(elsewhere).toHaveFocus();
  elsewhere.remove();
});

it("moves focus from the page around the card to its heading after a disconnection", async () => {
  grants(claude);
  let finish: () => void = () => undefined;
  server.use(http.post("*/v1/ui/connector/revoke", async () => {
    await new Promise<void>((resolve) => { finish = resolve; });
    return HttpResponse.json({});
  }));
  const { user, container } = setup();
  await user.click(await screen.findByRole("button", { name: "Disconnect Claude" }));
  await user.click(screen.getByRole("button", { name: "Disconnect" }));
  // Safari focuses no button that is clicked, but what is around it.
  container.tabIndex = -1;
  act(() => container.focus());
  grants();
  await act(async () => finish());
  expect(await screen.findByText(/is no longer connected/)).toBeVisible();
  expect(screen.getByRole("heading", { name: "Connected assistants" })).toHaveFocus();
});

it("does not sign out the person who left the page during the session check", async () => {
  grants(claude);
  revocations(403);
  const { user, onSignedOut, unmount } = setup();
  await user.click(await screen.findByRole("button", { name: "Disconnect Claude" }));
  let refuse: (reason: unknown) => void = () => undefined;
  const checked = vi.spyOn(accountApi, "getSession").mockReturnValue(new Promise((_, reject) => { refuse = reject; }));
  await user.click(screen.getByRole("button", { name: "Disconnect" }));
  await waitFor(() => expect(checked).toHaveBeenCalledOnce());
  unmount();
  await act(async () => refuse(new ApiError(401)));
  expect(onSignedOut).not.toHaveBeenCalled();
});

it("claims nothing about what is left until the hub has listed it", async () => {
  grants(claude, gemini);
  const { user } = setup();
  await user.click(await screen.findByRole("button", { name: "Disconnect Claude" }));
  let list: () => void = () => undefined;
  server.use(
    http.post("*/v1/ui/connector/revoke", () => HttpResponse.json({})),
    http.get("*/v1/ui/connector/grants", async () => {
      await new Promise<void>((resolve) => { list = resolve; });
      return HttpResponse.json({ grants: [gemini] });
    }),
  );
  await user.click(screen.getByRole("button", { name: "Disconnect" }));
  expect(await screen.findByText("Loading your assistants…")).toBeVisible();
  expect(screen.queryByText("No assistant is connected.")).toBeNull();
  expect(screen.queryByText(/is no longer connected/)).toBeNull();
  expect(screen.queryByRole("button", { name: /^Disconnect/ })).toBeNull();
  await waitFor(() => { list(); expect(screen.getByRole("button", { name: "Disconnect Gemini" })).toBeEnabled(); });
  expect(screen.getByText(/is no longer connected/)).toHaveTextContent("Claude is no longer connected.");
});
