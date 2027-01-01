import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { useState } from "react";
import { vi } from "vitest";

import type { Repository } from "../api";
import type { HandoffTarget } from "../consoleRoute";
import { HandoffsPanel } from "../HandoffsPanel";
import { handoffDetail, handoffHistory, handoffsPage, server } from "./server";

export const repositories: Repository[] = [
  { id: "rp_iris", name: "iris" },
  { id: "rp_other", name: "other" },
  { id: "rp_outside", name: "", kind: "outside", host: "laptop" },
];

export type Body = { repository_id: string; note_id?: string; task?: string; before?: string; [field: string]: unknown };
type Answer = (body: Body) => unknown;

const recorded = { stream: "st_1", note_id: "nt_42", head_sequence: 8, recorded_at: "2027-01-01T10:01:00.000Z" };

const answers = {
  list: () => handoffsPage,
  read: () => handoffDetail,
  history: () => handoffHistory,
  record: () => recorded,
  correct: () => recorded,
  withdraw: () => recorded,
  "delete/preview": () => ({ stream: "st_1", creation_generation: "gen_1", note_id: "nt_42", head_sequence: 7 }),
  delete: () => ({ stream: "st_1", creation_generation: "gen_2" }),
  sharing: () => ({ stream: "st_1", creation_generation: "gen_2" }),
  "purge/preview": () => ({ stream: "st_1", creation_generation: "gen_1", count: 3 }),
  purge: () => ({ stream: "st_1" }),
} satisfies Record<string, Answer>;
type Route = keyof typeof answers;
const routes = Object.keys(answers) as Route[];

/** What the hub answers, and every request that it got. Both start anew with installHub. */
export let hub: Record<Route, Answer>;
export let asked: Record<Route, Body[]>;

export function installHub() {
  hub = { ...answers };
  asked = Object.fromEntries(routes.map((route) => [route, []])) as unknown as typeof asked;
  server.use(...routes.map((route) => http.post(`*/v1/ui/handoffs/${route}`, async ({ request }) => {
    const body = await request.json() as Body;
    asked[route].push(body);
    const answer = await hub[route](body);
    return answer instanceof Response ? answer : HttpResponse.json(answer as object);
  })));
}

export function refusal(status: number, code: string, details: unknown = {}) {
  return HttpResponse.json({ error: { code, message: "refused", details } }, { status });
}

/** Failures that leave open whether the hub made a change. */
export const silences = [
  ["a lost connection", () => HttpResponse.error()],
  ["a broken gateway", () => HttpResponse.text("bad gateway", { status: 502 })],
  ["an error inside the hub", () => refusal(500, "internal")],
] as const;

/** An answer that waits until it is let go. */
export function held() {
  let release = () => {};
  const waiting = new Promise<void>((resolve) => { release = resolve; });
  return { waiting, release: () => release() };
}

interface Options {
  served?: boolean;
  isOperator?: boolean;
  repositories?: Repository[];
}

export function open(first: HandoffTarget = { repositoryId: "rp_iris" }, { served = true, isOperator = true, repositories: known = repositories }: Options = {}) {
  const onNavigate = vi.fn<(target: HandoffTarget) => void>();
  function Page() {
    const [target, setTarget] = useState(first);
    return <HandoffsPanel repositories={known} served={served} isOperator={isOperator} target={target} onNavigate={(next) => { onNavigate(next); setTarget(next); }} />;
  }
  return { onNavigate, user: userEvent.setup(), ...render(<Page />) };
}

export const openOne = (options?: Options) => open({ repositoryId: "rp_iris", noteId: "nt_42" }, options);
export const list = () => within(screen.getByRole("region", { name: "List of handoffs" }));
export const one = () => within(screen.getByRole("region", { name: "Handoff" }));
export const history = () => within(screen.getByRole("region", { name: "History" }));
export const fact = (scope: ReturnType<typeof within>, name: string) => scope.getByText(name, { selector: "dt" }).nextElementSibling;
/** The permanent line of a section that says what has happened. */
export const said = (scope: ReturnType<typeof within>) => scope.getAllByRole("status")[0]!;
