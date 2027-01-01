import type { Page, TestInfo } from "@playwright/test";
import { execFile, spawn } from "node:child_process";
import { once } from "node:events";
import { mkdir } from "node:fs/promises";
import { dirname, resolve } from "node:path";
import { createInterface } from "node:readline";
import { promisify } from "node:util";

/**
 * Hosts a disposable hub until `run` ends. `testName` is a test of internal/hub with the
 * build tag playwright. Its first line is the prefix, the hub's address and the words for the test.
 */
export async function withHub(testName: string, prefix: string, info: TestInfo, run: (origin: string, words: string[]) => Promise<void>): Promise<void> {
  const root = resolve("..");
  const binary = info.outputPath(process.platform === "win32" ? "hub.exe" : "hub");
  await mkdir(dirname(binary), { recursive: true });
  await promisify(execFile)("go", ["test", "-c", "-tags=playwright", "-o", binary, "./internal/hub"], {
    cwd: root,
    env: { ...process.env, CGO_ENABLED: "0" },
  });
  const hub = spawn(binary, ["-test.run", `^${testName}$`], { cwd: root });
  const closed = once(hub, "close");
  let started = false;
  try {
    for await (const line of createInterface({ input: hub.stdout })) {
      const [first, origin, ...words] = line.split(" ");
      if (first === prefix && origin) {
        started = true;
        await run(origin, words);
        break;
      }
    }
  } finally {
    hub.stdin.end();
    await closed;
  }
  // The Go test can fail too, before the hub starts or while it stops.
  if (!started || hub.exitCode !== 0) {
    throw new Error(`The disposable hub ${started ? "did not stop cleanly" : "did not start"}: ${hub.signalCode ?? hub.exitCode}`);
  }
}

export const password = "correct synthetic password";

export async function signIn(page: Page, username: string): Promise<void> {
  await page.getByLabel("Username", { exact: true }).fill(username);
  await page.getByLabel("Password", { exact: true }).fill(password);
  await page.getByRole("button", { name: "Sign in", exact: true }).click();
}
