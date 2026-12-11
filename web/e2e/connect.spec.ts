import { expect, test as base } from "@playwright/test";
import { execFile, spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { once } from "node:events";
import { mkdir } from "node:fs/promises";
import { dirname, resolve } from "node:path";
import { createInterface } from "node:readline";
import { promisify } from "node:util";

const callback = "https://claude.ai/api/mcp/auth_callback";
const test = base.extend<{ hub: { origin: string; clientID: string } }>({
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

test("a person approves a connector and the browser goes back to the assistant", async ({ page, request, hub }) => {
  const errors: string[] = [];
  page.on("pageerror", (error) => { errors.push(error.message); });

  const issuer = `${hub.origin}/mcp`;
  const authorize = new URL(`${issuer}/authorize`);
  authorize.search = new URLSearchParams({
    client_id: hub.clientID,
    redirect_uri: callback,
    response_type: "code",
    code_challenge_method: "S256",
    code_challenge: createHash("sha256").update("v".repeat(43)).digest("base64url"),
    resource: issuer,
    state: "browser-test",
  }).toString();
  const response = await request.get(authorize.toString(), { maxRedirects: 0 });
  expect(response.status()).toBe(302);
  const location = response.headers().location;
  if (!location) throw new Error("Authorize did not send the browser to the console");
  expect(new URL(location).origin).toBe(hub.origin);
  expect(new URL(location).hash.startsWith("#/connect?request=")).toBe(true);

  await page.goto(location);
  await page.getByLabel("Username", { exact: true }).fill("person");
  await page.getByLabel("Password", { exact: true }).fill("correct synthetic password");
  await page.getByRole("button", { name: "Sign in", exact: true }).click();
  const card = page.getByRole("region", { name: "Connect an assistant" });
  await expect(card).toBeVisible();
  await expect(card.getByText("Claude asks to use Iris as A person (person).")).toBeVisible();
  const repository = card.getByText("iris", { exact: true });
  await expect(repository).toBeVisible();
  // The keyboard closes and opens the list.
  const toggle = card.locator("summary", { hasText: "Repositories it can read (1)" });
  await toggle.press("Enter");
  await expect(repository).toBeHidden();
  await toggle.press("Enter");
  await expect(repository).toBeVisible();
  expect(new URL(page.url()).hash).toBe("");
  const approve = card.getByRole("button", { name: "Approve" });
  await expect(approve).toBeInViewport();
  await approve.click();
  await expect(page).toHaveTitle("assistant");
  const returned = new URL(page.url());
  expect(returned.origin + returned.pathname).toBe(callback);
  expect(returned.searchParams.get("iss")).toBe(issuer);
  expect(returned.searchParams.get("state")).toBe("browser-test");
  expect(Boolean(returned.searchParams.get("code"))).toBe(true);
  expect(errors).toEqual([]);
});
