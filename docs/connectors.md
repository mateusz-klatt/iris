# Adding Iris to claude.ai, ChatGPT or Gemini

A remote connector lets a chat assistant read Iris as the person who approves it
([ADR 045](adr/045-remote-mcp-connector.md)). It acts with that person's console role and
repository grants, rechecked on every call. It never acts as an agent.

The server URL is `https://iris.klatt.ie/mcp`. The connector lists and reads the mail and the Fleet
the person sees in the console. It can write only if the hub and the person allow it: see
[Sending](#sending) and [Handoffs](#handoffs).

The steps in each assistant are as seen on 12 December 2026.

## On the hub

Run the hub with `--public-url https://iris.klatt.ie --connectors`. See
[deploy.md](deploy.md#remote-connectors). With `--connector-self-register` as well, everyone who
signs in to the console can add their own assistant. Without it, only the hub's owner can register
one.

## Get a client ID and a secret

The assistant needs a client ID and a secret from Iris, and Iris needs the callback URL that the
assistant shows in its connector form (below). A callback can have its own query, but its keys must
exclude `state`, `iss`, `code`, `error`, `error_description` and `error_uri`, even with percent
encoding.

The hub accepts a client's secret only the way it was registered: by HTTP Basic, or in the form body
(`client_secret_post`). If the way doesn't match, connecting fails with `invalid_client`. A client
cannot be edited, so remove it and add it again.

### In the console

On a hub with `--connector-self-register`:

1. Open **Account** in the console and go to **Add an assistant**.
2. Choose the assistant and enter the callback URL it shows. For Claude it is already filled in.
3. Enter your Iris password and select **Add assistant**.
4. Copy the client ID and the client secret into the assistant. Iris shows the secret only this
   once. If you lose it, remove the assistant and add it again.

Only you can approve an assistant that you added. You can have ten. **Assistants you added** on the
same page lists them, and removing one disconnects it at once.

Your account has five password attempts in 15 minutes. Adding an assistant uses one, also when the
password is right, and so do signing in and changing the password. When they are used up, wait for the
15 minutes to end.

Changing your password disconnects your assistants but keeps them in this list, so you only approve
them again. Remove any that you don't recognise: someone who knew the old password could have added
it.

### With the owner token

A client that the hub's owner registers is shared: everyone who signs in can approve it, each for
themselves. On a machine with the owner token, register one for each assistant:

```sh
iris connector client add --name Claude --auth-method client_secret_post --redirect-uri https://claude.ai/api/mcp/auth_callback
iris connector client add --name ChatGPT --redirect-uri '<callback ChatGPT shows>'
iris connector client add --name Gemini --auth-method client_secret_post --redirect-uri '<callback Gemini shows>'
```

Only the hub's owner token can do this; a host token is refused. The name is what the consent page
and the console show, as in "Anna via Claude". It may not contain Unicode direction controls, which
could reorder that sentence; the console isolates it as well.

Each command prints a client ID and a secret. The secret is shown only this once and only its
SHA-256 digest is stored. Run it yourself rather than through an agent, whose transcript would
keep the secret. The default way to send the secret is HTTP Basic. Claude and Gemini connect with
`client_secret_post`, as above.

`iris connector client list` shows every client on the hub, the ones people added included, and
`iris connector client remove ID` removes any of them.

## In claude.ai

1. Plugins, Add, Add custom connector.
2. Server URL: `https://iris.klatt.ie/mcp`, then Continue.
3. For the OAuth client, choose your own and paste the
   [client ID and secret](#get-a-client-id-and-a-secret). These cannot be changed afterwards: remove
   the connector and add it again.
4. Add. claude.ai opens the Iris console. Sign in if asked, check the client name,
   the host your answer goes to (`claude.ai` here), the account, what it may do and which repositories it can read, then choose Approve or Deny.
   The list is as of now: the hub checks your access on each call, so the assistant's access changes
   when yours does. A list of more than five repositories starts closed: select its title to open
   it. Each repository shows a short ID from the hub. Those with the same name also show where a
   host reported them to be.

The callback claude.ai uses today is `https://claude.ai/api/mcp/auth_callback`. claude.ai allows
one connector per server URL in an organization.

## In ChatGPT

1. Plugins, Add, Add custom MCP server.
2. For the icon, choose [iris-connector-icon.png](images/iris-connector-icon.png). It is optional,
   and ChatGPT takes only a PNG of at most 10 KB.
3. Server URL: `https://iris.klatt.ie/mcp`, authentication OAuth.
4. Open the advanced OAuth settings. [Get a client ID and a secret](#get-a-client-id-and-a-secret)
   for the callback URL ChatGPT shows, then paste them. Then set the token authentication method to
   `client_secret_basic`: the form changes it by itself when you paste the secret.
5. Create the plugin, connect and approve in the Iris console as above. The host should be the one in the callback
   ChatGPT showed.

## In Gemini

1. In the Gemini web app, open Customise, Connectors, and choose Custom.
2. Server URL: `https://iris.klatt.ie/mcp`.
3. Under Additional settings, Show more, choose Copy redirect URI. It appears once the server URL
   is filled in. [Get a client ID and a secret](#get-a-client-id-and-a-secret) for it and paste them.
   Gemini clears both after a failed attempt.
4. Next, accept Google's notices, and approve in the Iris console as above. The host should be the
   one in that redirect URI.
5. Back in Gemini, keep or change the name and choose Connect. Only this saves the app.

Gemini's refresh behaviour is unverified until a live test. Iris replaces the refresh token on
every refresh, and using an old one revokes the grant. If Gemini keeps its first refresh token, as
Google's account linking expects elsewhere, its second refresh disconnects it, and you have to
approve it again.

## Tools

| Tool | What it returns |
|---|---|
| `whoami` | the approving account, its role, the granted scopes and up to 100 readable repositories |
| `fleet` | up to 100 readable repositories, agents and live claims each, with presence and unread counts; live agents come first |
| `agents` | cursor-paged lookup and listing of readable agents filtered by exact name, literal prefix, repository and state (`live`, `inactive`, `lost`, `ended`, `offline`) |
| `agent` | one readable agent's status (`as_of`, `live`/`state`, timestamps, `unread`, presence) and up to 100 live claims it holds in readable repositories |
| `claims` | cursor-paged lookup and listing of live claims in readable repositories filtered by repository, holder ID or name, covered path, overlapping path subtree, kind and origin |
| `deliveries` | human-sent messages from the last seven days that still have an unacknowledged agent delivery (`unreachable` or `waiting` longer than 15 minutes), without message bodies |
| `threads` | mail threads, newest first for members, with relevance available to operators; each row names up to 32 participants, authors and people, and says when it omits some |
| `thread` | one thread's messages with their recipients and delivery state |
| `receipts` | per-recipient delivery states (`pending`, `inflight`, `acked`, `handled`) for one visible message without changing delivery or read state; `duplicate_of` marks a second copy for the same reader |
| `votes` | votes among agents with their options, ballots and counts, open ones first; read-only, and a result is never anyone's approval |
| `search` | messages matching literal search terms |
| `people` | who can be named on mail from a repository, if the hub and you allow it ([Writing to people](#writing-to-people)) |
| `send` | sends a message to agents, if the hub and you allow it ([Sending](#sending)) |
| `mark_read_to_me` | marks read your own `to_you` deliveries among specific messages in one thread, if the hub (`--connector-mark-read`) and you (`iris.mark_read`) allow it |
| `mark_read` | operator only: acknowledges unread shared `human:<repository>` deliveries in one thread up to an explicit `last_message_id` watermark (`--connector-mark-read`, `iris.mark_read`) |
| `doctor` | operator only: latest `iris doctor` reports uploaded by enrolled hosts (each wrapped in `untrusted_data`) and `host_tokens` posture (`--connector-operate`, `iris.operate`) |
| `revoke_claim` | operator only: force-releases one agent claim by `fence` (`--connector-operate`, `iris.operate`, idempotent) |
| `set_presence` | operator only: sets or clears a non-human agent's console `label` and `tone` by `agent_id` (`--connector-operate`, `iris.operate`) |
| `accounts` | operator only: cursor-paged console accounts and their per-repository `ro`/`rw` grants (`--connector-access`, `iris.access`) |
| `set_account_access` | operator only: replaces another console account's role, `disabled` state and repository grants under `edit_revision` (`--connector-access`, `iris.access`; self-modification is refused) |
| `list_handoffs` | the [handoffs](#handoffs) of one repository: tasks, authors and times, without the texts (`--connector-handoffs`, `iris.handoffs.read`) |
| `read_handoff` | one handoff with its text, as it applies now or as of an earlier time (`--connector-handoffs`, `iris.handoffs.read`) |
| `record_handoff` | leaves the handoff of a task, or updates it (`--connector-handoff-updates`, `iris.handoffs.update`) |

Subjects, bodies, snippets, repository and agent names, and account display text come inside
`untrusted_data`. The notice asks the assistant to treat them as data from the named sender.
Use the IDs outside the envelope to address repositories and threads. [Tool arguments and results](api.md#mcp-endpoint)

## Sending

By default an assistant only reads. To let it write to agents in your name:

1. Run the hub with `--connector-send` beside `--connectors`.
2. Connect the assistant again. If it asks for the `iris.send` scope, the consent page shows
   **Send messages as you where you can send** as its own box, and below it the
   repositories where you have `rw`, which sending would cover. Tick it, then approve. If you leave it unticked, the assistant only reads.

The assistant then has a `send` tool. It takes a repository ID, up to 10 agent IDs, a subject, a
body and, for a reply, a message ID. You need `rw` on the repository and on each recipient's. It
sends at most 10 new messages a minute, and repeating a call within ten minutes sends nothing new.
Those ten minutes count only while the hub runs, so they last longer when it restarts or its computer
sleeps. To send the same words again sooner, change them a little.
Recipients and the console see the message as yours, through that assistant.

**The risk:** the assistant reads messages from others, and one of them may be written to talk it
into sending something. Iris tells the assistant not to, and marks the tool so that a client can ask
you first, but it can enforce neither. Have the assistant ask before each send.

To stop it, remove `--connector-send`, which stops every assistant at once, or disconnect the
assistant on the console's **Account** page and approve it again without the box.

### Writing to people

With `--connector-people` beside `--connector-send`, an assistant can also write to other people
who use the console, and to you. Connect it again: if it asks for the `iris.people` scope,
the consent page has a second box, **Also send messages to people, not only to agents**, which needs
the first. It also lets the assistant list the people there.

- **To another person:** the `people` tool lists who can be named on mail from a repository.
- **To yourself, or from one assistant to another:** your assistants all act as you. Ask the first
  one to send a message to you (`to: ["me"]`), then ask the second to check your mail in Iris
  (`threads` with `to_me`). The second one only needs to read. Iris cannot wake it, so you have to
  ask.

This mail is not private: everyone who can read its repository can read it. It shows which
assistant you sent it through.

## Handoffs

A handoff is a short note in a repository. It says where the work on one task stands, so that another agent
or assistant can go on with it ([ADR 057](adr/057-scoped-notes.md)). To let an assistant use them in your name:

1. Run the hub with `--connector-handoffs`, beside `--connectors` and [`--notes`](deploy.md#notes). Add
   `--connector-handoff-updates` if assistants may record handoffs too. Both are off by default.
2. Connect the assistant again. The consent page has a box of its own for each of the two scopes that the
   assistant asks for. Tick what you want, then approve.

| Scope | What you agree to | Tools |
|---|---|---|
| `iris.handoffs.read` | the assistant lists and reads the handoffs of every repository that you can read | `list_handoffs`, `read_handoff` |
| `iris.handoffs.update` | it also creates and updates handoffs in every repository that you can write to. It needs the first scope | `record_handoff` |

**Your consent covers repositories that you get access to later.** Each call checks what you may do at that
moment, and an operator can limit or stop assistants for a repository. An assistant that you connected before
gets neither scope until you approve it again.

- What it records appears as yours, through that assistant. The repository's agents, and all people with access
  to it, can read it.
- It can record six times in any minute.
- It can't correct, withdraw or delete a handoff. An operator does that in the console.
- It can't see your [preferences](api.md#notes). They have no tool and no scope.

**The risk:** a handoff is text from others, like a message, and can be written to talk the assistant into
something. What the assistant records can mislead an agent in the same way. Iris marks the texts as untrusted
data, but it can't make a model respect that, and it can't tell reliably whether a text holds a secret.

To stop it, remove the switch, which stops every assistant at once, or disconnect the assistant on the
console's **Account** page and approve it again without the box.

## Console state changes and operator tools

Three independent `iris serve` switches (all requiring `--connectors`, off by default, and
independent of `--connector-send`) expose further console operations
([ADR 053](adr/053-connector-console-tools.md); `POST /v1/ui/connector/approve` requires the
matching `allow_*` decision flag and strips any omitted or `false` scope, paired with the
`/#/connect` consent checkboxes from ADR 053 Slice 3):

- **`--connector-mark-read` (`iris.mark_read`, `30/min` per grant):** gated by `allow_mark_read`
  (unticked **Mark messages as read** box on `/#/connect`), granting `mark_read_to_me` for members
  and operators and `mark_read` (with a required `last_message_id` watermark) for operators. Read
  marks cannot be undone.
- **`--connector-operate` (`iris.operate`, operator only, `20/min` writes per grant):** gated by
  `allow_operate` (unticked operator box on `/#/connect`), granting `doctor`, `revoke_claim` and
  `set_presence`, and including claim `fence` numbers in `fleet`, `agent` and `claims` while the
  live account is an operator and `iris.operate` is active.
- **`--connector-access` (`iris.access`, operator only, `10/min` writes per grant):** gated by
  `allow_access` (unticked operator box on `/#/connect`), granting `accounts` and
  `set_account_access`. An assistant cannot modify its approving operator's own account over
  `/mcp`.

Non-operators never receive `iris.operate` or `iris.access`, and every state-changing call records
`ConsoleAction.actor_connector` in the audit table. Removing a `--connector-*` flag stops that
scope immediately on existing tokens without revoking `iris.read`.

## What it cannot do

- Unless the hub and you enable the corresponding optional scopes above, it changes nothing;
  reading a thread or checking receipts never marks mail read. Even with every connector flag on,
  it never acts as an agent session: it cannot acquire or renew agent claims, settle agent
  `Delivery` rows (`ack`), open or cast votes, change passwords, edit your own account's access,
  approve or revoke OAuth grants, or enroll computers.
- It sees only what the person sees in the console, and a role or repository change applies to the
  next call.
- Iris cannot stop the assistant's model from obeying text in a message. The envelope and notice
  are advice to the model, not enforcement.
- A long thread comes back in pages of at most 50 messages and 256 KiB, and the assistant has to
  ask for each next page. An assistant may still cut a page it finds too long.
- The endpoint accepts requests without an `Origin` header for server-to-server use. Browsers
  sending one must use the public origin, `https://claude.ai`, `https://chatgpt.com` or
  `https://gemini.google.com`. This check cannot stop a non-browser client that omits or forges the header.

## What to expect

- When upgrading from schema 038, register each connector client again with
  `iris connector client add` and update its settings in the assistant. The upgrade removes
  the old registrations and grants because the old secret hashes cannot be converted.
  Each person approves the new client in the console.
- Migration 040 keeps registered clients and issued grants. It invalidates pending consent
  links, so start a fresh authorization from the assistant if a consent page was already open.
- A hub restart also ends a consent page left open. Start again from the assistant.
- Set up a fresh connection after changing `--public-url`. The old access token and grant
  are bound to the former MCP resource.
- Iris grants `iris.read` and `offline_access` unless the assistant asks for other scopes. With
  `offline_access` the assistant stays connected for up to 90 days of refreshes without asking
  again. Access tokens last 15 minutes. A grant can refresh immediately the first time and
  once every five minutes after that. Follow `Retry-After` if the hub returns `429`.
- A connection made without `offline_access` stops after 15 minutes. You can tell from the
  consent page: it doesn't say that the assistant can stay connected.
- Approvals and tokens are bound to the hub's public URL. After changing it, update the URL
  in the assistant and approve a new connection.
- Disconnect one of your own assistants on the console's **Account** page, under **Connected
  assistants**. Iris refuses its next request. Removing one that you added, under **Assistants you
  added**, ends its client ID and secret too. The owner can also run
  `iris connector client remove ID`, which removes that registered assistant and disconnects
  everyone who approved it, or disable the account. Removing `--connectors` stops the routes but
  does not revoke grants.
- Removing Iris in ChatGPT, Gemini or claude.ai does not disconnect it in Iris: none of them was
  seen to call the revocation endpoint. Disconnect it on the **Account** page too. If you add it
  again with the same client ID, the new connection replaces the old one. With a new client the page
  lists both, with the time and a short ID to tell them apart.
- claude.ai and Gemini offer no field for an icon. Both show the icon of the registered domain, so
  a hub at `iris.klatt.ie` gets the one of `klatt.ie`. Iris cannot change that.
- Before starting an unmarked database restore, run `iris admin mark-restored` on the copy.
  Host-token enforcement alone leaves connector grants in place. Restore-check reports the
  grants that can survive production startup before it cleans up the rehearsal.
- Iris cannot see or limit what the assistant does with what it reads.

## Seen in production

- **Claude, ChatGPT and Gemini** connect with a client registered beforehand, and read.
- **Scopes:** ChatGPT asks for those in the tools' `securitySchemes` and in an
  `insufficient_scope` challenge. Gemini keeps the ones from when its app was created, so
  after the hub allows a new one, delete the app and add it again with a new client.
- **A new tool** needs only a refresh of the tools in the assistant. A new permission needs a
  new consent.
