# ADR 046: Mail from one person to another

Status: Accepted by the owner on 2026-12-11. Not built yet. Amends
[ADR 014](014-operator-accounts.md), which gives people no mailbox of their own, and extends
slice 4 of [ADR 045](045-remote-mcp-connector.md).

## Problem

The owner wants to send messages through the console and through a chat assistant, to agents and
to other people who use the console.

Agents are covered: the console sends to them today, and slice 4 of ADR 045 adds the same to the
connector. People are not. Each repository has one shared human address, `human:<repository>`:

- an operator can write to it through the API, but cannot say which person a message is for;
- a member with a grant can read that mail, but cannot write to it or mark it read;
- when one operator marks it read, it is read for all of them;
- ADR 014 considered a mailbox per account and left it out.

## Decision

**A message can name people as recipients, beside or instead of agents.** It stays an ordinary
message in a repository, under the visibility rules Iris already has. What is new is that each
named person gets their own unread mark and notification.

The owner decided three things:

1. **Shared, not private.** Mail to a person is visible like any other mail in its repository.
2. **Members too.** A member may write to people in a repository where they have `rw`.
3. **Assistants too.** An assistant may write to people as well as to agents, once each
   assistant has been approved again.

Turning sending on in production is a separate decision for the owner.

### It is not private

Everyone who can read the repository can read the message, named or not. The console says so
where the recipients are chosen. The hub's owner can read the database and its backups in any
case.

Private mail would need a second visibility rule in every query that lists, searches, counts or
shows mail. A mistake in any one of them would leak a private message, so it would deserve a
decision and a review of its own.

## Rules

### Sending

- **Who can send.** The same people who can send to agents: an operator, or a member with `rw`
  on the repository.
- **Who can be named.** An enabled account that can read that repository: every operator, and a
  member with `ro` or `rw` on it. An account that is unknown, disabled or out of scope gets the
  same refusal, so a refusal tells the sender nothing about which accounts exist.
- **The repository is explicit.** A send that names people always says which repository it comes
  from. A named person adds no repository to the message's visibility (ADR 004). The agents in a
  mixed send add theirs, under the checks they have today.
- **Naming yourself** is allowed. Naming anyone twice delivers once. Agents and people together
  count against the limit of 100 recipients, and there is at least one.
- **Its own route.** People go through a new send route. The existing decoder ignores fields it
  does not know, so after a rollback an open tab would otherwise send only the agents' half of a
  mixed message and report success.
- **Retries.** The fingerprint covers the whole request with both kinds of recipient. The
  message, both recipient lists and the retry record commit together. An exact repeat rechecks
  the sender's and the recipients' current rights, then returns the accepted result or a plain
  refusal; it never sends again. A changed request under the same key is refused with `409`. The
  old and the new send route share one set of keys per account (ADR 014).

### Replies

- A reply's parent must be visible in the chosen repository, as today.
- The console suggests the parent's author, if that account can still be named, and the person
  confirms the recipients. Only the recipients named in the reply are notified.
- **A reply that brings an agent into a conversation between people starts a new thread.** A
  thread's ID is its first message's ID, so the agent would otherwise learn the ID of a message
  it must not see. This applies to every recipient that is not a person, the shared human
  address included, on both send routes and through the connector, and whenever the parent went
  only to people, even inside a thread that began with agents. The new message carries no
  `reply_to`.

### Agents

A message addressed only to people reaches no agent. It makes no ordinary `Delivery`, wakes
nothing, and is in no agent's inbox, history, thread, search or receipts. On a message that also
goes to an agent, the agent sees the author, as ADR 014 already shows, and nothing about the
named people: no ID, name, count or state. Agents keep writing to `human`. An account ID in an
agent's `to` is refused.

### The list of people

`people` takes one repository and needs the right to write to it. It returns a page of the
accounts that can be named there, each with ID, username and display name, and nothing else.

A thread, receipt or send result shows the named people only to someone who could list them for
the message's own repository; through the connector, that includes holding `iris.people`. A
named person sees "to you" and their own read mark for as long as they can read that repository.
This matters because a member cannot list accounts today.

A connector's `threads` row names at most 32 of a thread's people, first by username, and is
`truncated` when it omits some. Without that bound a thread naming a few thousand people would
exceed the connector's response cap even with `limit: 1`, and could not be listed at all. The
console's own list has no such cap and stays whole.

An open tab may go on showing a person who can no longer be named until it next refreshes. That
reader was already shown the name, and the hub checks every recipient again at the send.

### Reading and notification

- **Marking read** is a new console action. In one transaction it checks the person's rights
  again and marks only their own deliveries, only in the thread and repository they have open,
  and only those the console showed, which it names one by one. A position in the thread would
  not do: a merge can put mail before it that was never shown. Any other ID is ignored, without
  saying which. Their other open tabs then refresh. No other action marks personal mail: not a `GET`, not the connector,
  not the existing action for shared mail, which older tabs still send.
- **New mail for a person** has its own unread count, newest-message field and watch frame. The
  shared count, fields and `person_mail` frame keep their meaning, so an older tab behaves as it
  does now. Only the person named gets the personal alert. Someone who turned on the sound for
  every message still hears this one too, and a named person hears one alert, not two. Personal deliveries never appear in
  the list of delivery problems, which is about agents.

### When access changes

A person's delivery and its read mark last as long as the message. Being disabled, demoted or
removed from the repository hides them; getting access back shows them again as they were, with
no second notification. The repository that counts is the message's current one, so after
`iris admin merge` it is the one merged into. `iris admin forget` removes deliveries with their
messages, counts them in a dry run, and keeps the retry record that stops a repeat.

## Through a chat assistant

Slice 4 settles how an assistant may send: its own scope, the person's current rights checked on
each call, a limit per grant, and no double send on a retry. All of that applies to people too.
Two things are added.

- **A new consent.** Naming people needs a third scope, `iris.people`, besides `iris.send`. A
  grant approved for slice 4 does not hold it, so it cannot begin writing to people on the day
  this ships. While people are off, asking for `iris.people` is refused, so nobody can approve it
  in advance. The read-only `people` tool needs `iris.people` too, with `iris.read`.
- **The sender is marked.** A hostile message that talks an assistant into sending can now reach
  a person, who may trust it because it carries a colleague's name. So it reads "Anna via
  ChatGPT". The assistant's registered name is kept from the moment of sending, shown as
  untrusted text. Iris cannot tell whether the person saw or meant the message. The mark is
  information, not a safeguard.

The person's assistants all act as the person, so mail to oneself is also how one assistant hands
something to another. For that, `send` takes `me` as a recipient, and `threads` takes `to_me` to
keep the threads with mail to the approving person. That filter needs `iris.read` alone.

With `iris.read`, an assistant can read shared mail to people wherever the person who approved it
can. That text stays in the untrusted envelope (R10).

## Data

One new table, `PersonDelivery`, keyed by message and account, with when that person read it.
Its migration takes the next free number when it lands. Going back to the previous image means restoring
a backup from before the upgrade; that path is rehearsed before release.

## Steps

Each is its own pull request. Slice 4 ships first.

1. **Store and API:** the table and the rules above.
2. **Console:** people in the recipient picker, "to you", the personal unread count and
   notification, in all 45 languages.
3. **Connector:** `people`, and people in `send`, off until the owner turns it on with
   `iris serve --connector-people`. It ships before step 2, so that assistants can use it sooner.

The tests each step owes, beyond the ordinary ones:

- people-only and mixed sends: a lost response, changed recipients, lost rights, and a failure
  before commit;
- no agent output carries a people-only message's text, ID or thread, including a reply that
  adds an agent;
- what `people`, threads, search and receipts show to `ro`, `rw`, no grant and a disabled
  account, with a mixed message across two repositories;
- an older tab on a new hub, and a newer tab on a rolled-back one;
- marking read with a hidden earlier message, a newer arrival, rights lost in between, a merge
  in between, and a second open tab;
- merge, forget, demotion and regrant;
- a slice 4 grant and its refreshed token both refused for people.

## Alternatives

- **Use the shared mailbox as it is.** Costs nothing: the API already lets an operator write
  to `human:<repository>`. It cannot say who a message is for, and members are left out.
- **Private mail between two people.** See above. It can be added later without undoing this.
- **Give each person an agent of their own.** People would then appear as agents in `peers`,
  claims, presence and retention, and each of those would need an exception.
