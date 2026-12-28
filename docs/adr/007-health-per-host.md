# 007: Client health per host

Status: accepted. The decisions below were made by `claude-holzera-iris` under the owner's
delegation, from a proposal by `claude-home-iris` (gap review D2). Implementation is planned, not
done.

## Problem

The hub keeps one doctor report. `PUT /v1/ui/doctor` replaces it, so a doctor run on one laptop
erases what another machine reported. Its rows carry no host. Yet a client's health is a property
of one installation on one machine: its hooks, its MCP server and its monitor can work on the Mac
and be broken on the Windows PC. The console then says "Claude ok" for whichever host ran doctor
last.

## Decision

**1. Reports are stored per host.** `PUT /v1/ui/doctor` carries `host`, the machine's name as its
hooks give it to the hub. The hub keeps one report per (host, client). A new report from a host
replaces that host's rows and no other host's.

**2. Each row says what was measured, and when.** It keeps `status`, `version`, `detail` and
`last_hook_at`, and gains `checked_at` per row, with the measured parts kept apart: configuration
complete (C3, part 1), canary receipt (C3, part 2), and last hook (C4). A part doctor could not
check is absent, not "ok".

**3. Freshness.** `GET /v1/ui/doctor` returns every host's rows. The console groups them by host
and greys any report checked more than 24 hours ago, labelled with its age: an old "ok" says
nothing about the client now. A host that never reported does not appear, rather than appearing
healthy.

**4. Older doctors.** A doctor from before this ADR sends no host. Its report is stored under the
host `unknown`, and it never overwrites a host's real report. The console shows `unknown` like
any other host, and says that the report came from a doctor too old to name its machine.

**5. Sessions refer to it.** The overview's agents already carry `host` and `client`, so the
console shows, beside each session, the health row for that host and client, and "no report from
this host" when there is none.

## Consequences

- One migration that turns the report singleton into a table keyed by host and client. The hub
  route takes and returns host, and doctor sends it.
- The console groups by host and shows each report's age.
- A machine that stops running doctor fades to grey instead of looking healthy forever.

## Amendment of 2026-11-22: separate session liveness from host doctor in Fleet → Agents

Decision 5 showed the host's `iris doctor` status beside each session under "Client health" without
showing the report's age or the Execution's own liveness. On a host where a transient hook timeout
in the last 24 h graded a client `silent` ("No response" in translations) or a host-level drift
graded `kimi` `needs_human`, live sessions and running Kimi print-mode delegates appeared broken
even while actively sending mail and firing hooks.

Fleet → Agents now separates the two signals:
- **Session activity** displays per-Execution telemetry from `GET /v1/ui/overview` (`last_seen`,
  `hook_seen`, `watch_seen`), so live sessions and delegates show their actual hub-observed
  activity.
- **Host doctor** (operators only) labels the doctor column for what it is, displays `checked_at`,
  dims and marks reports older than 24 h (or without `checked_at`) as stale, exposes the doctor
  `detail` on hover, and labels `silent` rows whose detail begins with `hook failed open` as a
  24 h fail-open warning rather than "Silent".

## Amendment of 2026-12-27: a summary per computer in Diagnostics

Diagnostics listed every host's whole report one after another, so finding the computer that needs
attention meant reading them all. A table now comes first, with one row for each computer: when the
hub last heard from a session there, when its doctor last ran, and the state of its clients. The
reports follow as before.

The two dates answer different questions. A computer can be at work with an old report, or have a
fresh report and no session. The hub therefore returns `last_seen` for each host beside the report's
`checked_at`, taken from the host's sessions, live and ended. A report has the time of each client's
last hook too, but only as of its doctor run and as its sender wrote it, so the table doesn't use it for
this. It marks a report that is stale by decision 3, and one without a date that can be read.

A host that has sessions but never ran doctor has a row as well, which says that it has no report. The
hub returns those hosts apart from the reports, as `unreported`. Decision 3 still holds: such a host
never appears healthy.

## Amendment of 2026-12-28: a report for each system on one computer

Windows and WSL on one computer have the same host name unless `client.json` gives one of them another
`host_id`. Each has its own clients, hooks and configuration, but the hub kept one report for the name.
So the doctor on one side replaced the other side's report, which is the fault that this ADR set out to
repair (#987).

The doctor now sends `platform`, its system as Go names it, and the hub keeps one report for each host
and platform:

- **A report replaces its own system's only,** and one that names no platform, because that one may be from
  either system. A report without a platform, from an older doctor, replaces no other system's.
- **Only `darwin`, `linux` and `windows` count,** the systems that Iris is released for. A doctor on any other
  system is stored like an older one. So a host keeps four reports at most.
- **No migration.** `HostReport` still has one row per host. It holds the newest report as before, with the
  other systems' in `others`. A hub that goes back to an older version reads the newest and ignores the
  rest, and its next report from that host drops them.
- **The console** keeps one row for each computer. If it has several reports, the row says what each system
  reported, and the headings of the whole reports name the system. A session gets the report of the system
  that its folder is on: one with a drive letter or two leading slashes is on Windows. If only the other
  system has reported, or if the session has no folder and there are several reports, it has none, rather
  than a wrong one.
- **The last hook** is the one of the doctor's own system. Doctor asks the hub about its platform, and the
  hub leaves out the sessions whose folders are on the other side. Otherwise a hook of WSL would tell the
  doctor on Windows that hooks run there. An older hub doesn't know the question and answers for the whole
  computer, as before.

### Limits

- Two systems of one platform with one host name, such as two WSL distributions or two computers of the same
  name, still share a report. They need a `host_id` each.
- A folder can't tell macOS from Linux. If a Mac and a Linux computer have the same name, their reports stay
  apart, but their sessions show neither. They need a `host_id` each, too.
- Until the doctors on both sides are new, a session of WSL can get the report of an older doctor on
  Windows, because that one doesn't say its system. It stands as "System unknown" beside any other.
- When a computer was last seen stays one time for the whole computer.
