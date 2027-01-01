import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";

import type { Agent, AgentsPage, Claim, DeliveryProblems, DoctorReport, DoctorReports, Overview, ThreadDetail, ThreadsPage } from "../api";
import type { AccountSession } from "../accountApi";
import type { Handoff, HandoffHistoryPage, HandoffsPage, NoteVersion } from "../notesApi";

export const operatorSession: AccountSession = {
  account: { id: "ca_operator", username: "operator", display_name: "Iris operator", role: "operator", disabled: false, ui_locale: "en", correspondence_locale: "en", edit_revision: 1, auth_version: 1 },
  csrf: "synthetic-operator-csrf", created_ms: 1, expires_ms: 9999999999999,
};

export const sessionOverview: Overview = {
  repositories: [{ id: "rp_iris", name: "iris", aliases: ["iris-wt"] }],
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
      last_seen: "2026-11-06T10:00:00Z",
      unread: 1,
    },
  ],
  claims: [
    {
      fence: 7,
      repository_id: "rp_iris",
      path: "docs/api.md",
      kind: "exact",
      holder: "claude-host",
      origin: "auto",
      expires_at: "2026-11-06T11:00:00Z",
    },
  ],
  human_unread: 1,
};

export const emptyOverview: Overview = {
  repositories: [],
  agents: [],
  claims: [],
  human_unread: 0,
};

export const doctorReport: DoctorReport = {
  host: "local",
  checked_at: "2026-11-06T09:00:00Z",
  clients: [
    {
      client: "claude",
      version: "1.0.0",
      status: "ok",
      detail: "Hook received.",
      last_hook_at: "2026-11-06T08:00:00Z",
    },
    {
      client: "codex",
      version: "0.9.0",
      status: "silent",
      detail: "No hook has arrived since install.",
      last_hook_at: "",
    },
    {
      client: "cursor",
      version: "",
      status: "not_configured",
      detail: "No configuration file.",
      last_hook_at: "",
    },
    {
      client: "kimi",
      version: "1.2.0",
      status: "needs_human",
      detail: "Review hooks once in /hooks.",
      last_hook_at: "",
    },
  ],
};

export const threadsPage: ThreadsPage = {
  threads: [
    {
      id: "ms_root",
      subject: "Rollout check",
      participants: ["claude-host", "human"],
      count: 1,
      last_at: "2026-11-06T10:05:00Z",
      unread: 1,
    },
  ],
};

export const threadDetail: ThreadDetail = {
  id: "ms_root",
  high_water_message_id: "ms_root",
  messages: [
    {
      id: "ms_root",
      sender: "claude-host",
      sender_id: "ag_claude",
      recipients: [{ name: "human", state: "pending" }],
      subject: "Rollout check",
      body: [
        "# Release",
        "",
        "All checks passed.",
        "",
        "`<script>alert(1)</script>`",
        "",
        "<script>alert(1)</script>",
        "",
        "[note](https://example.test/note)",
        "",
        "[blocked](javascript:alert(1))",
      ].join("\n"),
      created_at: "2026-11-06T10:05:00Z",
    },
  ],
};

const handoffVersion: NoteVersion = {
  sequence: 7,
  valid_from: "2026-12-30T08:00:00.000Z",
  recorded_at: "2026-12-30T09:00:00.000Z",
  author: { kind: "agent", agent_id: "ag_claude" },
};

export const handoffsPage: HandoffsPage = {
  stream: "st_1", can_record: true, creation_generation: "gen_1", can_manage: true, sharing: "update", sharing_review: false,
  handoffs: [{
    note_id: "nt_42", head_sequence: 7, state: "fact", version: handoffVersion, bytes: 812,
    untrusted_data: { task: "issue-42", author_name: "claude-host", client: "claude" },
  }],
};

export const handoffDetail: Handoff = {
  stream: "st_1", can_record: true, note_id: "nt_42", head_sequence: 7, state: "fact", version: handoffVersion,
  earliest: "2026-12-02T00:00:00.000Z", latest: "2027-01-01T10:00:00.000Z",
  valid_at: "2027-01-01T10:00:00.000Z", recorded_at: "2027-01-01T10:00:00.000Z",
  untrusted_data: { task: "issue-42", text: "The parser tests passed.", author_name: "claude-host", client: "claude" },
};

export const handoffHistory: HandoffHistoryPage = {
  stream: "st_1", note_id: "nt_42", head_sequence: 7, earliest: handoffDetail.earliest, latest: handoffDetail.latest,
  versions: [{ ...handoffVersion, state: "fact", untrusted_data: { text: "The parser tests passed.", author_name: "claude-host", client: "claude" } }],
};

const preferenceVersion: NoteVersion = { ...handoffVersion, author: { kind: "person", account_id: "ca_operator" } };

// A person's own notes as the hub answers them, before the console gives them the shape of handoffs.
export const preferencesPage = {
  stream: "st_1", can_record: true, creation_generation: "gen_1",
  preferences: [{
    note_id: "nt_42", head_sequence: 7, state: "fact", version: preferenceVersion, bytes: 22,
    untrusted_data: { name: "review-style", author_name: "Anna" },
  }],
};

export const preferenceDetail = {
  stream: "st_1", can_record: true, note_id: "nt_42", head_sequence: 7, state: "fact", version: preferenceVersion,
  earliest: "2026-12-02T00:00:00.000Z", latest: "2027-01-01T10:00:00.000Z",
  valid_at: "2027-01-01T10:00:00.000Z", recorded_at: "2027-01-01T10:00:00.000Z",
  untrusted_data: { name: "review-style", text: "Short answers, please.", author_name: "Anna" },
};

export const preferenceHistory: HandoffHistoryPage = {
  ...handoffHistory, versions: [{ ...preferenceVersion, state: "fact", untrusted_data: { text: "Short answers, please.", author_name: "Anna" } }],
};

let claims: Claim[] = sessionOverview.claims.map((claim) => ({ ...claim }));
let humanUnread = sessionOverview.human_unread;
let profile = { ...operatorSession.account };

export function resetFixtures(): void {
  claims = sessionOverview.claims.map((claim) => ({ ...claim }));
  humanUnread = sessionOverview.human_unread;
  profile = { ...operatorSession.account };
}

export function setHumanUnread(value: number): void {
  humanUnread = value;
}

function overview(): Overview {
  return {
    ...sessionOverview,
    claims: claims.map((claim) => ({ ...claim })),
    human_unread: humanUnread,
  };
}

/** GET /v1/ui/agents as the hub answers it, from the agents that it has when it answers. */
export function agentsRoute(agents: (query: URLSearchParams) => Agent[] | Promise<Agent[]>, asked: URLSearchParams[] = [], longestPage = 100) {
  return http.get("*/v1/ui/agents", async ({ request }) => {
    const query = new URL(request.url).searchParams;
    asked.push(query);
    const ids = query.get("id")?.split(",");
    const found = (await agents(query)).filter((agent) => (ids === undefined || ids.includes(agent.id))
      && (query.get("state") !== "inactive" || agent.state !== "active")
      && agent.name.startsWith(query.get("name_prefix") ?? ""));
    const start = Number(query.get("before") ?? 0);
    const end = start + Math.min(Number(query.get("limit") ?? 50), longestPage);
    return HttpResponse.json({
      as_of: "2026-11-06T10:00:00Z",
      agents: found.slice(start, end),
      ...(found.length > end ? { next: String(end) } : {}),
    } satisfies AgentsPage);
  });
}

export const server = setupServer(
  http.get("*/v1/ui/session", () => HttpResponse.json({ ...operatorSession, account: profile })),
  http.patch("*/v1/ui/profile", async ({ request }) => {
    const input = await request.json() as { display_name: string; ui_locale: string; correspondence_locale: string };
    profile = { ...profile, ...input, edit_revision: profile.edit_revision + 1 };
    return HttpResponse.json({ account: profile });
  }),
  http.get("*/v1/ui/connector/grants", () => HttpResponse.json({ grants: [] })),
  http.get("*/v1/ui/connector/clients", () => HttpResponse.json({ clients: [] })),
  http.get("*/v1/ui/hosts", () => HttpResponse.json({ hosts: [], enrollments: [] })),
  http.get("*/v1/ui/overview", () => HttpResponse.json(overview())),
  agentsRoute(() => sessionOverview.agents),
  http.get("*/v1/ui/doctor", () => HttpResponse.json({ hosts: [doctorReport] } satisfies DoctorReports)),
  http.get("*/v1/ui/deliveries", () => HttpResponse.json({ messages: [], more: false, window_s: 604800, wait_s: 900 } satisfies DeliveryProblems)),
  http.get("*/v1/ui/threads", ({ request }) => {
    const url = new URL(request.url);
    if (url.pathname !== "/v1/ui/threads") {
      return undefined;
    }
    if (url.searchParams.get("q") === "missing") {
      return HttpResponse.json({ threads: [] } satisfies ThreadsPage);
    }
    return HttpResponse.json(threadsPage);
  }),
  http.get("*/v1/ui/threads/:id", ({ params }) => {
    if (params.id !== threadDetail.id) {
      return HttpResponse.json({ error: "missing" }, { status: 404 });
    }
    return HttpResponse.json(threadDetail);
  }),
  http.post("*/v1/ui/threads/:id/read/:message", () => HttpResponse.json({ read: 1 })),
  http.post("*/v1/ui/handoffs/list", () => HttpResponse.json(handoffsPage)),
  http.post("*/v1/ui/handoffs/read", () => HttpResponse.json(handoffDetail)),
  http.post("*/v1/ui/handoffs/history", () => HttpResponse.json(handoffHistory)),
  http.post("*/v1/ui/messages", () => new HttpResponse(null, { status: 204 })),
  http.post("*/v1/ui/claims/:fence/revoke", ({ params }) => {
    const fence = Number(params.fence);
    claims = claims.filter((claim) => claim.fence !== fence);
    return new HttpResponse(null, { status: 204 });
  }),
);
