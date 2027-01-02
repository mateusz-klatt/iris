import { expect, test as base, type Locator, type Page } from "@playwright/test";

import { signIn, withHub } from "./disposableHub";

const task = "parser-tests";
type Hub = { origin: string; repositoryID: string; observe: (page: Page) => void };
const test = base.extend<{ hub: Hub }>({
  hub: async ({ page }, runWithHub, info) => {
    const errors: string[] = [];
    const addresses: string[] = [];
    const observe = (one: Page) => {
      one.on("pageerror", (error) => { errors.push(error.message); });
      one.on("request", (request) => { addresses.push(request.url()); });
      one.on("framenavigated", (frame) => { addresses.push(frame.url()); });
    };
    observe(page);
    await withHub("TestServeHandoffsPlaywright", "IRIS_HANDOFFS", info, (origin, [repositoryID]) => runWithHub({ origin, repositoryID: repositoryID!, observe }));
    expect(errors).toEqual([]);
    // An address ends in the log of a proxy, so none has the name of a task.
    expect(addresses.some((address) => address.includes("note_id="))).toBe(true);
    expect(addresses.filter((address) => decodeURIComponent(address).includes(task))).toEqual([]);
  },
});

test.use({ ignoreHTTPSErrors: true, trace: "off" });

/** Signs in and opens the handoffs of the repository. */
async function openHandoffs(page: Page, hub: Hub, username: string) {
  await page.goto(`${hub.origin}/#/handoffs?repository_id=${hub.repositoryID}`);
  await signIn(page, username);
  const list = page.getByRole("region", { name: "List of handoffs" });
  await expect(list.getByRole("heading", { name: "parser" })).toBeVisible();
  return {
    list,
    one: page.getByRole("region", { name: "Handoff", exact: true }),
    history: page.getByRole("region", { name: "History", exact: true }),
  };
}

/** Checks the draft and saves it. */
async function save(form: Locator) {
  await form.getByRole("button", { name: "Review", exact: true }).click();
  await expect(form.getByRole("heading", { name: "Check before you save" })).toBeFocused();
  await form.getByRole("button", { name: "Save", exact: true }).click();
}

async function create(page: Page, text: string, name = task) {
  await page.getByRole("button", { name: "New handoff", exact: true }).click();
  const form = page.getByRole("form", { name: "New handoff" });
  await form.getByLabel("Task name", { exact: true }).fill(name);
  await form.getByLabel("Text", { exact: true }).fill(text);
  await save(form);
}

async function update(page: Page, text: string) {
  await page.getByRole("button", { name: "Update", exact: true }).click();
  const form = page.getByRole("form", { name: "Update" });
  await form.getByLabel("Text", { exact: true }).fill(text);
  return form;
}

/** A time as an input takes it, in the time zone of the browser. */
const local = (page: Page, hoursAgo: number) => page.evaluate((hours) => {
  const at = new Date(Date.now() - hours * 3_600_000);
  return new Date(at.getTime() - at.getTimezoneOffset() * 60_000).toISOString().slice(0, 19);
}, hoursAgo);

test("an operator writes, updates, corrects, withdraws and deletes a handoff", async ({ page, hub }) => {
  const { list, one, history } = await openHandoffs(page, hub, "operator");
  await expect(list.getByText("There are no handoffs here. Somebody may still have begun a task.")).toBeVisible();

  const first = "The parser tests fail.\n<b>not bold</b> https://example.invalid/";
  await create(page, first);
  await expect(one.getByText("Saved as version 1.")).toBeVisible();
  await expect(one.getByRole("heading", { name: task })).toBeVisible();
  // The text stays text: no markup and no link.
  await expect(one.locator("pre")).toHaveText(first);
  await expect(one.locator("pre b, pre a")).toHaveCount(0);

  await save(await update(page, "The parser tests pass."));
  await expect(one.getByText("Saved as version 2.")).toBeVisible();
  await expect(one.locator("pre")).toHaveText("The parser tests pass.");
  await expect(history.getByRole("listitem")).toHaveCount(2);

  // A correction says what applied before. What applies now stays.
  await one.getByRole("button", { name: "Correct the past", exact: true }).click();
  const correct = page.getByRole("form", { name: "Correct the past" });
  await correct.getByLabel("From", { exact: true }).fill(await local(page, 48));
  await correct.getByLabel("Until (optional)", { exact: true }).fill(await local(page, 24));
  await correct.getByLabel("Text", { exact: true }).fill("Nobody had run the parser tests.");
  await save(correct);
  await expect(one.getByText("Saved as version 3.")).toBeVisible();
  await expect(one.locator("pre")).toHaveText("The parser tests pass.");
  await expect(history.getByRole("listitem")).toHaveCount(3);
  await expect(history.getByRole("listitem").first()).toContainText("Nobody had run the parser tests.");

  await one.getByRole("button", { name: "Withdraw", exact: true }).click();
  await save(page.getByRole("form", { name: "Withdraw" }));
  await expect(one.getByText("Saved as version 4.")).toBeVisible();
  await expect(one.getByText("Withdrawn", { exact: true })).toBeVisible();
  await expect(one.getByText("There is no text.", { exact: true })).toBeVisible();

  // It applies again after an update.
  await save(await update(page, "The parser tests fail again."));
  await expect(one.getByText("Saved as version 5.")).toBeVisible();
  await expect(one.getByText("Applies now", { exact: true })).toBeVisible();

  await one.getByRole("button", { name: "Delete", exact: true }).click();
  const question = page.getByRole("group", { name: "Delete", exact: true });
  await expect(question.getByText(task, { exact: true })).toBeVisible();
  // The safe choice has the focus.
  await expect(question.getByRole("button", { name: "Cancel", exact: true })).toBeFocused();
  await question.getByRole("button", { name: "Delete for good", exact: true }).click();
  await expect(list.getByText("There are no handoffs here. Somebody may still have begun a task.")).toBeVisible();
  await expect(list.getByRole("button", { name: task })).toHaveCount(0);
});

test("a member is told of a version that somebody else has saved, and writes after reading it", async ({ page, hub, browser }) => {
  const other = await browser.newContext({ ignoreHTTPSErrors: true });
  try {
    const colleague = await other.newPage();
    hub.observe(colleague);
    const operator = await openHandoffs(colleague, hub, "operator");
    await create(colleague, "Written by the operator.");
    await expect(operator.one.getByText("Saved as version 1.")).toBeVisible();

    const { list, one, history } = await openHandoffs(page, hub, "member");
    await list.getByRole("button", { name: task }).click();
    await expect(one.locator("pre")).toHaveText("Written by the operator.");
    await expect(one.getByText("Person · An operator")).toBeVisible();
    for (const name of ["Correct the past", "Withdraw", "Delete"]) {
      await expect(page.getByRole("button", { name, exact: true })).toHaveCount(0);
    }

    const form = await update(page, "Written by the member.");
    await form.getByRole("button", { name: "Review", exact: true }).click();
    await save(await update(colleague, "The operator was faster."));
    await expect(operator.one.getByText("Saved as version 2.")).toBeVisible();

    // The hub refuses, and the member's text is still there.
    await form.getByRole("button", { name: "Save", exact: true }).click();
    await expect(form.getByText("There is a newer version of this handoff. Read it before you save. Your text is still in the form.")).toBeVisible();
    await expect(one.locator("pre").first()).toHaveText("The operator was faster.");
    await expect(form.getByLabel("Text", { exact: true })).toHaveValue("Written by the member.");
    await save(form);
    await expect(one.getByText("Saved as version 3.")).toBeVisible();
    await expect(one.locator("pre")).toHaveText("Written by the member.");
    await expect(history.getByRole("listitem")).toHaveCount(3);
  } finally {
    await other.close();
  }
});

test("an operator decides what agents and assistants may do, and deletes all handoffs", async ({ page, hub }) => {
  const { list, one } = await openHandoffs(page, hub, "operator");
  await create(page, "First.");
  await expect(one.getByText("Saved as version 1.")).toBeVisible();
  await page.getByRole("button", { name: "Back to the list", exact: true }).click();
  await create(page, "Second.", `${task}-2`);
  await expect(one.getByText("Saved as version 1.")).toBeVisible();
  await page.getByRole("button", { name: "Back to the list", exact: true }).click();
  await expect(list.getByRole("listitem")).toHaveCount(2);

  const sharing = page.getByRole("form", { name: "Sharing" });
  await expect(sharing.getByRole("button", { name: "Save sharing" })).toBeDisabled();
  for (const choice of ["Read only", "Nothing", "Read and update"]) {
    await sharing.getByRole("radio", { name: choice, exact: true }).check();
    await sharing.getByRole("button", { name: "Save sharing" }).click();
    await expect(sharing.getByText("Sharing is saved.")).toBeVisible();
    await list.getByRole("button", { name: "Refresh", exact: true }).click();
    await expect(list).toHaveAttribute("aria-busy", "false");
    await expect(sharing.getByRole("radio", { name: choice, exact: true })).toBeChecked();
  }

  await list.getByRole("button", { name: "Delete all", exact: true }).click();
  const question = page.getByRole("group", { name: "Delete all", exact: true });
  await expect(question).toContainText("Number of handoffs: 2.");
  await question.getByRole("button", { name: "Delete all for good", exact: true }).click();
  // The hub deletes them in the background and shows nothing meanwhile.
  await expect(list.getByRole("button", { name: task })).toHaveCount(0);
  await expect(async () => {
    await list.getByRole("button", { name: /^(Refresh|Try again)$/ }).first().click();
    await expect(list.getByText("There are no handoffs here. Somebody may still have begun a task.")).toBeVisible({ timeout: 1_000 });
  }).toPass({ timeout: 30_000 });
});

/** Calls the hub as the page does, in its session, for more changes than a person makes by hand. */
function ask<Answer>(page: Page, operation: string, body: Record<string, unknown>): Promise<Answer> {
  return page.evaluate(async ([path, text]) => {
    const { csrf } = await (await fetch("/v1/ui/session")).json() as { csrf: string };
    const answer = await fetch(path, { method: "POST", headers: { "content-type": "application/json", "x-iris-csrf": csrf }, body: text });
    if (!answer.ok) {
      throw new Error(`${answer.status} ${await answer.text()}`);
    }
    return await answer.json() as Answer;
  }, [`/v1/ui/handoffs/${operation}`, JSON.stringify(body)] as const);
}

test("a long history and a long list are read page by page", async ({ page, hub }) => {
  const { list, one, history } = await openHandoffs(page, hub, "member");
  const repository_id = hub.repositoryID;
  await create(page, "Text 1");
  await expect(one.getByText("Saved as version 1.")).toBeVisible();

  const { stream, note_id } = await ask<{ stream: string; note_id: string }>(page, "read", { repository_id, task });
  const texts = ["Text 1"];
  while (texts.length < 41) {
    const text = `Text ${texts.length + 1}`;
    await ask(page, "record", { repository_id, stream, note_id, expected_head: texts.length, text });
    texts.unshift(text);
  }
  await one.getByRole("button", { name: "Refresh", exact: true }).click();
  await expect(one.locator("pre")).toHaveText("Text 41");
  await readAll(history, "Show older");
  // Every version once, from the newest to the first.
  expect(await history.locator("pre").allInnerTexts()).toEqual(texts);

  const tasks = [task];
  let { creation_generation } = await ask<{ creation_generation: string }>(page, "list", { repository_id });
  while (tasks.length < 41) {
    const name = `${task}-${tasks.length + 10}`;
    ({ creation_generation } = await ask<{ creation_generation: string }>(page, "record", { repository_id, stream, creation_generation, task: name, text: name }));
    tasks.push(name);
  }
  await page.getByRole("button", { name: "Back to the list", exact: true }).click();
  await readAll(list, "Show more");
  // Every handoff once.
  expect(await list.getByRole("listitem").getByRole("button").allInnerTexts()).toEqual(tasks);
});

/** Presses the button for the next page until the last page is shown. */
async function readAll(region: Locator, button: string) {
  const rows = region.getByRole("listitem");
  const next = region.getByRole("button", { name: button, exact: true });
  await expect(next).toBeVisible();
  while (await next.isVisible()) {
    const before = await rows.count();
    await next.click();
    await expect(region).toHaveAttribute("aria-busy", "false");
    expect(await rows.count()).toBeGreaterThan(before);
    // The focus is in the first new row, so that a screen reader goes on from there.
    await expect.poll(() => rows.nth(before).evaluate((row) => row.matches(":focus-within"))).toBe(true);
  }
}
