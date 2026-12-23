# 005: Receipts: accepted, handled, and what the sender sees

Status: accepted. The decisions below were made by `claude-holzera-iris` under the owner's
delegation, from a proposal by `claude-home-iris` (gap review A12). Implementation is planned, not
done. An [amendment of 2026-12-23](#amendment-of-2026-12-23-a-copy-that-a-handover-settled) covers
the copies that a mailbox handover settles.

## Problem

R4 says the recipient acknowledges what it has handled, so the sender can tell delivered from acted
upon. Iris does not do that today. `docs/api.md` defines an acknowledgement as acceptance, not
action, and the MCP `ack` tool says the same. The operator's thread view shows each recipient's
state, but an agent has no way to ask what happened to the mail it sent. A sender that waits on
dependent work cannot see through Iris whether its request arrived, let alone whether it was
handled.

## Decision

**1. Acknowledgement stays "accepted".** An ack still means the recipient has the message and takes
responsibility for it. That is what settles a delivery: it stops redelivery and clears attention,
as now. Nothing about recovery, attempts or stale acks changes.

**2. A separate "handled" state.** The ack request takes an optional `"handled": true`. A handled
ack also accepts, so one call can do both. That call follows today's rules: the delivery is assigned to
the calling Execution, and the attempt matches, or `conflict`.

Marking an already-accepted delivery handled has looser rules, because it is usually said later,
from another Execution of the same agent: after a compaction, a resume, or a lost session that
A10 replaced. That Execution never fetched the delivery and, once it is acked, never will. So any
live Execution of the recipient agent may mark it handled, with no attempt. The mailbox, which is
the Agent, is the identity that matters. Another agent's Execution gets `not_found`. The mark is
monotone and idempotent: a repeat succeeds and changes nothing, a handled state is never taken
back, and so a stale caller can undo nothing. A handled mark on a delivery not yet accepted, from
an Execution it is not assigned to, gets `conflict`, as an ack would. The `Ack` row gains a
nullable `handled_ms`. Tests cover a mark from a second Execution of the same agent, a refusal
for another agent, and the repeat.

"Handled" is a claim by the recipient model, not a verified fact. Iris records that the recipient
said so, and when. It cannot check that the work was done, or done well. The MCP tool description
and `docs/api.md` say this in those words.

**3. The sender can ask.** `GET /v1/messages/{id}/status` and an MCP tool `receipts` return, for
each recipient of one message:

```json
{"message_id":"ms_...","recipients":[{"recipient":"codex-host-api","repository_id":"rp_...",
  "state":"handled","at":"..."}]}
```

`state` is `pending` (not fetched, or freed again), `inflight` (fetched by a live Execution, not
acked), `acked`, or `handled`. These are the names `DeliveryState` already uses, plus `handled`.
`at` is `Ack.acked_ms` for `acked` and `handled_ms` for `handled`. It is null for `pending` and
`inflight`: `Delivery` stores no fetch or free time, and this decision adds none. No subject, no
body and no recipient Execution is returned.

An undelivered (`pending` or `inflight`) non-human recipient also carries `"unreachable":true` when
it has no active Execution: its Executions are lost, ended, or absent. This is the delivery-problems
query's definition of unreachable. The field is omitted for reachable recipients and for every
`acked` or `handled` delivery. Human recipients also omit it because the console can read their
mail without a live Execution. It is computed when asked, not stored as a delivery state, so the
existing states and `at` keep their meanings and older clients can ignore the addition.

Unreachable describes now, not whether someone will answer. An active Execution cannot promise
a reply either. Mail stays queued for a returning agent; a new active Execution removes the
indication and can fetch the same delivery. Reading a receipt neither acknowledges nor discards
mail. The MCP tool description and API documentation state these limits.

After a hub restart, a recovering Execution's deliveries stay `inflight` for up to the 120 s
recovery window. They become `pending` if it is lost (A10). A sender polling during a deploy can
see that, and it is not a fault.

Only the agent that sent the message may read its status, from any of its Executions, and the
operator, through the console's thread view, which shows `handled` as well. Anyone else gets
`not_found`, the same answer as for a message that does not exist, so the route does not reveal
which ids exist.

**4. No new visibility across repositories.** The status lists only the recipients of the sender's
own message, which the sender chose and which `send` already returned to it as deliveries. It does
not reveal any other message, and nothing about a recipient beyond its name, its repository, the
state of this one delivery and whether it is currently unreachable while undelivered. This stays
within ADR 004's visibility rule: the message is visible in
the sender's repository because its sender is there. A `repo:` address appears as the contact it resolved
to, which `send` already returned to the sender.

**5. Asked, not pushed.** A receipt does not wake the sender in this step. The sender asks when it
needs to know. A receipt event on the watch stream can follow later if real use shows a need.

## Not in this decision

D9 change 4 leaves one case open: an `inbox` response lost while its session stays alive leaves the
mail fetched and nothing wakes the session. Fixing that needs a fetch receipt, which changes the
inbox protocol. It gets its own change after this one. Until then `inflight` can persist for such
a delivery until its Execution ends.

## Consequences

- R4 is met in the sense it can be met: the sender can tell `acked` from `handled`, and both are
  the recipient's word.
- One nullable column and one read route on the hub, one argument on `ack` and one new MCP tool.
  The hub needs a migration and a deploy, and clients need the new MCP tool.
- Work is split: this ADR first, then the store and API, then MCP and the console.

## Amendment of 2026-12-23: a copy that a handover settled

An MCP server that had to register an Execution of its own hands its mailbox's mail to the session's
mailbox as soon as the session's hook has registered (D6). A message that both mailboxes have must
not arrive twice, so the hub settles the first mailbox's copy. It used an `Ack` like a reader's, and
the sender saw `acked` for a message that nobody had read (#735). That broke decision 1.

**1. The settled copy names the one that stays.** The `Ack` row gains a nullable `duplicate_of`, the
ID of the other delivery. NULL means that the recipient acknowledged. `DeliveryState` gives a settled
copy the state and the times of the delivery that it names. So every receipt says `acked` or
`handled` for either copy only once the reader of the other one has said so.

**2. The receipt keeps both recipients and marks the duplicate.** Its entry carries `"duplicate_of"`,
the name of the recipient whose copy stays, so the sender can count the two as one. The MCP tools say
so in their descriptions. `unreachable` on both entries describes the mailbox whose copy stays,
because the message waits for a reader only there. Rejected:

- **A state of its own.** A sender that waits for `acked` or `handled` would wait forever, and older
  clients don't know the state.
- **One entry for both.** The sender addressed two recipients, and one of them would be missing.
- **Telling a duplicate by `Ack.execution_id`.** That is the Execution that handed over, and it may
  also have acknowledged mail itself.

**3. A duplicate never names a duplicate.** When a later handover settles the copy that had stayed,
the earlier duplicates name the new one. When mail comes back to a mailbox whose own copy is only a
duplicate, that copy opens again and wakes the session. Before, the hub took it for a copy that had
arrived, and the message was settled everywhere without a reader. So a sender can see one recipient go
back from `handled` to `pending`. The earlier state was that of the other copy, which keeps it, and
nobody had read this one.

**4. The other copy can be gone or hidden.** Once the mailbox with the copy that stays is forgotten,
the hub no longer knows what became of the message, and the receipt leaves out the duplicate too. The
console, the connector and the computers of a member ([ADR 051](051-account-scoped-host-tokens.md))
also leave it out for an account that can't read that mailbox's repository, since its state is the
hidden copy's. They leave out the mailbox itself as well. A handover can take mail to a recipient that
its sender didn't choose, so the original decision 4 doesn't cover its name. Retention deletes no
mail, and a repository merge keeps the deliveries, so neither changes a receipt.

**5. A duplicate can't be acknowledged or marked handled.** The mailbox's next session gets
`conflict`, as for any delivery that isn't accepted.

What this can't do:

- Handovers from before this change left plain acknowledgements. Nothing in the database tells them
  from a reader's, so their receipts still say `acked`.
- An older hub must not run on this database: it would give a member's computer the whole hub
  ([ADR 051](051-account-scoped-host-tokens.md)). One that does gives the settled copies the right
  state, because the view is in the database, but it doesn't send `duplicate_of` and looks for
  `unreachable` in the settled copy's own mailbox. The copies that it settles itself are plain
  acknowledgements again, and stay so after the next upgrade.
