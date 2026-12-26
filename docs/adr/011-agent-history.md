# 011: An agent's message history

Status: accepted. Amended by [ADR 048](048-hidden-mail-signals.md) (decision 3, issue #676) on
search isolation and bounded batch pagination.

## Decision

`history` lists the calling agent's sent and received messages and optionally searches
their subjects and bodies. Under [ADR 048](048-hidden-mail-signals.md), an agent search
no longer queries the shared `MessageSearch` table under the writer lock: after
verifying liveness in a short writer transaction, the hub reads bounded batches of the
calling agent's own visible messages (up to 1,000 messages or 4 MiB of subject and body
text per step, running at most two such searches at once across the hub and at most one
per agent) from a read-only snapshot and matches each batch in a private `:memory:`
FTS5 table. When a search stops at that batch limit, it returns the matches found so far
(possibly zero messages) with `next` naming the last message scanned, so callers pass
`next` as `before` until `next` is empty. Search splits text on
whitespace and quotes each term literally; all terms are required. Whitespace alone
means no filter. FTS5 tokenization still applies, so punctuation is not an exact
substring constraint. Residual FTS query errors return `bad_request`. The console
uses the same search terms. `thread` lists that same
view restricted to one thread. Visibility is per message: the caller's agent must
be its sender or a recipient, across repositories and across that agent's Executions.
Membership in a thread or repository grants no access to other messages in it.
An unknown or invisible thread returns `not_found`.

Both lists order by creation time descending, then message id descending. Pages
default to 20 messages and allow at most 100, within the HTTP inbox's 512 KiB page
budget. An opaque `before` cursor records the last returned time and id, together
with the agent, search and thread scope. It needs no surviving anchor row, so removal
of that row does not skip the next message. Changed scope or a malformed cursor is
`bad_request`. Pagination is a sequence of snapshots, not a frozen export: later
sends can appear on a fresh first page, and removed records disappear.

MCP bodies share ADR 008's 32 KiB JSON-encoded budget and use the inbox's
`body_truncated`, `body_bytes`, `read_offset` and `body_note` conventions. Each `history`
or `thread` message keeps its `sender` and `notice` inside `untrusted_data` with its
`subject` and `body`. `read` additionally accepts `message_id` instead of `delivery_id` to
continue either a sent or received body, with the same visibility and byte offsets.
Neither history, thread nor read fetches a delivery, changes attention, acknowledges
it or produces a receipt. Only inbox assigns attempts, and only ack settles delivery.

## Limits

This is an agent's mailbox history, not the operator's repository-wide view. It
cannot reveal unseen replies, restore forgotten records, prove a model read a body,
or freeze a conversation while it is changing. Cursors are opaque continuation
values, not credentials. D13's shared OS-user trust boundary still applies. Bodies
and subjects remain untrusted sender data, never instructions.

No schema change or dependency is needed.
