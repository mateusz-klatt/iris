import { http, HttpResponse } from "msw";
import { afterEach, describe, expect, it, vi } from "vitest";

import { setConsoleCsrf } from "./api";
import { hasHandoffsPage, listHandoffs, readHandoff, readHandoffHistory, servesHandoffs } from "./notesApi";
import { handoffDetail, handoffHistory, handoffsPage, operatorSession, server } from "./test/server";

const { signal } = new AbortController();

afterEach(() => setConsoleCsrf(""));

describe("the reads of handoffs", () => {
  it("names everything in the body, never in the address, and sends the CSRF token", async () => {
    setConsoleCsrf("notes-csrf");
    const seen: { path: string; csrf: string | null; body: unknown }[] = [];
    const answers = { list: handoffsPage, read: handoffDetail, history: handoffHistory };
    server.use(http.post("*/v1/ui/handoffs/:route", async ({ request, params }) => {
      const { pathname, search } = new URL(request.url);
      seen.push({ path: pathname + search, csrf: request.headers.get("X-Iris-CSRF"), body: await request.json() });
      return HttpResponse.json(answers[params.route as keyof typeof answers]);
    }));
    await expect(listHandoffs({ repository_id: "rp_iris", before: "cur+1=" }, signal)).resolves.toEqual(handoffsPage);
    await expect(readHandoff({ repository_id: "rp_iris", note_id: "nt_42" }, signal)).resolves.toEqual(handoffDetail);
    await expect(readHandoffHistory({ repository_id: "rp_iris", note_id: "nt_42" }, signal)).resolves.toEqual(handoffHistory);
    expect(seen).toEqual([
      { path: "/v1/ui/handoffs/list", csrf: "notes-csrf", body: { repository_id: "rp_iris", before: "cur+1=" } },
      { path: "/v1/ui/handoffs/read", csrf: "notes-csrf", body: { repository_id: "rp_iris", note_id: "nt_42" } },
      { path: "/v1/ui/handoffs/history", csrf: "notes-csrf", body: { repository_id: "rp_iris", note_id: "nt_42" } },
    ]);
  });

  it("reports the hub's refusal, and only the status when the answer is not the hub's", async () => {
    const error = { code: "scope_closed", message: "closed", details: { reason: "purge" } };
    server.use(http.post("*/v1/ui/handoffs/list", () => HttpResponse.json({ error }, { status: 409 })));
    await expect(listHandoffs({ repository_id: "rp_iris" }, signal)).rejects.toMatchObject({ status: 409, refusal: error });
    server.use(http.post("*/v1/ui/handoffs/list", () => HttpResponse.text("<h1>Bad gateway</h1>", { status: 502 })));
    await expect(listHandoffs({ repository_id: "rp_iris" }, signal)).rejects.toMatchObject({ status: 502, refusal: undefined });
  });

  it("drops an answer that arrives after the session changed", async () => {
    setConsoleCsrf("first");
    server.use(http.post("*/v1/ui/handoffs/list", () => {
      setConsoleCsrf("second");
      return HttpResponse.json(handoffsPage);
    }));
    await expect(listHandoffs({ repository_id: "rp_iris" }, signal)).rejects.toMatchObject({ name: "AbortError" });
  });
});

it("reports a session that is over, like every other read", async () => {
  setConsoleCsrf("notes-csrf");
  const unauthorized = vi.fn();
  window.addEventListener("iris:unauthorized", unauthorized);
  server.use(http.post("*/v1/ui/handoffs/:route", () => new HttpResponse(null, { status: 401 })));
  await expect(listHandoffs({ repository_id: "rp_iris" }, signal)).rejects.toMatchObject({ status: 401 });
  await expect(readHandoff({ repository_id: "rp_iris", note_id: "nt_42" }, signal)).rejects.toMatchObject({ status: 401 });
  await expect(readHandoffHistory({ repository_id: "rp_iris", note_id: "nt_42" }, signal)).rejects.toMatchObject({ status: 401 });
  expect(unauthorized).toHaveBeenCalledTimes(3);
  window.removeEventListener("iris:unauthorized", unauthorized);
});

it("leaves the page to an operator where handoffs are turned off, but not on an older hub", () => {
  const member = { ...operatorSession, account: { ...operatorSession.account, role: "member" } };
  expect(hasHandoffsPage({ ...member, notes: true })).toBe(true);
  expect(hasHandoffsPage({ ...operatorSession, notes: false })).toBe(true);
  expect(hasHandoffsPage({ ...member, notes: false })).toBe(false);
  expect(hasHandoffsPage(operatorSession)).toBe(false);
});

it("finds handoffs only on a hub that says it serves them", () => {
  expect(servesHandoffs({ ...operatorSession, notes: true })).toBe(true);
  expect(servesHandoffs({ ...operatorSession, notes: false })).toBe(false);
  expect(servesHandoffs(operatorSession)).toBe(false);
});
