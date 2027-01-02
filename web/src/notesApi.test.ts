import { http, HttpResponse } from "msw";
import { afterEach, describe, expect, it, vi } from "vitest";

import { setConsoleCsrf } from "./api";
import {
  correctHandoff, deleteHandoff, hasHandoffsPage, listHandoffs, previewHandoffDeletion, previewHandoffsPurge, purgeHandoffs, readHandoff, readHandoffHistory,
  recordHandoff, servesHandoffs, withdrawHandoff, type NoteScope,
} from "./notesApi";
import { handoffDetail, handoffHistory, handoffsPage, operatorSession, preferenceDetail, preferenceHistory, preferencesPage, server } from "./test/server";

const iris: NoteScope = { kind: "handoffs", repositoryId: "rp_iris" };
const own: NoteScope = { kind: "preferences" };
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
    await expect(listHandoffs(iris, { before: "cur+1=" }, signal)).resolves.toEqual(handoffsPage);
    await expect(readHandoff(iris, { note_id: "nt_42" }, signal)).resolves.toEqual(handoffDetail);
    await expect(readHandoffHistory(iris, { note_id: "nt_42" }, signal)).resolves.toEqual(handoffHistory);
    expect(seen).toEqual([
      { path: "/v1/ui/handoffs/list", csrf: "notes-csrf", body: { repository_id: "rp_iris", before: "cur+1=" } },
      { path: "/v1/ui/handoffs/read", csrf: "notes-csrf", body: { repository_id: "rp_iris", note_id: "nt_42" } },
      { path: "/v1/ui/handoffs/history", csrf: "notes-csrf", body: { repository_id: "rp_iris", note_id: "nt_42" } },
    ]);
  });

  it("reports the hub's refusal, and only the status when the answer is not the hub's", async () => {
    const error = { code: "scope_closed", message: "closed", details: { reason: "purge" } };
    server.use(http.post("*/v1/ui/handoffs/list", () => HttpResponse.json({ error }, { status: 409 })));
    await expect(listHandoffs(iris, {}, signal)).rejects.toMatchObject({ status: 409, refusal: error });
    server.use(http.post("*/v1/ui/handoffs/list", () => HttpResponse.text("<h1>Bad gateway</h1>", { status: 502 })));
    await expect(listHandoffs(iris, {}, signal)).rejects.toMatchObject({ status: 502, refusal: undefined });
  });

  it("drops an answer that arrives after the session changed", async () => {
    setConsoleCsrf("first");
    server.use(http.post("*/v1/ui/handoffs/list", () => {
      setConsoleCsrf("second");
      return HttpResponse.json(handoffsPage);
    }));
    await expect(listHandoffs(iris, {}, signal)).rejects.toMatchObject({ name: "AbortError" });
  });
});

describe("a person's own notes", () => {
  const head = { stream: "st_1", note_id: "nt_42", expected_head: 7 };
  const past = { valid_from: "2026-12-30T08:00:00.000Z", valid_until: "2026-12-31T08:00:00.000Z" };
  const text = "Short answers, please.";

  it("have routes of their own, where no request names a repository or a task", async () => {
    const seen: { path: string; body: unknown }[] = [];
    server.use(http.post("*/v1/ui/preferences/*", async ({ request }) => {
      const { pathname, search } = new URL(request.url);
      seen.push({ path: pathname + search, body: await request.json() });
      return HttpResponse.json(pathname.endsWith("/list") ? preferencesPage : preferenceDetail);
    }));
    await listHandoffs(own, { before: "cur_2" }, signal);
    await readHandoff(own, { note_id: "nt_42" }, signal);
    await readHandoff(own, { task: "review-style" }, signal);
    await readHandoffHistory(own, { note_id: "nt_42", before: "cur_3" }, signal);
    await recordHandoff(own, { stream: "st_1", task: "review-style", creation_generation: "gen_1", text });
    await recordHandoff(own, { ...head, text });
    await correctHandoff(own, { ...head, ...past, text });
    await withdrawHandoff(own, { ...head, ...past });
    await previewHandoffDeletion(own, { note_id: "nt_42" });
    await deleteHandoff(own, head);
    await previewHandoffsPurge(own);
    await purgeHandoffs(own, { stream: "st_1", creation_generation: "gen_1" });
    expect(seen).toEqual([
      { path: "/v1/ui/preferences/list", body: { before: "cur_2" } },
      { path: "/v1/ui/preferences/read", body: { note_id: "nt_42" } },
      { path: "/v1/ui/preferences/read", body: { name: "review-style" } },
      { path: "/v1/ui/preferences/history", body: { note_id: "nt_42", before: "cur_3" } },
      { path: "/v1/ui/preferences/record", body: { stream: "st_1", name: "review-style", creation_generation: "gen_1", text } },
      { path: "/v1/ui/preferences/record", body: { ...head, text } },
      { path: "/v1/ui/preferences/correct", body: { ...head, ...past, text } },
      { path: "/v1/ui/preferences/withdraw", body: { ...head, ...past } },
      { path: "/v1/ui/preferences/delete/preview", body: { note_id: "nt_42" } },
      { path: "/v1/ui/preferences/delete", body: head },
      { path: "/v1/ui/preferences/purge/preview", body: {} },
      { path: "/v1/ui/preferences/purge", body: { stream: "st_1", creation_generation: "gen_1" } },
    ]);
  });

  it("come in the shape of handoffs, which only the person manages and nobody shares", async () => {
    const { preferences, ...page } = preferencesPage;
    server.use(
      http.post("*/v1/ui/preferences/list", () => HttpResponse.json(preferencesPage)),
      http.post("*/v1/ui/preferences/read", () => HttpResponse.json(preferenceDetail)),
      http.post("*/v1/ui/preferences/history", () => HttpResponse.json(preferenceHistory)),
    );
    await expect(listHandoffs(own)).resolves.toEqual({
      ...page, can_manage: true, sharing: "off", sharing_review: false,
      handoffs: [{ ...preferences[0], untrusted_data: { task: "review-style", author_name: "Anna" } }],
    });
    await expect(readHandoff(own, { note_id: "nt_42" })).resolves.toEqual({ ...preferenceDetail, untrusted_data: { task: "review-style", text, author_name: "Anna" } });
    await expect(readHandoffHistory(own, { note_id: "nt_42" }, signal)).resolves.toEqual(preferenceHistory);
  });
});

it.each([iris, own])("gives up each read with its signal (%j)", async (scope) => {
  const over = AbortSignal.abort();
  await expect(listHandoffs(scope, {}, over)).rejects.toMatchObject({ name: "AbortError" });
  await expect(readHandoff(scope, { note_id: "nt_42" }, over)).rejects.toMatchObject({ name: "AbortError" });
  await expect(readHandoffHistory(scope, { note_id: "nt_42" }, over)).rejects.toMatchObject({ name: "AbortError" });
});

it("reports a session that is over, like every other read", async () => {
  setConsoleCsrf("notes-csrf");
  const unauthorized = vi.fn();
  window.addEventListener("iris:unauthorized", unauthorized);
  server.use(http.post("*/v1/ui/handoffs/:route", () => new HttpResponse(null, { status: 401 })));
  await expect(listHandoffs(iris, {}, signal)).rejects.toMatchObject({ status: 401 });
  await expect(readHandoff(iris, { note_id: "nt_42" }, signal)).rejects.toMatchObject({ status: 401 });
  await expect(readHandoffHistory(iris, { note_id: "nt_42" }, signal)).rejects.toMatchObject({ status: 401 });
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
