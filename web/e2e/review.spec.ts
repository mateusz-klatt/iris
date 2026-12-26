import { expect, test } from "@playwright/test";

test.beforeEach(async ({ page }) => {
  let account = {
    id: "ca_operator", username: "iris-operator", display_name: "Iris operator", role: "operator", disabled: false,
    ui_locale: "en", correspondence_locale: "en", edit_revision: 1, auth_version: 1,
  };
  const csrf = "iris-operator-browser-csrf";
  await page.route("**/v1/ui/session", (route) => route.fulfill({ json: {
    account, csrf, created_ms: 1, expires_ms: 99_999_999_999_999,
  } }));
  await page.route("**/v1/ui/profile", async (route) => {
    const request = route.request();
    expect(request.method()).toBe("PATCH");
    expect(request.headers()["x-iris-csrf"]).toBe(csrf);
    const edit = request.postDataJSON() as { edit_revision: number; display_name: string; ui_locale: string; correspondence_locale: string };
    expect(edit.edit_revision).toBe(account.edit_revision);
    account = { ...account, display_name: edit.display_name, ui_locale: edit.ui_locale, correspondence_locale: edit.correspondence_locale, edit_revision: account.edit_revision + 1 };
    await route.fulfill({ json: { account } });
  });
});

// The review before a send lists every recipient, the subject and the rendered body. On a phone
// it must fit the screen, with long names and a wide code block, and only its button sends.
test("the review before a send fits a phone and sends only on Send", async ({ page }) => {
  const sent: unknown[] = [];
  await page.route("**/v1/ui/overview**", (route) =>
    route.fulfill({
      json: {
        repositories: [{ id: "rp_iris", name: "iris", aliases: [], console_access: "rw" }],
        agents: [
          {
            id: "ag_claude",
            name: "claude-host",
            client: "claude",
            host: "local",
            repository_id: "rp_iris",
            worktree: "/work/iris",
            branch: "main",
            state: "active",
            last_seen: "2026-11-08T10:00:00Z",
            unread: 0,
          },
          {
            id: "ag_codex",
            name: "codex-a-rather-long-agent-name-on-another-host",
            client: "codex",
            host: "another-host",
            repository_id: "rp_iris",
            worktree: "/work/iris",
            branch: "main",
            state: "active",
            last_seen: "2026-11-08T10:00:00Z",
            unread: 0,
          },
        ],
        claims: [],
        human_unread: 0,
      },
    }),
  );
  await page.route("**/v1/ui/doctor", (route) => route.fulfill({ json: { hosts: [] } }));
  await page.routeWebSocket("**/v1/ui/watch", () => {});
  await page.route("**/v1/ui/deliveries**", (route) => route.fulfill({ json: { messages: [], more: false, window_s: 604800, wait_s: 900 } }));
  await page.route("**/v1/ui/threads**", (route) => route.fulfill({ json: { threads: [] } }));
  await page.route("**/v1/ui/messages", async (route) => {
    sent.push(route.request().postDataJSON());
    await route.fulfill({ status: 204 });
  });

  await page.goto("/");
  await page.getByRole("button", { name: "+ New message", exact: true }).click();
  const compose = page.locator("#compose");
  const search = compose.getByRole("searchbox", { name: "Find recipients" });
  await search.fill("another-host");
  await compose.getByRole("checkbox", { name: /codex-a-rather-long/ }).check();
  await search.clear();
  await expect(compose.getByRole("checkbox", { name: /codex-a-rather-long/ })).toBeChecked();
  await expect(compose.getByRole("checkbox", { name: /claude-host/ })).not.toBeChecked();
  await compose.getByRole("button", { name: "Select all shown", exact: true }).click();
  await expect(compose.getByRole("checkbox", { name: /claude-host/ })).toBeChecked();
  await expect(compose.getByRole("checkbox", { name: /^human/ })).not.toBeChecked();
  await expect(compose.getByText("Selected 2 (maximum 100)")).toBeVisible();
  await compose.getByRole("checkbox", { name: /^human/ }).check();
  await expect(compose.getByText("Selected 3 (maximum 100)")).toBeVisible();
  await compose.getByRole("textbox", { name: "Subject", exact: true }).fill("Rollout");
  const editor = compose.getByRole("textbox", { name: "Message", exact: true });
  await editor.fill("Ready?");
  await editor.evaluate((element: HTMLTextAreaElement) => element.setSelectionRange(0, 6));
  await compose.getByRole("button", { name: "Bold", exact: true }).click();
  await expect(editor).toHaveValue("**Ready?**");
  await expect(editor).toBeFocused();
  await editor.fill("**Ready?**\n\n```\nmake test && make check-all && go test -race ./internal/store/... ./internal/hub/...\n```");

  const width = page.viewportSize()?.width ?? 0;
  if (width >= 900) {
    const preview = compose.getByRole("region", { name: "Preview", exact: true });
    await expect(preview.locator("strong")).toHaveText("Ready?");
    await expect(compose.getByRole("button", { name: "Preview", exact: true })).toHaveCount(0);
    const editorBox = (await editor.boundingBox())!;
    const previewBox = (await preview.boundingBox())!;
    expect(editorBox.x + editorBox.width).toBeLessThanOrEqual(previewBox.x + 1);
  } else {
    await compose.getByRole("button", { name: "Preview", exact: true }).click();
    await expect(compose.getByRole("region", { name: "Preview", exact: true }).locator("strong")).toHaveText("Ready?");
    await compose.getByRole("button", { name: "Edit", exact: true }).click();
  }

  await compose.getByRole("button", { name: "Review", exact: true }).click();
  const review = compose.getByRole("region", { name: "Check before sending", exact: true });
  await expect(review.getByRole("listitem")).toHaveText(["codex-a-rather-long-agent-name-on-another-host (ag_codex)", "claude-host (ag_claude)", "human"]);
  await expect(review).toContainText("Sessions receiving this message: 2.");
  await expect(review.locator("strong")).toHaveText("Ready?");
  expect(sent).toHaveLength(0);

  // The code block is a tab stop only where it has to scroll, which it does on a phone.
  const code = review.locator("pre");
  const scrolls = await code.evaluate((element) => element.scrollWidth > element.clientWidth);
  if (width < 900) expect(scrolls).toBe(true);
  if (scrolls) {
    await code.focus();
    await expect(code).toBeFocused();
  } else {
    await expect(code).not.toHaveAttribute("tabindex");
  }

  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
  expect(overflow).toBeLessThanOrEqual(0);
  const box = await review.boundingBox();
  expect(box).not.toBeNull();
  expect((box?.x ?? 0) + (box?.width ?? 0)).toBeLessThanOrEqual(page.viewportSize()?.width ?? 0);

  await review.getByRole("button", { name: "Send", exact: true }).click();
  await expect(page.getByText("Sent.")).toBeVisible();
  expect(sent).toHaveLength(1);
  expect(sent[0]).toMatchObject({ to: ["ag_codex", "ag_claude", "human"] });
});
