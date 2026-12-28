import { expect, test, type Page, type WebSocketRoute } from "@playwright/test";
import type { Overview } from "../src/api";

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

const silentCodex = {
  client: "codex",
  version: "0.9.0",
  status: "silent",
  detail: "No hook has arrived since install.",
  last_hook_at: "",
};

async function serve(page: Page, overview: object, clients: object[], messages: object[] = [], onWatch: (socket: WebSocketRoute) => void = () => {}) {
  await page.routeWebSocket("**/v1/ui/watch", onWatch);
  await page.route("**/v1/ui/overview**", (route) => route.fulfill({ json: overview }));
  await page.route("**/v1/ui/doctor", (route) =>
    route.fulfill({ json: { hosts: [{ host: "laptop", checked_at: new Date().toISOString(), clients }] } }),
  );
  await page.route("**/v1/ui/threads**", (route) => route.fulfill({ json: { threads: [] } }));
  await page.route("**/v1/ui/deliveries**", (route) =>
    route.fulfill({ json: { messages, more: false, window_s: 604800, wait_s: 900 } }),
  );
}

async function expectLayoutToFit(page: Page) {
  const layout = await page.evaluate(() => {
    const visible = (element: HTMLElement) => element.getClientRects().length > 0;
    const panels = [...document.querySelectorAll<HTMLElement>(".panel")].filter(visible);
    // Tables may scroll inside a panel, but the panel and the page stay bounded.
    const cut = panels.filter((panel) => {
      const tables = [...panel.querySelectorAll<HTMLElement>(":scope > table")];
      const scrolls = tables.every((table) => getComputedStyle(table).overflowX === "auto");
      return panel.scrollWidth > panel.clientWidth + 1 && !(tables.length > 0 && scrolls);
    });
    const overlaps = [...document.querySelectorAll<HTMLElement>(".host-report .message-row")].filter(visible).filter((row) => {
      const status = row.querySelector(".status")!.getBoundingClientRect();
      const detail = row.querySelector("p")!.getBoundingClientRect();
      return status.right > detail.left && status.left < detail.right && status.bottom > detail.top && status.top < detail.bottom;
    });
    return {
      width: document.documentElement.clientWidth,
      page: document.documentElement.scrollWidth,
      cut: cut.map((panel) => panel.querySelector("h1, h2")?.textContent),
      overlaps: overlaps.length,
      clippedDeliveryRows: [...document.querySelectorAll<HTMLElement>("#delivery-problems .message-row")].filter(visible)
        .filter((row) => {
          const panel = row.closest(".panel")!.getBoundingClientRect();
          const bounds = row.getBoundingClientRect();
          return row.scrollWidth > row.clientWidth + 1 || bounds.right > panel.right + 1 || bounds.left < panel.left - 1;
        }).length,
      clippedDeliveryRecipients: [...document.querySelectorAll<HTMLElement>("#delivery-problems li li")].filter(visible)
        .filter((recipient) => recipient.scrollWidth > recipient.clientWidth + 1).length,
      clippedThreadRows: [...document.querySelectorAll<HTMLElement>(".thread-row")].filter(visible)
        .filter((row) => {
          const list = row.closest(".mailbox-list")!.getBoundingClientRect();
          const bounds = row.getBoundingClientRect();
          return row.scrollWidth > row.clientWidth + 1 || bounds.right > list.right + 1 || bounds.left < list.left - 1;
        }).length,
    };
  });
  expect(layout.page).toBeLessThanOrEqual(layout.width);
  expect(layout.cut).toEqual([]);
  expect(layout.overlaps).toBe(0);
  expect(layout.clippedDeliveryRows).toBe(0);
  expect(layout.clippedDeliveryRecipients).toBe(0);
  expect(layout.clippedThreadRows).toBe(0);
}

test("waits for the first session beside a silent client", async ({ page }) => {
  await serve(page, { repositories: [], agents: [], claims: [], human_unread: 0 }, [silentCodex]);

  await page.goto("/");

  await expect(page.getByRole("status")).toHaveText("Waiting for the first session.");
  await expect(page.getByText("No hook has arrived since install.")).toBeVisible();
  await expect(page.getByText("Cause:")).toBeVisible();
});

test("mail alerts pair by message ID across watch refreshes", async ({ page }) => {
  const overview: Overview = {
    repositories: [{ id: "rp_iris", name: "iris", aliases: [] }],
    agents: [{ id: "ag_peer", name: "codex-peer", client: "codex", host: "local", repository_id: "rp_iris",
      worktree: "/iris", branch: "main", state: "active", last_seen: "2026-11-09T10:00:00Z", unread: 0 }],
    claims: [],
    human_unread: 0,
    unread_to_you: 0,
  };
  let watch: WebSocketRoute;
  await serve(page, overview, [], [], (socket) => { watch = socket; });
  await page.goto("/");
  await expect(page.getByRole("heading", { name: "My messages" })).toBeVisible();
  await expect(page.locator(".stream-status")).toHaveClass(/stream-live/);

  overview.human_unread = 1;
  overview.unread_to_you = 1;
  overview.newest_mail = { id: "ms_first", thread_id: "ms_thread", sender: "human" };
  overview.newest_to_you = { id: "ms_first", thread_id: "ms_thread", repository_id: "rp_iris",
    sender_account_id: "ca_anna", sender_username: "anna", sender_display_name: "Anna" };
  watch!.send(JSON.stringify({ kind: "changed", cursor: 1 }));
  const alert = page.getByRole("status");
  await expect(alert).toContainText("human wrote");
  watch!.send(JSON.stringify({ kind: "mail_to_you", cursor: 1 }));
  await expect(alert).toContainText("To you: Anna wrote");
  await expect(alert).not.toContainText("human wrote");
  const open = alert.getByRole("button", { name: "Open the conversation" });
  await expect(open).toHaveCount(1);

  overview.human_unread = 2;
  overview.newest_mail = { id: "ms_reply", thread_id: "ms_thread", sender: "codex-peer" };
  watch!.send(JSON.stringify({ kind: "person_mail", cursor: 2 }));
  await expect(alert).toContainText("codex-peer wrote");
  await expect(alert).toContainText("To you: Anna wrote");
  await expect(open).toHaveCount(2);

  // The notice is a box of its own above the heading, and each sentence has its button beside it,
  // or right below it on a phone.
  const box = (await alert.boundingBox())!;
  const heading = (await page.getByRole("heading", { name: "My messages" }).boundingBox())!;
  expect(heading.y - (box.y + box.height)).toBeGreaterThanOrEqual(16);
  await expect(alert).toHaveCSS("border-top-style", "solid");
  let end = box.y;
  for (const index of [0, 1]) {
    const sentence = (await alert.locator("p").nth(index).boundingBox())!;
    const button = (await open.nth(index).boundingBox())!;
    for (const part of [sentence, button]) {
      expect(part.x).toBeGreaterThan(box.x);
      expect(part.x + part.width).toBeLessThan(box.x + box.width);
      expect(part.y).toBeGreaterThan(end);
      expect(part.y + part.height).toBeLessThan(box.y + box.height);
    }
    if (page.viewportSize()!.width > 700) {
      expect(button.x).toBeGreaterThanOrEqual(sentence.x + sentence.width);
      expect(Math.abs(button.y + button.height / 2 - (sentence.y + sentence.height / 2))).toBeLessThanOrEqual(1);
    } else {
      expect(button.y).toBeGreaterThanOrEqual(sentence.y + sentence.height);
    }
    end = button.y + button.height;
    await expect(open.nth(index)).toHaveCSS("border-top-color", "rgb(63, 58, 117)");
    await expect(open.nth(index)).toHaveCSS("background-color", "rgb(255, 255, 255)");
  }
});

test("delivery rows keep their subject and time inside the screen without button chrome", async ({ page }) => {
  const subject = "Review delivery to claude-home-iris-latency-20261107-224019: src/application/portfolio/a_rather_long_module_name.py";
  await serve(page, { repositories: [], agents: [], claims: [], human_unread: 0 }, [silentCodex], [{
    id: "ms_delivery",
    thread_id: "ms_delivery",
    subject,
    created_at: "2026-11-08T09:00:00Z",
    recipients: [{ name: "claude-home-iris-latency-20261107-224019", state: "pending", reason: "unreachable", execution: "lost" }],
  }, {
    id: "ms_second",
    thread_id: "ms_second",
    subject: "Second message",
    created_at: "2026-11-08T08:00:00Z",
    recipients: [{ name: "codex-desk", state: "pending", reason: "waiting", execution: "active" }],
  }]);
  await page.route("**/v1/ui/threads/ms_delivery", (route) => route.fulfill({ json: {
    id: "ms_delivery",
    messages: [{ id: "ms_delivery", sender: "human", subject, body: "Delivery is still waiting.", created_at: "2026-11-08T09:00:00Z", recipients: [{ name: "claude-home-iris-latency-20261107-224019", state: "pending" }] }],
  } }));
  await page.goto("/");
  await page.getByRole("navigation").getByRole("button", { name: /^My messages/ }).click();
  await page.getByRole("region", { name: "Delivery problems" }).locator("summary").click();
  const row = page.getByRole("region", { name: "Delivery problems" }).getByRole("button").first();
  await expect(row).toBeVisible();
  await expect(row).toHaveAccessibleName(new RegExp(`Open thread: ${subject}$`));

  const rowBounds = (await row.boundingBox())!;
  const viewportWidth = page.viewportSize()!.width;
  for (const element of [row, row.locator("strong"), row.locator("time"), row.locator("small")]) {
    const bounds = (await element.boundingBox())!;
    expect(bounds.width).toBeGreaterThan(0);
    expect(bounds.x).toBeGreaterThanOrEqual(rowBounds.x);
    expect(bounds.x + bounds.width).toBeLessThanOrEqual(rowBounds.x + rowBounds.width);
    expect(bounds.x).toBeGreaterThanOrEqual(0);
    expect(bounds.x + bounds.width).toBeLessThanOrEqual(viewportWidth);
    expect(bounds.y).toBeGreaterThanOrEqual(rowBounds.y);
    expect(bounds.y + bounds.height).toBeLessThanOrEqual(rowBounds.y + rowBounds.height);
  }

  await expect(row).toHaveCSS("appearance", "none");
  await expect(row).toHaveCSS("background-color", "rgba(0, 0, 0, 0)");
  await expect(row).toHaveCSS("border-top-style", "none");
  await expect(row).toHaveCSS("border-right-style", "none");
  await expect(row).toHaveCSS("border-bottom-style", "none");
  await expect(row).toHaveCSS("border-left-style", "none");
  await expect(row).toHaveCSS("text-align", "start");
  await row.hover();
  await expect(row).toHaveCSS("background-color", "rgb(250, 250, 254)");

  // The line between two messages runs below the recipients of the first one, not above them.
  const items = page.locator("#delivery-problems .message-list > li");
  await expect(items).toHaveCount(2);
  await expect(items.first()).toHaveCSS("border-bottom-style", "solid");
  await expect(items.first()).toHaveCSS("border-bottom-width", "1px");
  await expect(items.first()).toHaveCSS("border-bottom-color", "rgb(217, 219, 234)");
  await expect(items.last()).toHaveCSS("border-bottom-style", "none");
  const first = (await items.first().boundingBox())!;
  const recipient = (await items.first().getByText("no live session (lost)").boundingBox())!;
  expect(recipient.y).toBeGreaterThanOrEqual(rowBounds.y + rowBounds.height);
  expect(recipient.y + recipient.height).toBeLessThan(first.y + first.height);
  expect((await items.last().boundingBox())!.y).toBeGreaterThanOrEqual(first.y + first.height);

  // Establish keyboard modality before focus; macOS WebKit's Tab order depends on OS settings.
  await page.keyboard.press("Tab");
  await row.focus();
  await expect(row).toBeFocused();
  expect(await row.evaluate((button) => button.matches(":focus-visible"))).toBe(true);
  await expect(row).toHaveCSS("outline-style", "solid");
  await expect(row).toHaveCSS("outline-width", "3px");
  await expect(row).toHaveCSS("outline-color", "rgb(109, 40, 217)");
  await expect(row).toHaveCSS("outline-offset", "-5px");
  await row.click();
  await expect(page.getByRole("heading", { name: subject, exact: true })).toBeFocused();
  await page.getByRole("button", { name: "Back to threads", exact: true }).click();
  await expect(row).toBeFocused();
});

// A busy hub, with the long names, paths and causes production has, fits the screen: nothing
// is cut off, a table wider than its panel scrolls inside it, and a status never runs into
// its detail.
test("a busy hub fits the screen", async ({ page }) => {
  const long = "claude-home-iris-latency-20261107-224019";
  const repositories = Array.from({ length: 4 }, (_, i) => ({
    id: `rp_${i}`,
    name: `repository-${i}`,
    console_access: "rw",
    claim_auto_scope: i === 0 ? "worktree" : "repository",
    aliases: [`gitdir:holzera:/mnt/d/projects/repository-${i}/.git`, `local:home:/home/someone/projects/repository-${i}-wt-a-long-worktree-name`],
  }));
  const agents = Array.from({ length: 6 }, (_, i) => ({
    id: `ag_${i}`,
    name: `${long}-${i}`,
    client: "claude",
    host: "laptop",
    repository_id: "rp_0",
    worktree: "/repo",
    branch: "feat/a-branch-with-a-long-name",
    state: "active",
    last_seen: "2026-11-08T09:00:00Z",
    unread: 0,
  }));
  const claims = Array.from({ length: 6 }, (_, i) => ({
    fence: i + 1,
    repository_id: "rp_0",
    path: `src/application/portfolio/a_rather_long_module_name_${i}.py`,
    kind: "exact",
    holder: `${long}-${i}`,
    origin: "auto",
    expires_at: "2026-11-08T10:57:00Z",
    worktree_path: `/home/someone/projects/repository-0-wt-a-long-worktree-name-${i}`,
    branch: `feat/a-branch-with-a-long-name-${i}`,
    effective_scope: "worktree",
  }));
  const slow = {
    client: "claude",
    version: "2.1.319 (Claude Code)",
    status: "slow",
    detail: "70 shell reconciliations ran past their budget (1s, or 300ms for a hub on this machine) in 24 h, so those commands' changes went unclaimed",
    last_hook_at: "",
  };
  const resources = [
    { resource: "home/free" },
    {
      resource: `home/${"a-long-name-of-a-shared-resource-".repeat(2)}`.slice(0, 64),
      fence: 7,
      holder: long,
      holder_label: "A label that an agent chose for itself",
      repository_id: "rp_0",
      host: "a-computer-with-a-long-name",
      expires_at: "2026-11-08T10:57:00Z",
      waiting: 12,
    },
  ];
  await serve(page, { repositories, agents, claims, resources, human_unread: 0 }, [slow, silentCodex]);
  const subject = `Review delivery to ${long}: src/application/portfolio/a_rather_long_module_name.py`;
  await page.route("**/v1/ui/deliveries**", (route) => route.fulfill({ json: {
    window_s: 604800,
    wait_s: 900,
    more: false,
    messages: [{
      id: "ms_delivery",
      thread_id: "ms_delivery",
      subject,
      created_at: "2026-11-08T09:00:00Z",
      recipients: [
        { name: long, state: "pending", reason: "unreachable", execution: "lost" },
        { name: `${long}-waiting`, state: "pending", reason: "waiting", execution: "active" },
      ],
    }],
  } }));

  await page.goto("/");
  await expect(page.getByRole("heading", { name: "My messages", exact: true })).toBeVisible();
  const deliveries = page.getByRole("region", { name: "Delivery problems" });
  await deliveries.locator("summary").click();
  await expect(deliveries.getByRole("button").filter({ hasText: subject })).toBeVisible();
  await expect(deliveries).toContainText(`${long}: no live session (lost)`);
  await expect(deliveries).toContainText(`${long}-waiting: not accepted after 15 minutes`);
  await expectLayoutToFit(page);

  const navigation = page.getByRole("navigation");
  await navigation.getByRole("button", { name: /^Fleet/ }).click();
  await expect(page.getByRole("heading", { name: "Fleet", exact: true })).toBeVisible();
  await expect(page.getByRole("table", { name: "Repositories" }).getByText("Worktree-scoped", { exact: true })).toBeVisible();
  await page.getByText("Technical details", { exact: true }).first().click();
  await expect(page.getByText(repositories[0]!.aliases[0]!, { exact: true })).toBeVisible();
  await expectLayoutToFit(page);
  if ((page.viewportSize()?.width ?? 0) <= 900) {
    const columns = await page.locator(".content-grid > .panel").evaluateAll((panels) =>
      new Set(panels.map((panel) => Math.round(panel.getBoundingClientRect().left))).size,
    );
    expect(columns).toBe(1);
  }

  await navigation.getByRole("button", { name: /^Claims/ }).click();
  await expect(page.getByText(claims[0]!.path, { exact: true })).toBeVisible();
  await expect(page.getByRole("article", { name: "Shared resources" })).toContainText(resources[1]!.resource);
  await expect(page.locator(".claims-panel .claim-row").first()).toContainText(`Worktree ${claims[0]!.worktree_path} · Branch ${claims[0]!.branch} · Applies in this worktree`);
  await expectLayoutToFit(page);

  await navigation.getByRole("button", { name: "Diagnostics", exact: true }).click();
  await expect(page.getByText(slow.detail)).toBeVisible();
  await expectLayoutToFit(page);
});

test("quiet settings stay inside the viewport and leave no gap under the top bar", async ({ page }) => {
  await serve(page, {
    repositories: [{ id: "rp_iris", name: "iris", aliases: [], console_access: "rw" }],
    agents: [{
      id: "ag_claude",
      name: "claude-host",
      client: "claude",
      host: "local",
      repository_id: "rp_iris",
      worktree: "/work/iris",
      branch: "main",
      state: "active",
      last_seen: new Date().toISOString(),
      hook_seen: new Date(Date.now() - 40 * 60_000).toISOString(),
      unread: 0,
    }],
    claims: [],
    human_unread: 0,
  }, []);
  await page.goto("/#/messages");
  await expect(page.getByRole("heading", { name: "My messages", exact: true })).toBeVisible();
  const fleet = page.getByRole("navigation").getByRole("button", { name: /^Fleet\s*1$/ });
  await expect(fleet).toBeVisible();
  await expect(fleet).not.toContainText(/quiet/i);
  await expect(page.getByRole("navigation")).not.toContainText(/quiet/i);

  const measure = () => page.evaluate(() => {
    const header = document.querySelector("header.topbar")!.getBoundingClientRect();
    const workspace = document.querySelector(".console-workspace")!.getBoundingClientRect();
    const panel = document.querySelector(".quiet-settings-panel")?.getBoundingClientRect() ?? null;
    return {
      gap: workspace.top - header.bottom,
      width: document.documentElement.clientWidth,
      height: window.innerHeight,
      panel: panel === null ? null : { left: panel.left, right: panel.right, top: panel.top, bottom: panel.bottom },
    };
  });
  const sizes = [page.viewportSize()!, { width: 768, height: 900 }, { width: 1024, height: 900 }, { width: 1440, height: 900 }];
  const directions = ["ltr", "rtl"] as const;

  for (const dir of directions) {
    await page.evaluate((next) => { document.documentElement.dir = next; }, dir);
    for (const size of sizes) {
      await page.setViewportSize(size);
      const box = await measure();
      expect(Math.abs(box.gap)).toBeLessThanOrEqual(1);
      expect(box.panel).toBeNull();
    }
  }

  await fleet.click();
  await expect(page.getByRole("heading", { name: "Fleet", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "Quiet (1)", exact: true })).toBeVisible();
  await expect(page.getByRole("navigation")).not.toContainText(/quiet/i);
  await page.getByRole("button", { name: "Quiet settings" }).click();
  await expect(page.getByRole("columnheader", { name: "Session activity" })).toBeVisible();
  await expect(page.getByText("Quiet for 40 min")).toBeVisible();

  for (const dir of directions) {
    await page.evaluate((next) => { document.documentElement.dir = next; }, dir);
    for (const size of sizes) {
      await page.setViewportSize(size);
      const box = await measure();
      expect(Math.abs(box.gap)).toBeLessThanOrEqual(1);
      expect(box.panel).not.toBeNull();
      expect(box.panel!.left).toBeGreaterThanOrEqual(-1);
      expect(box.panel!.right).toBeLessThanOrEqual(box.width + 1);
      expect(box.panel!.top).toBeGreaterThanOrEqual(-1);
      expect(box.panel!.bottom).toBeLessThanOrEqual(box.height + 1);
    }
  }
});

test("mailbox navigation opens the reader, returns focus, and separates team activity", async ({ page }) => {
  const agents = [{ id: "ag_claude", name: "claude-laptop", client: "claude", host: "laptop", repository_id: "rp_iris", worktree: "/work/iris", branch: "main", state: "active", last_seen: new Date().toISOString(), unread: 0 }];
  await serve(page, { repositories: [{ id: "rp_iris", name: "iris", aliases: [], console_access: "rw" }], agents, claims: [], human_unread: 1 }, []);
  const queries: URL[] = [];
  const myThread = { id: "ms_human", subject: "Ready for your review: src/application/portfolio/a_rather_long_module_name.py", participants: ["claude-laptop-iris-latency-20261107-224019", "human"], count: 1, last_at: "2026-11-08T10:00:00Z", unread: 1 };
  const teamThread = { id: "ms_team", subject: "Review handoff between agents", participants: ["claude-laptop", "codex-desk"], count: 3, last_at: "2026-11-08T09:00:00Z", unread: 0 };
  const additionalThreads = Array.from({ length: 48 }, (_, index) => ({ ...teamThread, id: `ms_extra_${index}`, subject: `Additional conversation ${index}` }));
  await page.route("**/v1/ui/threads**", async (route) => {
    const url = new URL(route.request().url());
    if (url.pathname.endsWith("/read")) { await route.fulfill({ json: { read: 0 } }); return; }
    if (url.pathname === "/v1/ui/threads/ms_human") {
      const body = ["Please review the local inbox preview.", ...Array.from({ length: 24 }, (_, index) => `Review detail ${index + 1}: the conversation can be longer than the screen while you read and prepare your response.`)].join("\n\n");
      await route.fulfill({ json: { id: myThread.id, messages: [{ id: myThread.id, sender: "claude-laptop", repository_id: "rp_iris", recipients: [{ name: "human", state: "pending" }], subject: myThread.subject, body, created_at: myThread.last_at }] } });
      return;
    }
    queries.push(url);
    await route.fulfill({ json: { threads: url.searchParams.get("agent") === "human" ? [myThread] : [myThread, teamThread, ...additionalThreads] } });
  });
  await page.goto("/");
  const navigation = page.getByRole("navigation");
  const mine = navigation.getByRole("button", { name: /^My messages/ });
  await expect(mine).toHaveAttribute("aria-current", "page");
  const row = page.getByRole("button", { name: /Open thread: Ready for your review/ });
  await expect(row).toBeVisible();
  // Mail is the first task: a complete conversation row is visible without scrolling.
  const firstRow = (await row.boundingBox())!;
  expect(firstRow.y + firstRow.height).toBeLessThanOrEqual(page.viewportSize()!.height);
  await expectLayoutToFit(page);
  expect(queries.at(-1)?.searchParams.get("agent")).toBe("human");
  await expect(page.getByRole("button", { name: /Open thread: Review handoff/ })).toHaveCount(0);
  await row.focus();
  await page.keyboard.press("Enter");

  const title = page.locator("#thread-title");
  await expect(title).toHaveText(myThread.subject);
  await expect(title).toBeFocused();
  await expect(page.getByText("Please review the local inbox preview.", { exact: true })).toBeVisible();
  // The reader's text buttons have no frame or grey face of the browser's own.
  for (const button of [
    page.getByRole("button", { name: "Copy thread link", exact: true }),
    page.getByRole("button", { name: /^Copy message link/ }).first(),
  ]) {
    await expect(button).toHaveCSS("border-top-style", "none");
    await expect(button).toHaveCSS("background-color", "rgba(0, 0, 0, 0)");
    expect((await button.boundingBox())!.height).toBeGreaterThanOrEqual(44);
  }
  if ((page.viewportSize()?.width ?? 0) < 700) {
    await expect(page.locator(".mailbox-list")).toBeHidden();
    await expect(page.locator(".mail-filters")).toBeHidden();
    await expect(page.locator(".console-stats")).toBeHidden();
    await expect(page.locator(".console-heading")).toBeHidden();
    await expect(page.locator(".thread-reader textarea")).toHaveCSS("font-size", "16px");
  } else {
    await expect(page.locator(".mailbox-list")).toBeVisible();
    await expect(row).toHaveAttribute("aria-current", "true");
    const listBox = await page.locator(".mailbox-list").boundingBox();
    const readerBox = await page.locator(".thread-reader").boundingBox();
    expect(listBox).not.toBeNull();
    expect(readerBox).not.toBeNull();
    expect((listBox?.x ?? 0) + (listBox?.width ?? 0)).toBeLessThanOrEqual((readerBox?.x ?? 0) + 1);
  }
  await expectLayoutToFit(page);
  // Back stays reachable after reading a long conversation, including on a phone.
  await page.locator(".thread-reader textarea").scrollIntoViewIfNeeded();
  await expect(page.getByRole("button", { name: "Back to threads", exact: true })).toBeInViewport();
  // A reader kept in page memory must not hide the heading of another view.
  await navigation.getByRole("button", { name: /^Fleet/ }).click();
  await expect(page.getByRole("heading", { name: "Fleet", exact: true })).toBeVisible();
  await page.getByRole("button", { name: "+ New message", exact: true }).click();
  await expect(page.getByRole("heading", { name: "New message", level: 1, exact: true })).toBeVisible();
  await mine.click();
  await row.click();
  await expect(title).toHaveText(myThread.subject);
  await page.locator(".thread-reader").getByRole("button", { name: "Back to threads", exact: true }).click();
  await expect(page.locator(".thread-reader")).toHaveCount(0);
  await expect(row).toBeVisible();
  await expect(row).toBeFocused();
  await expect(row).toBeInViewport();
  await expect(page.locator(".mail-filters")).toBeVisible();

  await navigation.getByRole("button", { name: "All activity", exact: true }).click();
  await expect(page.getByRole("heading", { name: "All activity", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: /Open thread: Review handoff/ })).toBeVisible();
  expect(queries.at(-1)?.searchParams.has("agent")).toBe(false);
  await expectLayoutToFit(page);
  if (page.viewportSize()!.width >= 1101) {
    // Long lists scroll inside the mailbox; offscreen accessibility labels must
    // not leave thousands of pixels of empty page below it.
    expect(await page.evaluate(() => document.documentElement.scrollHeight)).toBeLessThanOrEqual(page.viewportSize()!.height);
  }
  await mine.click();
  await expect(page.getByRole("button", { name: /Open thread: Review handoff/ })).toHaveCount(0);
  await expect(mine).toHaveAttribute("aria-current", "page");
});

test("a long conversation title never covers the reply editor while scrolling", async ({ page }) => {
  const subject = "A long but valid subject for the review. ".repeat(24).trim();
  const agents = [{ id: "ag_claude", name: "claude-laptop", client: "claude", host: "laptop", repository_id: "rp_iris", worktree: "/work/iris", branch: "main", state: "active", last_seen: new Date().toISOString(), unread: 0 }];
  await serve(page, { repositories: [], agents, claims: [], human_unread: 0 }, []);
  await page.route("**/v1/ui/threads**", (route) => {
    const detail = { id: "ms_long", messages: [{ id: "ms_long", sender: "claude-laptop", recipients: [{ name: "human", state: "acked" }], subject, body: "A detailed update that needs a response.\n\n".repeat(30), created_at: "2026-11-08T10:00:00Z" }] };
    return route.fulfill({ json: new URL(route.request().url()).pathname.endsWith("ms_long") ? detail : { threads: [{ id: "ms_long", subject, participants: ["claude-laptop", "human"], count: 1, last_at: "2026-11-08T10:00:00Z", unread: 0 }] } });
  });
  await page.goto("/");
  const row = page.locator(".thread-row");
  await expect(row).toBeVisible();
  const rowBounds = (await row.boundingBox())!;
  expect(rowBounds.y + rowBounds.height).toBeLessThanOrEqual(page.viewportSize()!.height);
  await row.click();
  await expect(page.locator("#thread-title")).toHaveText(subject);
  const editor = page.locator(".thread-reader textarea");
  await editor.scrollIntoViewIfNeeded();
  await expect(page.getByRole("button", { name: "Back to threads", exact: true })).toBeInViewport();
  // Visibility alone misses an opaque sticky heading laid on top of the editor.
  expect(await editor.evaluate((element) => {
    const bounds = element.getBoundingClientRect();
    return document.elementFromPoint(bounds.x + bounds.width / 2, bounds.y + bounds.height / 2) === element;
  })).toBe(true);
  await editor.fill("My reply remains reachable.");
  await expect(editor).toHaveValue("My reply remains reachable.");
  await expectLayoutToFit(page);
});

test("URL hash preserves filters and thread across reload, Back, and Forward without auto-acknowledging", async ({ page }) => {
  const agents = [
    { id: "ag_claude", name: "claude-laptop", client: "claude", host: "laptop", repository_id: "rp_iris", worktree: "/work/iris", branch: "main", state: "active", last_seen: new Date().toISOString(), unread: 0 },
    { id: "ag_old", name: "codex-old", client: "codex", host: "desk", repository_id: "rp_iris", worktree: "/work/iris", branch: "old", state: "ended", last_seen: new Date().toISOString(), unread: 0 },
  ];
  const reads: string[] = [];
  let acked = false;
  await serve(page, { repositories: [{ id: "rp_iris", name: "iris", aliases: [], console_access: "rw" }], agents, claims: [], human_unread: 1 }, []);
  const myThread = { id: "ms_human", subject: "URL state thread", participants: ["claude-laptop", "human"], count: 1, last_at: "2026-11-08T10:00:00Z", unread: 1 };
  await page.route("**/v1/ui/threads**", async (route) => {
    const url = new URL(route.request().url());
    if (route.request().method() === "POST" && url.pathname.endsWith("/read/ms_human")) {
      reads.push(url.pathname);
      acked = true;
      await route.fulfill({ json: { read: 1 } });
      return;
    }
    if (url.pathname === "/v1/ui/threads/ms_human") {
      await route.fulfill({
        json: {
          id: "ms_human",
          high_water_message_id: "ms_human",
          messages: [{
            id: "ms_human",
            sender: "claude-laptop",
            repository_id: "rp_iris",
            recipients: [{ name: "human", state: acked ? "acked" : "pending" }],
            subject: myThread.subject,
            body: "Restored thread body.",
            created_at: myThread.last_at,
          }],
        },
      });
      return;
    }
    await route.fulfill({ json: { threads: [myThread] } });
  });

  await page.goto("/");
  await page.getByRole("button", { name: "All activity", exact: true }).click();
  await page.locator("#iris-mail-repository").selectOption("rp_iris");
  await page.locator("#iris-mail-show-inactive").check();
  await page.locator("#iris-mail-agent").selectOption("codex-old");
  await expect(page).toHaveURL(/#\/activity\?repository_id=rp_iris&agent=codex-old&inactive=1$/);

  const row = page.getByRole("button", { name: /Open thread: URL state thread/ });
  await row.click();
  await expect(page.locator("#thread-title")).toHaveText("URL state thread");
  await expect(page).toHaveURL(/#\/activity\/thread\/ms_human\?repository_id=rp_iris&agent=codex-old&inactive=1$/);
  await expect.poll(() => reads.length).toBe(1);

  // Explicit open creates a history entry; Back returns focus to the same list row, and Forward reopens without reading.
  await page.getByRole("button", { name: "Back to threads", exact: true }).click();
  await expect(page).toHaveURL(/#\/activity\?repository_id=rp_iris&agent=codex-old&inactive=1$/);
  await expect(row).toBeFocused();

  acked = false;
  reads.length = 0;
  await page.goBack();
  await expect(page.locator("#thread-title")).toHaveText("URL state thread");
  expect(reads).toHaveLength(0);
  await expect(page.getByRole("button", { name: "Mark as read", exact: true })).toBeVisible();

  await page.goForward();
  await expect(page).toHaveURL(/#\/activity\?repository_id=rp_iris&agent=codex-old&inactive=1$/);
  await expect(row).toBeFocused();

  // Reloading a direct thread address shows unread state without auto-acknowledging until Mark as read is clicked.
  await row.click();
  await expect.poll(() => reads.length).toBe(1);
  acked = false;
  reads.length = 0;
  await page.reload();
  await expect(page.locator("#thread-title")).toHaveText("URL state thread");
  await expect(page.locator("#iris-mail-repository")).toHaveValue("rp_iris");
  await expect(page.locator("#iris-mail-agent")).toHaveValue("codex-old");
  await expect(page.locator("#iris-mail-show-inactive")).toBeChecked();
  expect(reads).toHaveLength(0);
  await expect(page.locator(".thread-unread-state")).toHaveText("1 unread");
  await page.getByRole("button", { name: "Mark as read", exact: true }).click();
  await expect.poll(() => reads.length).toBe(1);
  await expect(page.getByRole("button", { name: "Mark as read", exact: true })).toHaveCount(0);
  await expectLayoutToFit(page);

  await page.getByRole("button", { name: "Back to threads", exact: true }).click();
  await expect(page).toHaveURL(/#\/activity\?repository_id=rp_iris&agent=codex-old&inactive=1$/);

  // Search filter also round-trips in the URL hash across reload.
  await page.locator("#iris-mail-search").fill("state");
  await page.getByRole("button", { name: "Search", exact: true }).click();
  await expect(page).toHaveURL(/#\/activity\?repository_id=rp_iris&agent=codex-old&q=state&inactive=1$/);
  await page.reload();
  await expect(page.locator("#iris-mail-search")).toHaveValue("state");
});

test("thread search shows best match snippet, switches to relevance sort, and scrolls to and marks the matched message", async ({ page }) => {
  await serve(page, {
    repositories: [{ id: "rp_iris", name: "iris", aliases: [], console_access: "rw" }],
    agents: [{ id: "ag_claude", name: "claude-laptop", client: "claude", host: "laptop", repository_id: "rp_iris", worktree: "/work/iris", branch: "main", state: "active", last_seen: new Date().toISOString(), unread: 0 }],
    claims: [],
    human_unread: 1,
  }, []);
  const fillerMessages = Array.from({ length: 12 }, (_, index) => ({
    id: `ms_fill_${index}`,
    sender: "claude-laptop",
    repository_id: "rp_iris",
    recipients: [{ name: "human", state: "pending" }],
    subject: "Release decision",
    body: `Background message ${index}.\n\n${"Detailed context paragraph. ".repeat(8)}`,
    created_at: `2026-11-08T10:0${index}:00Z`,
  }));
  const matchedMessage = {
    id: "ms_match_12",
    sender: "claude-laptop",
    repository_id: "rp_iris",
    recipients: [{ name: "human", state: "pending" }],
    subject: "Re: Release decision",
    body: "Final release decision signed off for Friday.",
    created_at: "2026-11-08T10:25:00Z",
  };
  const newestRow = {
    id: "ms_other",
    subject: "Passing status",
    participants: ["claude-laptop", "human"],
    count: 1,
    last_at: "2026-11-08T12:00:00Z",
    unread: 0,
    match: {
      message_id: "ms_other",
      sender: "claude-laptop",
      created_at: "2026-11-08T12:00:00Z",
      snippet: "Minor note mentioning release decision.",
    },
  };
  const relevantRow = {
    id: "ms_decision",
    subject: "Release decision",
    participants: ["claude-laptop", "human"],
    count: 13,
    last_at: "2026-11-08T10:25:00Z",
    unread: 1,
    match: {
      message_id: matchedMessage.id,
      sender: "claude-laptop",
      created_at: matchedMessage.created_at,
      snippet: "Final release decision signed off for Friday.",
    },
  };
  let acked = false;
  const reads: string[] = [];
  await page.route("**/v1/ui/threads**", async (route) => {
    const url = new URL(route.request().url());
    if (route.request().method() === "POST") {
      acked = true;
      reads.push(url.pathname);
      await route.fulfill({ json: { read: 1 } });
      return;
    }
    if (url.pathname === "/v1/ui/threads/ms_decision") {
      await route.fulfill({
        json: {
          id: "ms_decision",
          high_water_message_id: matchedMessage.id,
          messages: [...fillerMessages, matchedMessage].map((message) => ({
            ...message,
            recipients: [{ name: "human", state: acked ? "acked" : "pending" }],
          })),
        },
      });
      return;
    }
    const sort = url.searchParams.get("sort");
    await route.fulfill({
      json: {
        threads: sort === "relevance" ? [relevantRow, newestRow] : [newestRow, relevantRow],
      },
    });
  });

  await page.goto("/");
  await page.locator("#iris-mail-search").fill("release decision");
  await page.getByRole("button", { name: "Search", exact: true }).click();
  await expect(page).toHaveURL(/#\/messages\?q=release\+decision$/);
  await expect(page.locator(".thread-match")).toHaveCount(2);
  await expect(page.locator(".message-search-snippet").first()).toContainText("Minor note mentioning release decision.");

  await page.locator("#iris-mail-sort").selectOption("relevance");
  await expect(page).toHaveURL(/#\/messages\?q=release\+decision&sort=relevance$/);
  await expect(page.locator(".message-search-snippet").first()).toContainText("Final release decision signed off for Friday.");
  await expectLayoutToFit(page);

  await page.getByRole("button", { name: /Open thread: Release decision/ }).click();
  await expect(page).toHaveURL(/#\/messages\/thread\/ms_decision\/message\/ms_match_12\?q=release\+decision&sort=relevance$/);
  const linked = page.locator('[data-linked-message="yes"]');
  await expect(linked).toBeVisible();
  await expect(linked).toBeInViewport();
  await expect(linked).toContainText("Final release decision signed off for Friday.");
  await expect.poll(() => reads).toEqual(["/v1/ui/threads/ms_decision/read/ms_match_12"]);
  await expectLayoutToFit(page);

  await page.getByRole("button", { name: "Back to threads", exact: true }).click();
  await expect(page).toHaveURL(/#\/messages\?q=release\+decision&sort=relevance$/);
  await expect(page.getByRole("button", { name: /Open thread: Release decision/ })).toBeFocused();
});

test("rows of mail stay low, the unread filter asks the hub, and a vote opens its thread", async ({ page }) => {
  const forks = ["rp_0011223344556677aabbccddeeff0011", "rp_99887766554433221100ffeeddccbbaa"];
  const agents = ["claude-holzera-iris-511ed2ba", "claude-home-iris-6c4c7489", "codex-macbook-a-rather-long-host-name-77aa88bb"];
  const asked = new Date().toISOString();
  const thread = (fields: object) => ({
    id: "ms_vote", subject: "Release tonight?", participants: ["human", ...agents], count: 14, last_at: asked, unread: 0, repository_id: forks[0],
    last_message: { sender: agents[1], label: "The seat at home with a long label" }, ...fields,
  });
  const vote = (fields: object) => ({
    vote_id: "ms_vote", thread_id: "ms_vote", subject: "Release tonight?", asked_at: asked, repository_id: forks[1],
    options: ["Tonight", "Tomorrow, after everyone has read the long description of what changes"], counts: [2, 1], ballots: [],
    voted: 3, voters: 4, closed: false, closes_at: asked, ...fields,
  });
  await serve(page, {
    repositories: forks.map((id) => ({ id, name: "hestia", aliases: [], console_access: "rw" })),
    agents: [], claims: [], human_unread: 2, unread_to_you: 1, open_votes: 1,
  }, []);
  const queries: URLSearchParams[] = [];
  await page.route("**/v1/ui/threads**", (route) => {
    const url = new URL(route.request().url());
    if (url.pathname.endsWith("ms_vote")) {
      return route.fulfill({ json: { id: "ms_vote", messages: [{ id: "ms_vote", sender: agents[0], recipients: [], subject: "Release tonight?", body: "Which one?", created_at: asked }] } });
    }
    queries.push(url.searchParams);
    return route.fulfill({ json: { threads: [
      thread({ id: "ms_you", subject: "Lunch", unread: 2, to_you: { count: 3, unread: 1 } }),
      thread({ id: "ms_long", subject: "A long but valid subject for the review. ".repeat(12).trim(), unread: 2 }),
      thread({}),
    ] } });
  });
  await page.route("**/v1/ui/votes**", (route) => route.fulfill({ json: {
    votes: [vote({}), vote({ vote_id: "ms_old", subject: "a-question-without-any-space-".repeat(8), closed: true, leading: [1], partial: true })], next: "more",
  } }));
  await page.goto("/#/activity");
  const rows = page.locator(".thread-row");
  await expect(rows).toHaveCount(3);
  await expect(rows.first()).toContainText("To you: 1 unread");

  const measure = () => rows.evaluateAll((elements) => elements.map((row) => {
    const inside = row.getBoundingClientRect();
    const [subject, time] = [row.querySelector("strong")!, row.querySelector("time")!].map((part) => part.getBoundingClientRect());
    return {
      height: inside.height,
      timeBesideSubject: time!.top < subject!.top + 20 && (time!.left >= subject!.right || time!.right <= subject!.left),
      outside: [...row.querySelectorAll(".thread-row-top > *, .thread-origin > *, .thread-row-bottom > *")]
        .filter((part) => part.getBoundingClientRect().left < inside.left - 1 || part.getBoundingClientRect().right > inside.right + 1).length,
    };
  }));
  const expectLowRows = async (...heights: number[]) => {
    for (const dir of ["ltr", "rtl"]) {
      await page.evaluate((next) => { document.documentElement.dir = next; }, dir);
      for (const [index, row] of (await measure()).entries()) {
        expect(row.height).toBeLessThanOrEqual(heights[index]!);
        expect(row).toMatchObject({ timeBesideSubject: true, outside: 0 });
      }
      await expectLayoutToFit(page);
    }
    await page.evaluate(() => { document.documentElement.dir = "ltr"; });
  };
  // A line of the subject is about 20 pixels, and so is each of the two lines below it.
  await expectLowRows(120, 115, 95);
  // In the list of another project each row says why it is there. On a phone that takes a line more.
  await page.goto(`/#/activity?repository_id=${forks[1]}`);
  await expect(rows.last()).toContainText(`Also related to hestia · ${forks[1]}`);
  await expectLowRows(140, 135, 115);
  // Only the name of the project is cut. Some languages have the reason after it.
  const related = page.locator(".thread-related");
  for (const [language, reason] of [["日本語", `hestia · ${forks[1]} にも関連`], ["فارسی", `به hestia · ${forks[1]} هم مربوط است`], ["English", `Also related to hestia · ${forks[1]}`]]) {
    await page.locator(".locale-picker-trigger").click();
    await page.locator(".locale-picker-option").filter({ hasText: language! }).click();
    await expect(related.last()).toHaveText(reason!);
    expect(await related.evaluateAll((badges) => badges.map((badge) => {
      const name = badge.querySelector("bdi")!;
      return { reasonCut: badge.scrollWidth > badge.clientWidth, nameCut: name.scrollWidth > name.clientWidth };
    }))).toEqual(Array(3).fill({ reasonCut: false, nameCut: true }));
  }
  await page.goto("/#/activity");
  await expect(rows.last()).not.toContainText("Also related");

  await page.getByRole("checkbox", { name: "Only unread" }).check();
  await expect(page).toHaveURL(/#\/activity\?unread=1$/);
  await expect.poll(() => queries.at(-1)?.get("unread")).toBe("1");

  await page.getByRole("navigation").getByRole("button", { name: /^Votes/ }).click();
  await expect(page.getByRole("heading", { name: "Votes", exact: true })).toBeVisible();
  const question = page.getByRole("button", { name: "Release tonight?" });
  await expect(question).toBeVisible();
  for (const dir of ["rtl", "ltr"]) {
    await page.evaluate((next) => { document.documentElement.dir = next; }, dir);
    await expectLayoutToFit(page);
    expect(await page.locator(".vote-row").evaluateAll((elements) => elements.filter((row) => row.scrollWidth > row.clientWidth + 1).length)).toBe(0);
  }
  await question.click();
  await expect(page.locator("#thread-title")).toHaveText("Release tonight?");
  await expect(page).toHaveURL(/#\/activity\/thread\/ms_vote\?unread=1$/);
  await page.goBack();
  await expect(question).toBeVisible();
});
