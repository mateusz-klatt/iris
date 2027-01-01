import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent, { type UserEvent } from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { App } from "./App";
import { loadLocale } from "./i18n";
import pl from "./locales/pl";
import { operatorSession as signedIn, server, sessionOverview } from "./test/server";
import { drainRequests } from "./test/setup";
import { sentence } from "./test/text";

// The hub reports whether it serves connectors; these tests are against one that does.
const operatorSession = { ...signedIn, connectors: true };

const request = "R".repeat(464);
const redirectURI = "https://claude.ai/api/mcp/auth_callback";
const consent = { client_name: "Claude", scopes: ["iris.read", "offline_access"], expires_ms: 9999999999999, redirect_uri: redirectURI };
const callback = `${redirectURI}?code=c&state=s&iss=https%3A%2F%2Firis.example%2Fmcp`;
const deniedCallback = `${redirectURI}?error=access_denied`;

let assign: ReturnType<typeof vi.fn>;

beforeEach(() => {
  window.history.replaceState(null, "", `/#/connect?request=${request}`);
  server.use(http.get("*/v1/ui/session", () => HttpResponse.json(operatorSession)));
  assign = vi.fn();
  // jsdom cannot navigate away; everything but assign reads the real location.
  const real = window.location;
  vi.spyOn(window, "location", "get").mockReturnValue(new Proxy({} as Location, {
    get: (_, key) => key === "assign" ? assign : Reflect.get(real, key) as unknown,
  }));
});

afterEach(async () => {
  vi.restoreAllMocks();
  await loadLocale("en");
});

function consentHandlers(decisions: unknown[] = []) {
  server.use(
    http.post("*/v1/ui/connector/request", async ({ request: r }) => {
      expect(await r.json()).toEqual({ request });
      return HttpResponse.json(consent);
    }),
    http.post("*/v1/ui/connector/:action", async ({ params, request: r }) => {
      decisions.push({ action: params.action, body: await r.json(), csrf: r.headers.get("X-Iris-CSRF") });
      return HttpResponse.json({ redirect_to: params.action === "approve" ? callback : deniedCallback });
    }),
  );
}

it("reads the request once, shows what it asks for and returns the approval to the assistant", async () => {
  const user = userEvent.setup();
  const decisions: unknown[] = [];
  consentHandlers(decisions);
  server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
    ...sessionOverview, repositories: [{ id: "rp_iris", name: "iris", aliases: [], console_access: "ro" }, { id: "rp_web", name: "web", aliases: [] }],
  })));
  render(<App connect={() => () => {}} />);
  expect(await screen.findByText(sentence("Claude asks to use Iris as Iris operator (operator)."))).toBeVisible();
  // The request leaves the address bar, so it is in neither history nor a copied link.
  expect(window.history.state).toBeNull();
  expect(document.location.hash).toBe("");
  expect(screen.getByRole("heading", { name: "Connect an assistant" })).toBeVisible();
  expect(screen.getByText("Your answer goes to claude.ai.")).toBeVisible();
  expect(screen.getByText("Read the fleet, threads and messages you can see")).toBeVisible();
  expect(screen.getByText("Stay connected for up to 90 days without asking you again")).toBeVisible();
  // Two repositories are few enough to list without asking.
  expect(screen.getByRole("heading", { name: "Repositories it can read (2)" })).toBeVisible();
  expect(screen.getByText("iris")).toBeVisible();
  expect(screen.getByText("web")).toBeVisible();
  expect(screen.getByText(/Iris cannot see or limit what the assistant does/)).toBeVisible();

  await user.click(screen.getByRole("button", { name: "Approve" }));
  await waitFor(() => expect(assign).toHaveBeenCalledWith(callback));
  expect(decisions).toEqual([{ action: "approve", body: { request, allow_send: false }, csrf: operatorSession.csrf }]);
  expect(screen.getByRole("button", { name: "Approve" })).toBeDisabled();
  expect(screen.getByRole("button", { name: "Deny" })).toBeDisabled();
});

it.each([
  ["a port", "https://assistant.example:8443/cb?x=1", "assistant.example:8443"],
  ["letters that look like another host's", "https://сlaude.ai/cb", "xn--laude-0ye.ai"],
])("shows where the answer goes for %s", async (_, uri, host) => {
  consentHandlers();
  server.use(http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, redirect_uri: uri })));
  render(<App connect={() => () => {}} />);
  expect(await screen.findByText(`Your answer goes to ${host}.`)).toBeVisible();
  expect(screen.getByRole("button", { name: "Approve" })).toBeEnabled();
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});

it("does not let a person approve a callback the browser cannot open", async () => {
  const user = userEvent.setup();
  const decisions: { action: unknown }[] = [];
  consentHandlers(decisions);
  // Cyrillic letters and a port past 65535. The address is shown as registered.
  const uri = "https://сlaude.ai:65536/cb";
  server.use(http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, redirect_uri: uri })));
  render(<App connect={() => () => {}} />);
  expect(await screen.findByText(`Your answer goes to ${uri}.`)).toBeVisible();
  const approve = screen.getByRole("button", { name: "Approve" });
  expect(approve).toBeDisabled();
  // On a hub where people cannot add assistants, only the hub's owner can fix the callback URL.
  expect(approve).toHaveAccessibleDescription("This browser cannot open that address, so you cannot approve. Ask the hub’s owner to check the assistant’s callback URL.");
  expect(screen.getByRole("alert")).toHaveTextContent("This browser cannot open that address");
  await user.click(approve);
  expect(decisions).toEqual([]);
  // Denying uses up the request without giving the assistant anything.
  expect(screen.getByRole("button", { name: "Deny" })).toBeEnabled();
});

it("names Account and the hub's owner for an unusable callback when people can add assistants", async () => {
  consentHandlers();
  const uri = "https://сlaude.ai:65536/cb";
  server.use(
    http.get("*/v1/ui/session", () => HttpResponse.json({ ...operatorSession, connector_self_register: true })),
    http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, redirect_uri: uri })),
  );
  render(<App connect={() => () => {}} />);
  const approve = await screen.findByRole("button", { name: "Approve" });
  expect(approve).toBeDisabled();
  expect(approve).toHaveAccessibleDescription("This browser cannot open that address, so you cannot approve. If you added the assistant yourself, remove it in Account and add it again with the right callback URL. If not, ask the hub’s owner to check it.");
});

it.each(["first-person", "second-person"])("identifies %s when two accounts share a display name", async (username) => {
  consentHandlers();
  server.use(http.get("*/v1/ui/session", () => HttpResponse.json({
    ...operatorSession,
    account: { ...operatorSession.account, id: `ca_${username}`, username, display_name: "Shared name" },
  })));
  render(<App connect={() => () => {}} />);
  const request = await screen.findByText(sentence(`Claude asks to use Iris as Shared name (${username}).`));
  // The display name has a <bdi> of its own inside the account's, apart from the username.
  expect(request.querySelector("bdi > bdi")?.textContent).toBe("Shared name");
});

it.each([
  ["non-web scheme", "javascript:alert(1)"],
  ["HTTP scheme", "http://claude.ai/api/mcp/auth_callback?code=c"],
  ["malformed URL", "not a url"],
  ["different origin", "https://other.example/api/mcp/auth_callback?code=c"],
  ["different pathname", "https://claude.ai/api/mcp/auth_callback/other?code=c"],
])("refuses an unsafe connector callback with a %s", async (_, target) => {
  const user = userEvent.setup();
  consentHandlers();
  server.use(http.post("*/v1/ui/connector/approve", () => HttpResponse.json({ redirect_to: target })));
  render(<App connect={() => () => {}} />);
  await user.click(await screen.findByRole("button", { name: "Approve" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("the hub returned a callback URL that is not https");
  expect(assign).not.toHaveBeenCalled();
  // The answer was recorded, so it cannot be given again from this page.
  expect(screen.getByRole("button", { name: "Approve" })).toBeDisabled();
});

it("returns a denial to the assistant and names any other scope as it is", async () => {
  const user = userEvent.setup();
  const decisions: { action: unknown }[] = [];
  consentHandlers(decisions);
  server.use(
    http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, scopes: ["iris.read", "iris.send", "iris.future"] })),
    http.get("*/v1/ui/overview", () => HttpResponse.json({ ...sessionOverview, repositories: [] })),
  );
  render(<App connect={() => () => {}} />);
  // Sending is asked for separately, and nothing is ticked for the person.
  expect(await screen.findByRole("checkbox", { name: "Send messages as you where you can send" })).not.toBeChecked();
  expect(screen.getByText("iris.future")).toBeVisible();
  expect(screen.getByText("None. Your account has no repository access yet.")).toBeVisible();
  await user.click(screen.getByRole("button", { name: "Deny" }));
  await waitFor(() => expect(assign).toHaveBeenCalledWith(deniedCallback));
  expect(decisions.map((d) => d.action)).toEqual(["deny"]);
});

it.each([true, false])("sends the person's own choice about sending when they approve: %s", async (allow) => {
  const user = userEvent.setup();
  const decisions: { body: unknown }[] = [];
  consentHandlers(decisions);
  server.use(http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, scopes: ["iris.read", "iris.send"] })));
  render(<App connect={() => () => {}} />);
  const send = await screen.findByRole("checkbox", { name: "Send messages as you where you can send" });
  if (allow) await user.click(send);
  await user.click(screen.getByRole("button", { name: "Approve" }));
  await waitFor(() => expect(assign).toHaveBeenCalledWith(callback));
  expect(decisions.map((d) => d.body)).toEqual([{ request, allow_send: allow }]);
});

it("sends mail to people only with its own tick, and only beside sending", async () => {
  const user = userEvent.setup();
  const decisions: { body: unknown }[] = [];
  consentHandlers(decisions);
  server.use(http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, scopes: ["iris.read", "iris.send", "iris.people"] })));
  render(<App connect={() => () => {}} />);
  const send = await screen.findByRole("checkbox", { name: "Send messages as you where you can send" });
  const people = screen.getByRole("checkbox", { name: "Also send messages to people, not only to agents" });
  expect(people).not.toBeChecked();
  expect(people).toBeDisabled();
  // Someone writing to themselves could take it for private.
  expect(people).toHaveAccessibleDescription("These messages are not private: everyone who can read the repository can read them. The assistant can also list the people there.");
  await user.click(send);
  expect(people).not.toBeChecked();
  await user.click(people);
  expect(people).toBeChecked();
  await user.click(send);
  expect(people).not.toBeChecked();
  await user.click(send);
  await user.click(screen.getByRole("button", { name: "Approve" }));
  await waitFor(() => expect(assign).toHaveBeenCalledWith(callback));
  expect(decisions.map((d) => d.body)).toEqual([{ request, allow_send: true, allow_people: true }]);
});

const unticked = "If you leave a box unticked, the assistant may keep asking you to connect again.";

it("warns about a box left empty until every box the assistant asks for is ticked", async () => {
  const user = userEvent.setup();
  consentHandlers();
  server.use(http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, scopes: ["iris.read", "iris.send", "iris.people", "offline_access"] })));
  render(<App connect={() => () => {}} />);
  const send = await screen.findByRole("checkbox", { name: "Send messages as you where you can send" });
  const people = screen.getByRole("checkbox", { name: "Also send messages to people, not only to agents" });
  const notice = screen.getByRole("status");
  const approve = screen.getByRole("button", { name: "Approve" });
  expect(notice).toHaveTextContent(unticked);
  expect(approve).toHaveAccessibleDescription(unticked);
  // The notice is the last thing before the decision.
  expect(notice.nextElementSibling).toContainElement(approve);
  await user.click(send);
  // Sending is ticked, but writing to people is not.
  expect(people).not.toBeChecked();
  expect(notice).toHaveTextContent(unticked);
  await user.click(people);
  expect(notice).toBeEmptyDOMElement();
  expect(approve).not.toHaveAttribute("aria-describedby");
  // Sending carries the other box with it.
  await user.click(send);
  expect(notice).toHaveTextContent(unticked);
});

it("warns about an empty sending box when that is the only one", async () => {
  const user = userEvent.setup();
  consentHandlers();
  server.use(http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, scopes: ["iris.read", "iris.send", "offline_access"] })));
  render(<App connect={() => () => {}} />);
  const send = await screen.findByRole("checkbox");
  expect(screen.getByText(unticked)).toBeVisible();
  await user.click(send);
  expect(screen.queryByText(unticked)).toBeNull();
});

it("gives neither notice when the assistant asks to read and to stay connected", async () => {
  consentHandlers();
  render(<App connect={() => () => {}} />);
  expect(await screen.findByRole("button", { name: "Approve" })).toBeVisible();
  expect(screen.getByRole("status")).toBeEmptyDOMElement();
  expect(screen.queryByText(/15 minutes/)).toBeNull();
});

it("says that a connection that does not ask to stay may ask again soon, under what it may do", async () => {
  consentHandlers();
  server.use(http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, scopes: ["iris.read"] })));
  render(<App connect={() => () => {}} />);
  const notice = await screen.findByText("The assistant did not ask to stay connected, so it may ask you again in 15 minutes.");
  expect(notice).toBeVisible();
  expect(notice.previousElementSibling).toHaveTextContent("Read the fleet, threads and messages you can see");
});

it("does not mention sending when the assistant does not ask for it", async () => {
  consentHandlers();
  render(<App connect={() => () => {}} />);
  expect(await screen.findByRole("button", { name: "Approve" })).toBeVisible();
  expect(screen.queryByRole("checkbox")).toBeNull();
});

/** The list under a heading, as its repositories' text. */
function listed(heading: string): (string | null)[] {
  const list = screen.getByRole("heading", { name: heading }).parentElement!;
  return within(list).getAllByRole("listitem", { hidden: true }).map((item) => item.textContent);
}

it("closes a long list, counts it and opens it when asked, without the account's own rw", async () => {
  const user = userEvent.setup();
  // jsdom lays nothing out, so say that the list overflows its box.
  vi.spyOn(Element.prototype, "scrollHeight", "get").mockReturnValue(900);
  consentHandlers();
  server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
    ...sessionOverview,
    repositories: Array.from({ length: 30 }, (_, index) => ({ id: `rp_${index}`, name: `project-${index}`, aliases: [], console_access: "rw" })),
  })));
  render(<App connect={() => () => {}} />);
  const heading = await screen.findByRole("heading", { name: "Repositories it can read (30)" });
  const toggle = within(heading).getByRole("button");
  const list = document.getElementById(toggle.getAttribute("aria-controls")!)!;
  expect(toggle).toHaveAttribute("aria-expanded", "false");
  expect(within(list).getByText("project-29")).not.toBeVisible();
  expect(screen.getByRole("button", { name: "Approve" })).toBeVisible();
  expect(screen.getByRole("button", { name: "Deny" })).toBeVisible();

  // The keyboard opens the list, reaches it to scroll it, and goes on to the decision.
  toggle.focus();
  await user.keyboard("{Enter}");
  expect(toggle).toHaveAttribute("aria-expanded", "true");
  expect(within(list).getByText("project-0")).toBeVisible();
  expect(within(list).getByText("project-29")).toBeVisible();
  await user.tab();
  expect(list).toHaveFocus();
  await user.tab();
  expect(screen.getByRole("button", { name: "Approve" })).toHaveFocus();
  // The assistant asks only to read, so nothing says or suggests that it could send.
  expect(screen.queryByText(/\brw\b/)).toBeNull();
  expect(screen.queryByText(/send/i)).toBeNull();

  await user.click(toggle);
  expect(toggle).toHaveAttribute("aria-expanded", "false");
  expect(list).not.toBeVisible();
});

it.each([["iris.read"], ["iris.read iris.send"]])("says once that the lists are as of now and access follows the account, for %s", async (scopes) => {
  consentHandlers();
  server.use(http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, scopes: scopes.split(" ") })));
  render(<App connect={() => () => {}} />);
  // getBy and findBy fail on a second one.
  expect(await screen.findByText("Repositories as of now. When your access changes, the assistant’s changes with it.")).toBeVisible();
});

it("shows every repository's ID, so names that only look the same differ", async () => {
  consentHandlers();
  server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
    ...sessionOverview,
    repositories: [
      { id: "rp_11111111aaaaaaaaaaaaaaaaaaaaaaaa", name: "iris", aliases: [], console_access: "ro" },
      { id: "rp_22222222aaaaaaaaaaaaaaaaaaaaaaaa", name: "ir\u200bis", aliases: [], console_access: "ro" },
      { id: "rp_33333333aaaaaaaaaaaaaaaaaaaaaaaa", name: "\u202esiri", aliases: [], console_access: "ro" },
    ],
  })));
  render(<App connect={() => () => {}} />);
  await screen.findByRole("heading", { name: "Repositories it can read (3)" });
  for (const id of ["rp_11111111", "rp_22222222", "rp_33333333"]) {
    expect(screen.getByText(id)).toBeVisible();
  }
});

it("says where repositories with the same name are and leaves the others alone", async () => {
  consentHandlers();
  server.use(http.get("*/v1/ui/overview", () => HttpResponse.json({
    ...sessionOverview,
    repositories: [
      { id: "rp_0000000000000000000000000000aaaa", name: "iris", aliases: ["local:wsl:/work/iris"], console_access: "rw" },
      { id: "rp_11111111aaaaaaaaaaaaaaaaaaaaaaaa", name: "memories", aliases: ["local:wsl:/home/a/memories", "remote:github.com/a/memories"], console_access: "rw" },
      { id: "rp_22222222aaaaaaaaaaaaaaaaaaaaaaaa", name: "memories", aliases: ["gitdir:wsl:/tmp/x/.git", "local:wsl:/tmp/x"], console_access: "ro" },
      { id: "rp_33333333aaaaaaaaaaaaaaaaaaaaaaaa", name: "memories", aliases: [], console_access: "ro" },
      { id: "rp_44444444aaaaaaaaaaaaaaaaaaaaaaaa", name: "", aliases: ["outside:wsl"], kind: "outside", host: "wsl", console_access: "ro" },
    ],
  })));
  render(<App connect={() => () => {}} />);
  await screen.findByRole("heading", { name: "Repositories it can read (5)" });
  expect(listed("Repositories it can read (5)")).toEqual([
    "iris rp_00000000",
    "memories rp_11111111 github.com/a/memories",
    "memories rp_22222222 wsl:/tmp/x",
    "memories rp_33333333 ",
    "outside git · wsl rp_44444444",
  ]);
});

it("names the repositories that sending would cover, whether or not the box is ticked", async () => {
  const user = userEvent.setup();
  consentHandlers();
  server.use(
    http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, scopes: ["iris.read", "iris.send"] })),
    http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview,
      repositories: [
        { id: "rp_11111111a", name: "memories", aliases: [], console_access: "rw" },
        { id: "rp_22222222a", name: "memories", aliases: [], console_access: "ro" },
        { id: "rp_33333333a", name: "web", aliases: [], console_access: "ro" },
      ],
    })),
  );
  render(<App connect={() => () => {}} />);
  const send = await screen.findByRole("checkbox");
  expect(send).not.toBeChecked();
  const heading = "Repositories it can send messages to if you tick the box (1)";
  // Only one of the two with this name can be sent to, so it still says which.
  expect(listed(heading)).toEqual(["memories rp_11111111 "]);
  expect(listed("Repositories it can read (3)")).toHaveLength(3);
  await user.click(send);
  expect(send).toBeChecked();
  expect(listed(heading)).toEqual(["memories rp_11111111 "]);
});

it("says that sending would cover no repository when the account can only read", async () => {
  consentHandlers();
  server.use(
    http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, scopes: ["iris.read", "iris.send"] })),
    http.get("*/v1/ui/overview", () => HttpResponse.json({
      ...sessionOverview, repositories: [{ id: "rp_iris", name: "iris", aliases: [], console_access: "ro" }],
    })),
  );
  render(<App connect={() => () => {}} />);
  expect(await screen.findByRole("heading", { name: "Repositories it can send messages to if you tick the box (0)" })).toBeVisible();
  expect(listed("Repositories it can read (1)")).toEqual(["iris rp_iris"]);
});

it("asks a signed-out person to sign in first and then shows the request", async () => {
  const user = userEvent.setup();
  consentHandlers();
  let signedIn = false;
  server.use(
    http.get("*/v1/ui/session", () => signedIn ? HttpResponse.json(operatorSession) : new HttpResponse(null, { status: 401 })),
    http.get("*/v1/ui/login", () => HttpResponse.json({ csrf: "login-challenge" })),
    http.post("*/v1/ui/login", () => { signedIn = true; return HttpResponse.json({ authenticated: true }); }),
  );
  render(<App connect={() => () => {}} />);
  await user.type(await screen.findByLabelText("Username"), "operator");
  await user.type(screen.getByLabelText("Password"), "a synthetic password");
  await user.click(screen.getByRole("button", { name: "Sign in" }));
  expect(await screen.findByText(sentence("Claude asks to use Iris as Iris operator (operator)."))).toBeVisible();
});

/** Another account. Its role, its repositories and its session token are not the operator's. */
const memberSession = {
  ...operatorSession,
  account: { ...operatorSession.account, id: "ca_member", username: "member", display_name: "Iris member", role: "member" },
  csrf: "synthetic-member-csrf",
};

const sessionOver = () => new HttpResponse(null, { status: 401 });

/** The overview of an account that can send in one repository. */
const overviewWith = (name: string) => http.get("*/v1/ui/overview", () => HttpResponse.json({
  ...sessionOverview, repositories: [{ id: `rp_${name}`, name, aliases: [], console_access: "rw" }],
}));

/** Fills in the sign-in form. From then on the hub answers for this session. */
async function signIn(user: UserEvent, session: typeof operatorSession) {
  server.use(
    http.get("*/v1/ui/session", () => HttpResponse.json(session)),
    http.get("*/v1/ui/login", () => HttpResponse.json({ csrf: "login-challenge" })),
    http.post("*/v1/ui/login", () => HttpResponse.json({ authenticated: true })),
  );
  await user.type(await screen.findByLabelText("Username"), session.account.username);
  await user.type(screen.getByLabelText("Password"), "a synthetic password");
  await user.click(screen.getByRole("button", { name: "Sign in" }));
}

const sendBox = { name: "Send messages as you where you can send" };

it.each(["Approve", "Deny"])("asks for the sign-in when %s finds the session over, and shows the next person the request anew", async (answer) => {
  const user = userEvent.setup();
  const decisions: unknown[] = [];
  consentHandlers(decisions);
  server.use(
    http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, scopes: ["iris.read", "iris.send", "iris.mark_read"] })),
    http.post(`*/v1/ui/connector/${answer.toLowerCase()}`, sessionOver, { once: true }),
    overviewWith("first"),
  );
  render(<App connect={() => () => {}} />);
  await user.click(await screen.findByRole("checkbox", sendBox));
  await user.click(screen.getByRole("checkbox", { name: "Mark messages as read" }));
  await user.click(screen.getByRole("button", { name: answer }));
  expect(await screen.findByLabelText("Username")).toBeVisible();
  expect(screen.queryByRole("heading", { name: "Connect an assistant" })).toBeNull();
  expect(screen.queryByRole("alert")).toBeNull();

  server.use(overviewWith("second"));
  await signIn(user, memberSession);
  expect(await screen.findByText(sentence("Claude asks to use Iris as Iris member (member)."))).toBeVisible();
  // Neither the repositories nor the ticks of the first account are left.
  expect(listed("Repositories it can read (1)")).toEqual(["second rp_second"]);
  expect(screen.getByRole("checkbox", sendBox)).not.toBeChecked();
  expect(screen.getByRole("checkbox", { name: "Mark messages as read" })).not.toBeChecked();
  await user.click(screen.getByRole("button", { name: "Approve" }));
  await waitFor(() => expect(assign).toHaveBeenCalledWith(callback));
  // The hub got one answer that it could take, and it is the second person's own.
  expect(decisions).toEqual([{ action: "approve", body: { request, allow_send: false }, csrf: memberSession.csrf }]);
});

it("asks for the sign-in when another tab has replaced the session", async () => {
  const user = userEvent.setup();
  consentHandlers();
  // The hub refuses a write with the old session's token as 403. Only the session tells why.
  server.use(http.post("*/v1/ui/connector/approve", () => new HttpResponse(null, { status: 403 }), { once: true }));
  render(<App connect={() => () => {}} />);
  const approve = await screen.findByRole("button", { name: "Approve" });
  server.use(http.get("*/v1/ui/session", sessionOver));
  await user.click(approve);
  await signIn(user, operatorSession);
  await user.click(await screen.findByRole("button", { name: "Approve" }));
  await waitFor(() => expect(assign).toHaveBeenCalledWith(callback));
});

it("keeps the page when the hub refuses an answer but the session holds", async () => {
  const user = userEvent.setup();
  consentHandlers();
  server.use(
    http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, scopes: ["iris.read", "iris.send"] })),
    http.post("*/v1/ui/connector/approve", () => new HttpResponse(null, { status: 403 })),
  );
  render(<App connect={() => () => {}} />);
  const send = await screen.findByRole("checkbox", sendBox);
  await user.click(send);
  await user.click(screen.getByRole("button", { name: "Approve" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("Iris could not reach the hub. Try again.");
  expect(screen.getByRole("button", { name: "Approve" })).toBeEnabled();
  expect(send).toBeChecked();
});

it.each([
  ["request", http.post("*/v1/ui/connector/request", sessionOver, { once: true })],
  ["overview", http.get("*/v1/ui/overview", sessionOver, { once: true })],
])("asks for the sign-in when the session is over before the %s has loaded, and then shows the page", async (_, over) => {
  const user = userEvent.setup();
  consentHandlers();
  server.use(over);
  render(<App connect={() => () => {}} />);
  await signIn(user, operatorSession);
  expect(await screen.findByText(sentence("Claude asks to use Iris as Iris operator (operator)."))).toBeVisible();
});

it("says that the request has expired when that happened before the person signed in again", async () => {
  const user = userEvent.setup();
  consentHandlers();
  server.use(http.post("*/v1/ui/connector/approve", sessionOver));
  render(<App connect={() => () => {}} />);
  await user.click(await screen.findByRole("button", { name: "Approve" }));
  expect(await screen.findByLabelText("Username")).toBeVisible();
  server.use(http.post("*/v1/ui/connector/request", () => new HttpResponse(null, { status: 404 })));
  await signIn(user, operatorSession);
  expect(await screen.findByRole("alert")).toHaveTextContent("This request has expired or was already answered.");
  expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
  await user.click(screen.getByRole("button", { name: "Open the console" }));
  expect(await screen.findByRole("navigation", { name: "Primary navigation" })).toBeVisible();
});

it("leaves the next person's page alone when the first one's refusal comes late", async () => {
  const user = userEvent.setup();
  consentHandlers();
  let refuse!: () => void;
  const held = new Promise<void>((resolve) => { refuse = resolve; });
  server.use(
    http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, scopes: ["iris.read", "iris.send"] })),
    http.post("*/v1/ui/connector/approve", async () => { await held; return sessionOver(); }, { once: true }),
  );
  render(<App connect={() => () => {}} />);
  await user.click(await screen.findByRole("button", { name: "Approve" }));
  // Another request has found out first that the session is over.
  act(() => { window.dispatchEvent(new Event("iris:unauthorized")); });
  await signIn(user, memberSession);
  await user.click(await screen.findByRole("checkbox", sendBox));
  refuse();
  await act(drainRequests);
  expect(screen.getByText(sentence("Claude asks to use Iris as Iris member (member)."))).toBeVisible();
  expect(screen.getByRole("checkbox", sendBox)).toBeChecked();
});

it("shows the page in the account's language", async () => {
  consentHandlers();
  server.use(http.get("*/v1/ui/session", () => HttpResponse.json({ ...operatorSession, account: { ...operatorSession.account, ui_locale: "pl", display_name: "" } })));
  render(<App connect={() => () => {}} />);
  expect(await screen.findByRole("heading", { name: pl.connect.title })).toBeVisible();
  expect(await screen.findByText(sentence(pl.connect.request.replace("{{client}}", "Claude").replace("{{account}}", "operator")))).toBeVisible();
});

it("isolates the assistant's name, so a direction control in it cannot reorder the request", async () => {
  const name = "Claude" + String.fromCodePoint(0x202e);
  server.use(http.post("*/v1/ui/connector/request", () => HttpResponse.json({ ...consent, client_name: name })));
  render(<App connect={() => () => {}} />);
  const request = await screen.findByText(sentence(`${name} asks to use Iris as Iris operator (operator).`));
  expect(request.querySelector("bdi")?.textContent).toBe(name);
});

it("says an expired request cannot be answered and opens the console instead", async () => {
  const user = userEvent.setup();
  server.use(http.post("*/v1/ui/connector/request", () => new HttpResponse(null, { status: 404 })));
  render(<App connect={() => () => {}} />);
  expect(await screen.findByRole("alert")).toHaveTextContent("This request has expired or was already answered.");
  expect(screen.queryByRole("button", { name: "Try again" })).toBeNull();
  await user.click(screen.getByRole("button", { name: "Open the console" }));
  expect(await screen.findByRole("navigation", { name: "Primary navigation" })).toBeVisible();
  expect(assign).not.toHaveBeenCalled();
});

it("retries a request that could not be loaded", async () => {
  const user = userEvent.setup();
  consentHandlers();
  let failures = 1;
  server.use(http.get("*/v1/ui/overview", () => failures-- > 0 ? new HttpResponse(null, { status: 500 }) : HttpResponse.json(sessionOverview)));
  render(<App connect={() => () => {}} />);
  expect(await screen.findByRole("alert")).toHaveTextContent("Iris could not reach the hub. Try again.");
  await user.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByText(sentence("Claude asks to use Iris as Iris operator (operator)."))).toBeVisible();
});

it("keeps the page when an answer fails and reports an answer that came too late", async () => {
  const user = userEvent.setup();
  consentHandlers();
  let status = 500;
  server.use(http.post("*/v1/ui/connector/approve", () => new HttpResponse(null, { status })));
  render(<App connect={() => () => {}} />);
  await user.click(await screen.findByRole("button", { name: "Approve" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("Iris could not reach the hub. Try again.");
  expect(screen.getByRole("button", { name: "Approve" })).toBeEnabled();
  status = 404;
  await user.click(screen.getByRole("button", { name: "Approve" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("This request has expired or was already answered.");
  expect(assign).not.toHaveBeenCalled();
});

it("ignores a request that finishes after the page is gone", async () => {
  let finish!: () => void;
  const held = new Promise<void>((resolve) => { finish = resolve; });
  server.use(http.post("*/v1/ui/connector/request", async () => { await held; return HttpResponse.json(consent); }));
  const { unmount } = render(<App connect={() => () => {}} />);
  expect(await screen.findByText("Loading the request…")).toBeVisible();
  unmount();
  finish();
  await waitFor(() => expect(screen.queryByText(sentence("Claude asks to use Iris as Iris operator (operator)."))).toBeNull());
});

it("says connectors are off and asks the hub nothing when they are", async () => {
  const user = userEvent.setup();
  const asked = vi.fn();
  server.use(
    http.get("*/v1/ui/session", () => HttpResponse.json({ ...signedIn, account: { ...signedIn.account, ui_locale: "xx" } })),
    http.post("*/v1/ui/connector/:action", () => { asked(); return HttpResponse.json(consent); }),
  );
  render(<App connect={() => () => {}} />);
  expect(await screen.findByRole("alert")).toHaveTextContent("Connectors are turned off on this hub. Its owner can turn them on with iris serve --connectors.");
  expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
  await user.click(screen.getByRole("button", { name: "Open the console" }));
  expect(await screen.findByRole("navigation", { name: "Primary navigation" })).toBeVisible();
  expect(asked).not.toHaveBeenCalled();
});

it("offers ADR 053 unticked console scopes to an operator and omits unticked flags from the request", async () => {
  const user = userEvent.setup();
  const decisions: { body: unknown }[] = [];
  consentHandlers(decisions);
  server.use(http.post("*/v1/ui/connector/request", () => HttpResponse.json({
    ...consent,
    scopes: ["iris.read", "iris.mark_read", "iris.operate", "iris.access", "offline_access"],
  })));
  render(<App connect={() => () => {}} />);
  const markRead = await screen.findByRole("checkbox", { name: "Mark messages as read" });
  const operate = screen.getByRole("checkbox", { name: "Read host doctor reports, release agent claims and edit agent labels" });
  const access = screen.getByRole("checkbox", { name: "View console accounts and change other accounts’ roles and repository access" });
  expect(markRead).not.toBeChecked();
  expect(operate).not.toBeChecked();
  expect(access).not.toBeChecked();
  expect(markRead).toHaveAccessibleDescription("Messages marked as read cannot be marked unread.");
  expect(operate).toHaveAccessibleDescription("Operator only. Released claims cannot be restored automatically; the agent must claim the path again.");
  expect(access).toHaveAccessibleDescription("Operator only. The assistant cannot change your own account’s access, and changing another account signs it out immediately.");
  const notice = screen.getByRole("status");
  expect(notice).toHaveTextContent(unticked);

  await user.click(markRead);
  expect(notice).toHaveTextContent(unticked);
  await user.click(operate);
  expect(notice).toHaveTextContent(unticked);
  await user.click(access);
  expect(notice).toBeEmptyDOMElement();

  await user.click(screen.getByRole("button", { name: "Approve" }));
  await waitFor(() => expect(assign).toHaveBeenCalledWith(callback));
  expect(decisions.map((d) => d.body)).toEqual([{
    request,
    allow_send: false,
    allow_mark_read: true,
    allow_operate: true,
    allow_access: true,
  }]);
});

it("omits ADR 053 allow flags when an operator leaves those boxes unticked", async () => {
  const user = userEvent.setup();
  const decisions: { body: unknown }[] = [];
  consentHandlers(decisions);
  server.use(http.post("*/v1/ui/connector/request", () => HttpResponse.json({
    ...consent,
    scopes: ["iris.read", "iris.mark_read", "iris.operate", "iris.access", "offline_access"],
  })));
  render(<App connect={() => () => {}} />);
  await screen.findByRole("checkbox", { name: "Mark messages as read" });
  await user.click(screen.getByRole("button", { name: "Approve" }));
  await waitFor(() => expect(assign).toHaveBeenCalledWith(callback));
  expect(decisions.map((d) => d.body)).toEqual([{ request, allow_send: false }]);
});

it("sends only the request token when denying even after ticking ADR 046 and ADR 053 scopes", async () => {
  const user = userEvent.setup();
  const decisions: { action: unknown; body: unknown }[] = [];
  consentHandlers(decisions);
  server.use(http.post("*/v1/ui/connector/request", () => HttpResponse.json({
    ...consent,
    scopes: ["iris.read", "iris.send", "iris.people", "iris.mark_read", "iris.operate", "iris.access", "offline_access"],
  })));
  render(<App connect={() => () => {}} />);
  await user.click(await screen.findByRole("checkbox", { name: "Send messages as you where you can send" }));
  await user.click(screen.getByRole("checkbox", { name: "Also send messages to people, not only to agents" }));
  await user.click(screen.getByRole("checkbox", { name: "Mark messages as read" }));
  await user.click(screen.getByRole("checkbox", { name: "Read host doctor reports, release agent claims and edit agent labels" }));
  await user.click(screen.getByRole("checkbox", { name: "View console accounts and change other accounts’ roles and repository access" }));
  await user.click(screen.getByRole("button", { name: "Deny" }));
  await waitFor(() => expect(assign).toHaveBeenCalledWith(deniedCallback));
  expect(decisions).toEqual([{ action: "deny", body: { request }, csrf: operatorSession.csrf }]);
});

it("hides operator-only ADR 053 scopes from a member while keeping iris.mark_read selectable", async () => {
  const user = userEvent.setup();
  const decisions: { body: unknown }[] = [];
  consentHandlers(decisions);
  server.use(
    http.get("*/v1/ui/session", () => HttpResponse.json({
      ...operatorSession,
      account: { ...operatorSession.account, role: "member" },
    })),
    http.post("*/v1/ui/connector/request", () => HttpResponse.json({
      ...consent,
      scopes: ["iris.read", "iris.mark_read", "iris.operate", "iris.access", "offline_access"],
    })),
  );
  render(<App connect={() => () => {}} />);
  const markRead = await screen.findByRole("checkbox", { name: "Mark messages as read" });
  expect(markRead).not.toBeChecked();
  expect(screen.queryByRole("checkbox", { name: /doctor reports/ })).toBeNull();
  expect(screen.queryByRole("checkbox", { name: /console accounts/ })).toBeNull();
  expect(screen.queryByText("iris.operate")).toBeNull();
  expect(screen.queryByText("iris.access")).toBeNull();
  const notice = screen.getByRole("status");
  expect(notice).toHaveTextContent(unticked);

  await user.click(markRead);
  expect(notice).toBeEmptyDOMElement();
  await user.click(screen.getByRole("button", { name: "Approve" }));
  await waitFor(() => expect(assign).toHaveBeenCalledWith(callback));
  expect(decisions.map((d) => d.body)).toEqual([{ request, allow_send: false, allow_mark_read: true }]);
});

it("shows no unticked warning to a member when only hidden operator-only scopes were requested", async () => {
  const user = userEvent.setup();
  const decisions: { body: unknown }[] = [];
  consentHandlers(decisions);
  server.use(
    http.get("*/v1/ui/session", () => HttpResponse.json({
      ...operatorSession,
      account: { ...operatorSession.account, role: "member" },
    })),
    http.post("*/v1/ui/connector/request", () => HttpResponse.json({
      ...consent,
      scopes: ["iris.read", "iris.operate", "iris.access", "offline_access"],
    })),
  );
  render(<App connect={() => () => {}} />);
  await screen.findByRole("button", { name: "Approve" });
  expect(screen.queryByRole("checkbox")).toBeNull();
  expect(screen.getByRole("status")).toBeEmptyDOMElement();
  await user.click(screen.getByRole("button", { name: "Approve" }));
  await waitFor(() => expect(assign).toHaveBeenCalledWith(callback));
  expect(decisions.map((d) => d.body)).toEqual([{ request, allow_send: false }]);
});

it("requests compact overview and uses server-provided place when aliases are omitted", async () => {
  const searches: string[] = [];
  consentHandlers();
  server.use(http.get("*/v1/ui/overview", ({ request: req }) => {
    searches.push(new URL(req.url).search);
    return HttpResponse.json({
      ...sessionOverview,
      repositories: [
        { id: "rp_11111111aaaaaaaaaaaaaaaaaaaaaaaa", name: "memories", alias_count: 2, place: "github.com/a/memories", console_access: "rw" },
        { id: "rp_22222222aaaaaaaaaaaaaaaaaaaaaaaa", name: "memories", alias_count: 1, place: "wsl:/tmp/x", console_access: "ro" },
        { id: "rp_33333333aaaaaaaaaaaaaaaaaaaaaaaa", name: "memories", alias_count: 0, console_access: "ro" },
      ],
    });
  }));
  render(<App connect={() => () => {}} />);
  await screen.findByRole("heading", { name: "Repositories it can read (3)" });
  expect(searches).toEqual(["?compact=1"]);
  expect(listed("Repositories it can read (3)")).toEqual([
    "memories rp_11111111 github.com/a/memories",
    "memories rp_22222222 wsl:/tmp/x",
    "memories rp_33333333 ",
  ]);
});
