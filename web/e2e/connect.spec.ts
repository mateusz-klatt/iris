import { expect, test as base, type APIRequestContext, type Page } from "@playwright/test";
import { execFile, spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { once } from "node:events";
import { mkdir } from "node:fs/promises";
import { dirname, resolve } from "node:path";
import { createInterface } from "node:readline";
import { promisify } from "node:util";

const callback = "https://claude.ai/api/mcp/auth_callback";
const password = "correct synthetic password";
const verifier = "v".repeat(43);
type Hub = { origin: string; clientID: string };
const test = base.extend<{ hub: Hub }>({
  hub: async ({ context }, runWithHub, info) => {
    // The assistant's callback is the only external service in the flow.
    await context.route(`${callback}**`, (route) => route.fulfill({ contentType: "text/html", body: "<title>assistant</title>" }));
    const root = resolve("..");
    const binary = info.outputPath(process.platform === "win32" ? "connector-hub.exe" : "connector-hub");
    await mkdir(dirname(binary), { recursive: true });
    await promisify(execFile)("go", ["test", "-c", "-tags=playwright", "-o", binary, "./internal/hub"], {
      cwd: root,
      env: { ...process.env, CGO_ENABLED: "0" },
    });
    const hub = spawn(binary, ["-test.run", "^TestServeConnectorPlaywright$"], { cwd: root });
    const closed = once(hub, "close");
    try {
      const output = createInterface({ input: hub.stdout });
      for await (const line of output) {
        const [prefix, origin, clientID] = line.split(" ");
        if (prefix === "IRIS_CONNECT" && origin && clientID) {
          await runWithHub({ origin, clientID });
          return;
        }
      }
      throw new Error("The disposable connector hub did not start");
    } finally {
      hub.stdin.end();
      await closed;
    }
  },
});

test.use({ ignoreHTTPSErrors: true, trace: "off" });

/** The address to which an assistant sends the browser when it connects. */
function authorizeURL(hub: Hub, scope: string): string {
  const issuer = `${hub.origin}/mcp`;
  const authorize = new URL(`${issuer}/authorize`);
  authorize.search = new URLSearchParams({
    client_id: hub.clientID,
    redirect_uri: callback,
    response_type: "code",
    code_challenge_method: "S256",
    code_challenge: createHash("sha256").update(verifier).digest("base64url"),
    resource: issuer,
    scope,
    state: "browser-test",
  }).toString();
  return authorize.toString();
}

async function signIn(page: Page) {
  await page.getByLabel("Username", { exact: true }).fill("person");
  await page.getByLabel("Password", { exact: true }).fill(password);
  await page.getByRole("button", { name: "Sign in", exact: true }).click();
}

/** Asks for the scope as an assistant would, signs in and returns the consent card. */
async function openConsent(page: Page, request: APIRequestContext, hub: Hub, scope: string) {
  const response = await request.get(authorizeURL(hub, scope), { maxRedirects: 0 });
  expect(response.status()).toBe(302);
  const location = response.headers().location;
  if (!location) throw new Error("Authorize did not send the browser to the console");
  expect(new URL(location).origin).toBe(hub.origin);
  expect(new URL(location).hash.startsWith("#/connect?request=")).toBe(true);

  await page.goto(location);
  await signIn(page);
  const card = page.getByRole("region", { name: "Connect an assistant" });
  await expect(card).toBeVisible();
  await expect(card.getByText("Claude asks to use Iris as A person (person).")).toBeVisible();
  expect(new URL(page.url()).hash).toBe("");
  return { issuer: `${hub.origin}/mcp`, card };
}

test("a person approves a connector and the browser goes back to the assistant", async ({ page, request, hub }) => {
  const errors: string[] = [];
  page.on("pageerror", (error) => { errors.push(error.message); });

  const { issuer, card } = await openConsent(page, request, hub, "iris.read offline_access");
  // Thirty repositories start closed, so the decision is in view.
  const approve = card.getByRole("button", { name: "Approve" });
  await expect(approve).toBeInViewport();
  const toggle = card.getByRole("button", { name: "Repositories it can read (30)" });
  const list = card.getByRole("list", { name: "Repositories it can read" });
  await expect(list).toBeHidden();
  // The keyboard opens the list and Tab reaches it. It scrolls by itself, so it stays short.
  await toggle.press("Enter");
  await expect(list).toBeVisible();
  await page.keyboard.press("Tab");
  await expect(list).toBeFocused();
  await expect(list.getByRole("listitem")).toHaveCount(30);
  expect(await list.evaluate((element) => element.scrollHeight > element.clientHeight)).toBe(true);
  await approve.click();
  await expect(page).toHaveTitle("assistant");
  const returned = new URL(page.url());
  expect(returned.origin + returned.pathname).toBe(callback);
  expect(returned.searchParams.get("iss")).toBe(issuer);
  expect(returned.searchParams.get("state")).toBe("browser-test");
  expect(Boolean(returned.searchParams.get("code"))).toBe(true);
  expect(errors).toEqual([]);
});

test("a person adds an assistant, which connects with the secret on the page until the person removes it", async ({ page, request, hub }) => {
  const errors: string[] = [];
  page.on("pageerror", (error) => { errors.push(error.message); });
  const issuer = `${hub.origin}/mcp`;

  await page.goto(`${hub.origin}/#/account`);
  await signIn(page);
  const card = page.getByRole("region", { name: "Assistants you added" });
  await expect(card.getByText("You have no added assistants.", { exact: true })).toBeVisible();
  const form = card.getByRole("form", { name: "Add an assistant" });
  // The callback URL of Claude is known, so the person need not enter it.
  await form.getByLabel("Assistant", { exact: true }).selectOption("Claude");
  await form.getByLabel("Name in Iris", { exact: true }).fill("My Claude");
  await form.getByLabel("Current password", { exact: true }).fill(password);
  await form.getByRole("button", { name: "Add assistant", exact: true }).click();
  const issued = card.getByRole("group", { name: "My Claude was added" });
  const value = (label: string) => issued.locator(`dt:text-is("${label}") + dd code`).innerText();
  expect(await value("Server URL")).toBe(issuer);
  const credentials = { client_id: await value("Client ID"), client_secret: await value("Client secret") };
  // The long values stay inside the page, on a phone and right to left too.
  for (const direction of ["ltr", "rtl"]) {
    await page.evaluate((value) => { document.documentElement.dir = value; }, direction);
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= document.documentElement.clientWidth), direction).toBe(true);
  }
  await issued.getByRole("button", { name: "Done", exact: true }).click();
  await expect(page.getByText(credentials.client_secret)).toHaveCount(0);

  // The assistant sends the browser to Iris, where the person is signed in already.
  await page.goto(authorizeURL({ ...hub, clientID: credentials.client_id }, "iris.read iris.handoffs.read iris.handoffs.update offline_access"));
  const consent = page.getByRole("region", { name: "Connect an assistant" });
  await expect(consent.getByText("My Claude asks to use Iris as A person (person).")).toBeVisible();
  // The person lets it read handoffs, but not write them. Its tokens then carry only that.
  const updates = consent.getByRole("checkbox", { name: "Also leave and update handoffs in your name" });
  await expect(updates).toBeDisabled();
  await consent.getByRole("checkbox", { name: "Read handoffs: short notes about unfinished work, with their earlier versions" }).check();
  await expect(updates).toBeEnabled();
  await expect(updates).not.toBeChecked();
  await consent.getByRole("button", { name: "Approve" }).click();
  await expect(page).toHaveTitle("assistant");
  const token = (fields: Record<string, string>) => request.post(`${issuer}/token`, { form: { ...credentials, ...fields } });
  const connected = await token({
    grant_type: "authorization_code", code: new URL(page.url()).searchParams.get("code")!, code_verifier: verifier, redirect_uri: callback, resource: issuer,
  });
  expect(connected.status()).toBe(200);
  const { refresh_token: refresh, scope } = await connected.json() as { refresh_token: string; scope: string };
  expect(scope).toBe("iris.read iris.handoffs.read offline_access");

  await page.goto(`${hub.origin}/#/account`);
  await expect(card.getByText("Active connections: 1", { exact: true })).toBeVisible();
  await card.getByRole("button", { name: "Remove My Claude", exact: true }).click();
  await card.getByRole("button", { name: "Remove", exact: true }).click();
  await expect(card.getByText("My Claude was removed.", { exact: true })).toBeVisible();
  expect((await token({ grant_type: "refresh_token", refresh_token: refresh })).status()).toBe(401);
  expect(errors).toEqual([]);
});

test("the sending and handoff choices stand beside their text", async ({ page, request, hub }) => {
  const { card } = await openConsent(page, request, hub, "iris.read iris.send iris.people iris.handoffs.read iris.handoffs.update offline_access");
  // Each box stands at the start of its line, beside its text, on a phone and right to left too.
  const viewport = page.viewportSize()!;
  for (const direction of ["ltr", "rtl"]) {
    await page.evaluate((value) => { document.documentElement.dir = value; }, direction);
    for (const width of [viewport.width, 375]) {
      await page.setViewportSize({ width, height: viewport.height });
      for (const name of [
        "Send messages as you where you can send",
        "Also send messages to people, not only to agents",
        "Read handoffs: short notes about unfinished work, with their earlier versions",
        "Also leave and update handoffs in your name",
      ]) {
        const box = (await card.getByRole("checkbox", { name }).boundingBox())!;
        const text = (await card.getByText(name, { exact: true }).boundingBox())!;
        expect(box.width).toBeLessThanOrEqual(24);
        expect(direction === "ltr" ? box.x + box.width <= text.x : text.x + text.width <= box.x).toBe(true);
        const middle = box.y + box.height / 2;
        expect(middle > text.y && middle < text.y + text.height).toBe(true);
      }
    }
  }
});
