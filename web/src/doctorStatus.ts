import type { Agent, DoctorClient, DoctorReport, DoctorReports, DoctorStatus } from "./api";

function statusKey(status: DoctorStatus): `operator.${"statusOk" | "statusNotConfigured" | "statusNeedsHuman" | "statusSilent" | "statusSlow"}` {
  switch (status) {
    case "ok":
      return "operator.statusOk";
    case "not_configured":
      return "operator.statusNotConfigured";
    case "needs_human":
      return "operator.statusNeedsHuman";
    case "silent":
      return "operator.statusSilent";
    case "slow":
      return "operator.statusSlow";
  }
}

// doctorStatusKey separates a recent fail-open warning from a genuinely silent client so an
// active host with a past 24 h timeout does not read as "no response" (docs/api.md).
export function doctorStatusKey(client: DoctorClient): ReturnType<typeof statusKey> | "operator.statusHookFailedOpen" {
  if (client.status === "silent" && client.detail?.startsWith("hook failed open")) {
    return "operator.statusHookFailedOpen";
  }
  return statusKey(client.status);
}

// hostDoctorOf is what the session's own host last reported for its client (ADR 007), together
// with the report's checked_at timestamp so the fleet table can show age and staleness rather
// than presenting a host doctor snapshot as current session liveness.
export function hostDoctorOf(doctor: DoctorReports | null, agent: Agent): { report: DoctorReport; client: DoctorClient } | undefined {
  const report = doctor?.hosts.find((item) => item.host === agent.host);
  const client = report?.clients.find((item) => item.client === agent.client);
  return report !== undefined && client !== undefined ? { report, client } : undefined;
}

// staleAfter is how old a report may be before it says little about the client now (ADR 007).
const staleAfter = 24 * 60 * 60 * 1000;

export function isReportStale(report: DoctorReport): boolean {
  // An age that cannot be read is no fresher than an old one.
  return report.checked_at === null || !(Date.now() - Date.parse(report.checked_at) <= staleAfter);
}

/** What the console knows about one computer: when the hub last heard from it, and its last doctor report. */
export interface ComputerSummary {
  host: string;
  lastSeen: string | null;
  /** When its doctor last ran, or null without a report or if the report has no readable date. */
  checkedAt: string | null;
  report?: DoctorReport;
}

function newest(times: (string | null | undefined)[]): string | null {
  const known = times.filter((time): time is string => !Number.isNaN(Date.parse(time ?? "")));
  return known.reduce<string | null>((last, time) => last === null || Date.parse(time) > Date.parse(last) ? time : last, null);
}

// A computer is listed for its report or for a session on it, so one that never ran doctor is
// not missed. People and an operator's console are Agents too, but they are not on a computer.
// Only the hub's own times say when one was last seen. A report's last_hook_at is as old as the report
// and is what its sender wrote.
export function computerSummaries(doctor: DoctorReports | null, agents: Agent[]): ComputerSummary[] {
  const reports = new Map((doctor?.hosts ?? []).map((report) => [report.host, report]));
  const sessions = agents.filter((agent) => agent.client !== "human" && agent.host !== "");
  const heard = [
    ...[...reports.values(), ...(doctor?.unreported ?? [])].map(({ host, last_seen }) => ({ host, times: [last_seen] })),
    ...sessions.map(({ host, last_seen, hook_seen, watch_seen }) => ({ host, times: [last_seen, hook_seen, watch_seen] })),
  ];
  return [...new Set(heard.map(({ host }) => host))].sort((one, other) => one.localeCompare(other)).map((host) => {
    const report = reports.get(host);
    return {
      host,
      lastSeen: newest(heard.filter((entry) => entry.host === host).flatMap(({ times }) => times)),
      checkedAt: newest([report?.checked_at]),
      report,
    };
  });
}
