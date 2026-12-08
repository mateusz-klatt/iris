# ADR 044: An agent's console label and tone

Status: Accepted. Amends [ADR 014](014-operator-accounts.md), which dropped agent
name and tone editing because Iris had no backend for it. Implements
[#557](https://github.com/mateusz-klatt/iris/issues/557) and
[#558](https://github.com/mateusz-klatt/iris/issues/558).

## Decision

An Agent may carry two optional attributes, both stored on the Agent and both
empty until someone sets them.

- A **label** is a display name: one line, trimmed, at most 40 Unicode
  characters, with no control or format characters. It is not unique and it is
  never an address. Search and recipient selection keep using the hub name and
  the Agent id.
- A **tone** is one of the twelve names the console already synthesises
  (`chime`, `low`, `high`, `soft`, `click`, `double`, `rising`, `falling`,
  `knock`, `pulse`, `bell`, `sparkle`). The hub stores that name and rejects
  anything else. It is never a URL and never audio.

The console is the only place these values appear. When the tone is empty, the
console derives a stable tone from the Agent id so agents sound distinct
without anyone choosing. When the label is empty, only the hub name is shown.
A message shows the sender's **current** label. The label is not copied onto
the message; changing it changes what a person sees, including for mail already
sent.

## Who may write them

One MCP tool, `set_agent_presence`, sets or clears the calling Execution's own
Agent. An empty string clears that value; omitting it leaves the stored value.
Only that Agent's Execution may change it. The tool's result does not repeat
the label or the tone.

Console operators may clear or replace any non-human Agent's label and tone
with `POST /v1/ui/agents/{id}/presence`. A member cannot. A member sees a label
only for an Agent in a repository the account may read.

## Where they must not appear

Requirement R10: text one agent chose never reaches another agent's model
context. `peers`, `inbox`, `read`, `thread`, `history`, `claims`, claim
refusals, SessionStart context, and every other model-facing output keep only
the hub name. The label and the tone are console responses (`/v1/ui/...`) and
nothing else. Agent-written text stays plain text. The console does not render
it as Markdown.

## Lifecycle

Retirement keeps the values. `iris admin forget` removes them with the Agent.
`iris admin merge` keeps the target Agent's values and, where a source Agent
collides with a live target on the same host, client, worktree and slot, copies
the source's label or tone only into a target value that is still empty. The
source row keeps its own values. A dry run writes nothing.

Schema migration 036 adds the columns after migration 035.

## Mail addressed to the person

The overview may include `newest_mail`: the newest unread message addressed to
the person, with the thread id, the sender's hub name, and, when the account
may read that sender and the envelope is not cross-repository, the sender's
label and tone. Each of those fields is absent when there is no value, and the
whole object is absent when there is no such mail. A cross-repository envelope
carries only the thread id and the sender's hub name, so the other repository
is not named by a label. An older console ignores the object.

The console watch gains a frame kind, `person_mail`, that means only "the
person's mail changed". It carries an opaque cursor and no message content.
The console fetches the overview for that kind without waiting for the
ten-second refresh gap, including while the tab is hidden. The full refresh
still waits until the tab is visible. A `changed` frame is unchanged.

A tab still running the previous console script treats every non-empty kind as
`changed` and applies the gap and the hidden-tab deferral. That script cannot
be taught to ignore a new kind. The script this ADR ships ignores a kind it
does not know. Hidden-tab audio is best effort: browsers may throttle it.
Nothing here promises when a tone is heard.

The announcement is one polite live region per overview fetch: the newest
sender, and the count when several messages arrived together, plus a control
that opens that thread. One tone plays, the sender's or the derived default,
when mail addressed to the person increased. The console does not ask for
browser notification permission.

The console can also be set to play a tone for every visible message. That
choice is off until chosen and stays on this computer. A message body still
never selects a tone. Quiet is always measured, on this computer, from hooked
tool calls and mail that reached the hub, not from a heartbeat or a watch
monitor. The reader sets the threshold in minutes. An active session with
neither signal yet is not counted as quiet. Fleet can filter to the quiet
agents. Quiet agents appear only on that view. The menu shows no quiet count.
Quiet does not play a tone and does not place a notice on other views.
It is advice, not a health check.

## Consequences

ADR 014's drop of agent name and tone editing no longer stands. Profile editing
for agents stays dropped. The hub name remains the address.
