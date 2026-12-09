import { expect, test } from "@playwright/test";

const request = "C".repeat(43);
const callback = "https://claude.ai/api/mcp/auth_callback?code=issued&iss=https%3A%2F%2Firis.example%2Fmcp&state=s";

test("a person approves a connector and the browser goes back to the assistant", async ({ context, page }) => {
  const errors: string[] = [];
  page.on("pageerror", (error) => { errors.push(error.message); });
  const decisions: unknown[] = [];
  await page.routeWebSocket("**/v1/ui/watch", () => {});
  await context.route("**/v1/ui/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path === "/v1/ui/session") {
      await route.fulfill({ json: {
        account: { id: "ca_person", username: "person", display_name: "A person", ui_locale: "en", role: "member", disabled: false, correspondence_locale: "en", edit_revision: 1, auth_version: 1 },
        csrf: "iris-connect-csrf", created_ms: 1, expires_ms: 99_999_999_999_999, connectors: true,
      } });
    } else if (path === "/v1/ui/connector/request") {
      await route.fulfill({ json: { client_name: "Claude", scopes: ["iris.read", "offline_access"], expires_ms: 99_999_999_999_999 } });
    } else if (path === "/v1/ui/overview") {
      await route.fulfill({ json: { repositories: [{ id: "rp_iris", name: "iris", aliases: [], console_access: "ro" }], agents: [], claims: [], human_unread: 0 } });
    } else if (path === "/v1/ui/connector/approve") {
      decisions.push({ body: route.request().postDataJSON() as unknown, csrf: await route.request().headerValue("x-iris-csrf") });
      await route.fulfill({ json: { redirect_to: callback } });
    } else {
      await route.fulfill({ status: 404 });
    }
  });
  // The assistant's callback is outside the test; answering it proves the browser went there.
  await context.route("https://claude.ai/**", (route) => route.fulfill({ contentType: "text/html", body: "<title>assistant</title>" }));

  await page.goto(`/#/connect?request=${request}`);
  const card = page.getByRole("region", { name: "Connect an assistant" });
  await expect(card.getByText("Claude asks to use Iris as A person.")).toBeVisible();
  await expect(card.getByText("iris · Read (ro)")).toBeVisible();
  // The request value leaves the address bar once the page has read it.
  expect(new URL(page.url()).hash).toBe("");
  const approve = card.getByRole("button", { name: "Approve" });
  await expect(approve).toBeInViewport();
  await approve.click();
  await page.waitForURL(callback);
  expect(decisions).toEqual([{ body: { request }, csrf: "iris-connect-csrf" }]);
  expect(errors).toEqual([]);
});
