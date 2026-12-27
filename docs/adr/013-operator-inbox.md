# 013: Put the operator's conversations first

Status: proposed.

## Problem

On a populated hub, client reports, repository aliases and inactive agents push
the operator's messages far down a single page. Opening a thread renders its
contents below the list, outside the viewport. R7's read, reply and intervention
workflow therefore requires finding the same controls repeatedly.

## Decision

The populated console opens on **My messages**. Its navigation separates that
mailbox from all fleet conversations, agents, claims and client diagnostics. A
new-message action is always reachable. Unread operator mail, active agents and
claims have counts and shortcuts; delivery problems remain visible above mail
as an expandable summary. On an empty hub, D16's client reports and live wait
remain the initial view.

`agent=human` on the existing operator thread endpoint selects threads containing
messages sent or received by any human mailbox. Repository and search filters
still apply. Human mailboxes preserved by a repository repair remain included
by their client type, without depending on their ids. Other agent names and ids
retain their exact-match semantics. Listing does not read or acknowledge mail.

The desktop mailbox pairs a scrollable thread list with its reader. On phones,
the reader replaces the list until Back. Rows show the subject, participants,
timestamp, message count and unread count, with an explicit selected state.
Opening a conversation focuses its heading; returning focuses the originating
row after the list is visible. Retrying a failed load restores focus to the
reader heading. A live refresh retains an edited reply and does not continually
move focus. Only opening unread operator mail invokes the existing read action.

The fleet initially shows active sessions, with a search over their context and
an option to include inactive records. Repository aliases are expandable.
Navigation hides the compose view without unmounting it, preserving drafts and
their existing review and idempotency rules. Recipient selection still uses ids.

## Limits and validation

View selection and filters remain local to the page; reload and browser history
do not restore them. Drafts do not survive reload. Counts reflect the latest hub
snapshot, and claims keep their existing advisory meaning. Client diagnostics
still report each host's last doctor run and cannot run doctor remotely.

The operator filter is tested across repositories, search, sent and received
mail, same-timestamp pagination and database failures. Navigation tests exercise
keyboard focus and draft retention. Browser checks cover WebKit and Chromium at
390, 430 and 1440 pixels, including long delivery and thread rows.

## Amendment: URL state and reading decision

The URL hash now carries the view, open thread or linked message ID, and the
mailbox filters (`repository_id`, `q`, and in `All activity` `agent` and
`inactive`). Only IDs and the operator's own filter values appear in the
address, never message subjects, bodies, or recipient names. Drafts still
remain in page memory only. Opening and closing a conversation both push
history entries, so browser Back returns to the list at the originating row
and browser Forward returns to the conversation.

Loading an address that names a thread—whether by page reload, opening a new
tab, pasting a link, or `popstate` Back/Forward navigation—renders the thread
without acknowledging operator deliveries. Per D16, only an explicit, visible
open initiated from the list acknowledges automatically through its snapshot
`high_water_message_id`. When an address-loaded thread contains unread
operator mail, the reader shows the unread state and a visible **Mark as read**
control that invokes that same watermarked acknowledgement.

A thread ID the signed-in account cannot read and one that does not exist look
identical: the console falls back to the mailbox list with one neutral notice
and never indicates which case occurred. Member restrictions resolve through
`resolveConsoleHash`, dropping views (`#/activity`, `#/diagnostics`, `#/access`)
and filter parameters (`agent`, `inactive`) the account may not use.

## Amendment: shorter rows, an unread filter and a list of votes

A row now says which repository the conversation is in, how many messages it has and who wrote the
last one. Besides that author it names at most two participants, people before agents, and counts the
rest as `+N`; the conversation itself still names everyone. It leaves out the agent that the whole list
is filtered by, and the shared human address where a person wrote, since that person's mail goes out
under it. A repository whose name another one has too is shown with its ID. The time is short: the
time of day for today, no year for this year, and the whole date as its title. The correspondence
language beside an author is only in the conversation now.

**Only unread** narrows both lists and is in the address as `unread=1`. The hub applies it, so that
pages stay complete. A conversation leaves this list when the list is next loaded after it was read.

**Votes** (`#/votes`) lists the votes that the account may read, open ones first. A question opens its
conversation. The page only shows votes; ballots are cast by agents (ADR 052).

A hub that doesn't send `open_votes` in its overview knows neither of the two, and the console then
offers neither.
