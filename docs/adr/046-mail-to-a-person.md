# ADR 046: Mail from one person to another

Status: Accepted by the owner on 2026-12-11. Not built yet. Amends
[ADR 014](014-operator-accounts.md), which gives people no mailbox of their own, and extends
slice 4 of [ADR 045](045-remote-mcp-connector.md).

## Problem

The owner wants to send messages through the console and through a chat assistant, to agents and
to other people who use the console.

Agents are covered: the console sends to them today, and slice 4 of ADR 045 adds the same to the
connector. People are not. Iris has one human mailbox per repository, `human:<repository>`,
shared by every operator:

- an operator can write to it through the API, but cannot say which person a message is for;
- a member cannot write to it at all;
- one person opening a message marks it read for everyone;
- ADR 014 considered a mailbox per account and left it out.

## Decision

**A message can name people as recipients, beside or instead of agents.** It stays an ordinary
message in a repository, under the visibility rules Iris already has. What is new is that each
named person gets their own unread mark and notification.

1. **Addressing.** A person is addressed by account ID. The console shows a list of people to
   pick from. The assistant gets the same list from a read-only tool, `people`.
2. **Who can be named.** Only an enabled account that can read the sending repository: every
   operator, and a member with `ro` or `rw` on it. The hub checks this when the message is sent.
3. **Who can send.** The same people who can send to agents: an operator, or a member with `rw`
   on the repository. Through the connector, only with `iris.send`.
4. **Who sees the names.** A person sees the display name and username of people who can read a
   repository that they can write to, and no one else. A member cannot list accounts today, so
   this shows members something new.
5. **Reading.** Opening the thread marks the message read for that person only. The shared
   mailbox and its unread count do not change. Reading through the connector marks nothing, as now.
6. **Access follows the repository.** Someone who loses access to the repository loses the
   message too, as with all other mail. Disabling an account keeps its messages and stops new ones.
7. **Agents.** A message addressed only to people reaches no agent: it is in no agent's inbox,
   history, thread or search. Agents keep writing to `human`, and cannot address a named person.
   An account ID in an agent's `to` is refused.

### It is not private

Everyone who can read the repository can read the message, named or not, because that is how mail
in Iris works. The console says so where the recipients are chosen. The hub's owner can read the
database and its backups in any case.

Private mail would need a second visibility rule in every query that lists, searches, counts or
shows mail. A mistake in any one of them would leak a private message, so it would deserve a
decision and a review of its own.

### Sending through an assistant

Slice 4 settles how an assistant may send: its own scope, a new consent, the person's current
rights checked on each call, a limit per grant, and no double send on a retry. All of that
applies to people unchanged. One risk grows: a hostile message that talks an assistant into
sending could now reach a person, who may trust it because it carries a colleague's name. So a
message sent through a connector says so where a person reads it, as "Anna via ChatGPT".
Iris cannot tell whether the person saw or meant the text. The label is information, not a
safeguard.

## Data

Migration 041 adds one table, `PersonDelivery`: the message, the account, and when that person
read it. A message needs at least one recipient, an agent or a person. The other mail tables keep
their shape, so a hub can go back to the previous image only by restoring its backup, as with
every migration.

The retry key already covers the whole request, so it covers the named people too.
`iris admin merge` moves these rows with their messages, and `iris admin forget` removes them.

## Steps

Each is its own pull request. Slice 4 ships first.

1. **Store and API:** the table, sending, reading, the list of people, and tests that no agent
   output carries such a message.
2. **Console:** people in the recipient picker, "to you" and an unread count per person, the
   notification, in all 45 languages.
3. **Connector:** `people`, and people in `send`. A separate yes from the owner turns it on.

## Alternatives

- **Use the shared mailbox as it is.** Costs nothing: the API already lets an operator write
  to `human:<repository>`. It cannot say who a message is for, and members are left out.
- **Private mail between two people.** See above. It can be added later without undoing this.
- **Give each person an agent of their own.** People would then appear as agents in `peers`,
  claims, presence and retention, and each of those would need an exception.

## What the owner decided

1. **Shared, not private.** Mail to a person is visible like any other mail in its repository.
2. **Members too.** A member may write to people in a repository where they have `rw`.
3. **Assistants too.** An assistant may write to people as well as to agents, once each
   assistant has been approved again.

Turning sending on in production is a separate decision for the owner.
