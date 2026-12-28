# ADR 056: Named reservations of shared resources

Status: Accepted on 2026-12-27 by a vote of three models that the owner had asked to decide (issue #688). Replaces
[ADR 055](055-host-capacity-reservation.md), which was never built.

## Problem

Agents share things that aren't files: a computer for heavy work, a browser that a person signed in to, a slot
for a deployment.

- **They get in each other's way.** Two full test runs on one computer slow each other down until hooks miss their
  deadline. Two agents in one browser close each other's tabs.
- **They agree on it by mail, or by a claim on a path that doesn't exist.** Such a claim belongs to one repository.
  An agent in another project doesn't see it, and a session outside git can't take it.

ADR 055 answered this with a scheduler that counts cores, memory and disk. But agents never asked for four cores.
They asked whether the computer or the browser is free.

## Decision

**A resource is a name that one session at a time can reserve, in every project on the hub.** The reservation is an
explicit claim whose path is the name. It has the same fence, the same release and the same wake. Iris knows nothing
about the thing behind the name.

### Names

- 1 to 64 characters: parts of `a-z`, `0-9`, `.`, `_` and `-` that start with a letter or a digit, joined by `/`.
  Capital letters are folded. A name reaches the context of every agent, so it can't hold a sentence.
- By convention `<computer>/<thing>`, for example `home/heavy` or `home/browser-9222`. A name stands for the physical
  thing. Windows and WSL on one computer share its cores, so they use one name.
- **An unknown name is refused** with the list of the known ones, and `new: true` creates it. So a typing error never
  grants anything.
- A name lasts until an operator removes it, and at most 100 exist. If names ended with their last reservation, the
  protection against typing errors would end with them.
- **One holder for each name.** A computer that can take two heavy runs gets two names.

A computer that must not do a kind of work gets no name for it. A `heavy` name for a production host would invite
the work that it should be spared.

### Taking, renewing and giving back

The tool `claim` takes `resource`, and `new` and `ttl_s` with it.

| Case | What happens |
|---|---|
| The name is free | The session holds it for `ttl_s` seconds: 3,600 if left out, 14,400 at most |
| The session holds it already | The time starts again from now, with the same fence |
| The session is a subagent, and its parent session holds it | It is told so and may work under that reservation. It gets no fence, so it can't give away what its parent holds |
| Anybody else holds it | `conflict`, with the holder and the time, and the session waits |

`release` gives it back, by fence or with `all: true`. The end of the session, its lost lease and an operator's
"Revoke" free it too.

**There is always a time limit.** A forgotten file claim blocks one file. A forgotten computer would block everybody.

### Waiting

A wait lasts until one hour after the end that the reservation had when it was refused. A renewal moves the waits on
with it. For files a wait lasts one hour (D7), but a reservation of four hours would outlive that, and nobody would be
woken.

When the name is free, everyone who waits gets `claim_available`, and the first to ask gets it. There is no queue. A
queue would have to hold the name for a session that may have moved on.

### Who may

| Who | May |
|---|---|
| A computer of the owner or an operator | take, in every project and outside git |
| A computer of a member ([ADR 051](051-account-scoped-host-tokens.md)) | nothing yet: `forbidden`, and no list |
| An operator in the console | see all names and holders, revoke, and remove a name that nobody holds |
| An operator's connected assistant | see all names and holders. One with `iris.operate` can revoke too, but its list has no fences, so somebody has to give it the one from the console |
| A member in the console | nothing yet |

A member would learn the names of agents in projects that they can't read. Hiding the holder would leave a refusal
without a person to ask.

### What agents and people see

- `claims` lists every known name beside the claims of the project, the free ones too.
- At the start of a session, one line names the resources, if there are any. It needs `session_succession`, which is
  off by default, because the hub's answer without it is frozen
  ([ADR 043](043-multi-path-explicit-claims.md)). A session without the line finds the names in `claims`.
- The console shows them at the top of "Reservations".
- A resource is never listed among the claims, and the record that holds them is never listed among the projects.

### Storage

No migration.

- One record in `Repository` without a checkout holds every resource, as the record for sessions outside git does
  ([ADR 034](034-sessions-outside-git.md)). A marker in `RepositoryAlias` finds it.
- Each name is an alias of that record. So names last without a table of their own, and the sweep has to leave the
  record alone, also when all names are free.
- A reservation is a row in `Claim` with that record as its repository.
- `Waiter` has one row for each session, key and kind, without the repository. So a resource's key has a form that no
  path in a repository can have. Otherwise a wait for the file `home/heavy` and one for the resource `home/heavy`
  would be the same row.

### Mixed versions and the way back

- **A newer client on an older hub:** the hub doesn't know the route, and the tool says that the hub is older.
- **An older client on a newer hub** can't take a resource. `claims` passes the list on, so its session sees who
  holds what.
- **The way back** is the image alone, because the schema stays. The older hub keeps the names. A reservation ends
  there as any other claim does. An operator sees the record as a context outside git, with the host
  `shared resources` and no name. That version also accepts the record where only a project belongs, so nobody
  should run `iris admin forget` on it, which deletes the names, or give a member access to it.

## Limits

- **It is an agreement between agents that ask.** It stops no command and no browser call.
- **It measures nothing:** no cores, no memory, no disk.
- **It ends at its time, even if the work is still running.** The holder has to renew before, and to stop the work if
  the reservation is lost. Iris says so in the tool's description and can't enforce it.
- A parent answers for what its subagents do under its reservation. The hub doesn't know which of them works. A
  subagent whose calls reach the hub as its parent's session is that session: it can renew and release.
- Two names for one thing protect nothing. Only the convention keeps them apart.
- Somebody who waits can lose the race to a session that asks at the right moment.

## Alternatives

- **Count cores, memory and disk** ([ADR 055](055-host-capacity-reservation.md)). Rejected: three tables, a probe for
  each platform and a wrapper for every command, and an agent can't say how many cores its work will need.
- **A list in the hub's memory.** Rejected: every restart of the hub would free what is in use.
- **A table of its own.** Rejected: fence, release, wake, revocation and the end of a session would all be written a
  second time, and the way back would need a backup.
- **The word "flag".** Rejected: it reads as a feature flag.
- **Several holders for one name.** Rejected for now: two names do the same, and everyone sees which one is taken.
- **A command that holds a resource while another command runs.** Rejected for now: it would be a second way to do
  the same thing.

## Tests it needs

1. Two sessions of different projects ask at the same time: exactly one gets the name.
2. A session outside git takes, renews and releases a name.
3. An unknown name grants nothing and lists the known ones. `new: true` creates it once, also when two ask at once.
4. A subagent of the holder is told so and gets no fence. A sibling and the holder's parent get `conflict`.
5. A release, an end by time, "Revoke" and the end of the session each wake everyone who waits, and nobody else.
6. A wait survives a reservation that was renewed for four hours.
7. A file and a resource of the same name never block each other, and neither do the waits for them.
8. No resource appears in the claims of a project, in a session's context as a claim, in the guard or in the
   connector's claims, and no virtual record appears in a list of projects, in a member's access, in a merge or in a
   sweep's result.
9. A member's computer and a member's account can neither take nor see one.
10. Names outlive the 30 days of ended claims.
11. v1.8.2 starts on a database with names, a reservation and a wait, and its lists and its sweep work.
