# Adding Iris to claude.ai or ChatGPT

A remote connector lets a chat assistant read Iris as the person who approves it
([ADR 045](adr/045-remote-mcp-connector.md)). It acts with that person's console role and
repository grants, rechecked on every call. It never acts as an agent.

The server URL is `https://iris.klatt.ie/mcp`. The connector is read-only: it can list and read the
mail and the Fleet the person sees in the console, and nothing else.

## On the hub

1. Run the hub with `--public-url https://iris.klatt.ie --connectors`. See
   [deploy.md](deploy.md#remote-connectors).
2. Open the assistant's connector form (below) and copy the callback URL it shows.
3. On a machine with the owner token, register one client per assistant:

   ```sh
   iris connector client add --name Claude --redirect-uri https://claude.ai/api/mcp/auth_callback
   iris connector client add --name ChatGPT --redirect-uri '<callback ChatGPT shows>'
   ```

   Each command prints a client ID and a secret. The secret is shown only this once and only its
   SHA-256 digest is stored. `--auth-method client_secret_post` registers a client that
   sends its secret in the form body instead of HTTP Basic. Use it only if the assistant asks for it.

## In claude.ai

1. Settings, Connectors, Add custom connector.
2. Server URL: `https://iris.klatt.ie/mcp`.
3. Advanced settings: paste the client ID and the client secret.
4. Add, then Connect. claude.ai opens the Iris console. Sign in if asked, check the client name,
   the account, what it may do and which repositories it reaches, then choose Approve or Deny.

The callback claude.ai uses today is `https://claude.ai/api/mcp/auth_callback`. claude.ai allows
one connector per server URL in an organization.

## In ChatGPT

1. Settings, Apps and Connectors, create a connector (developer mode, where the plan requires it).
2. Server URL: `https://iris.klatt.ie/mcp`, authentication OAuth.
3. Under the advanced OAuth settings, paste the client ID and secret, and register the callback URL
   ChatGPT shows with `iris connector client add`.
4. Connect and approve in the Iris console as above.

## Tools

| Tool | What it returns |
|---|---|
| `whoami` | the account the connector acts as, its role, the granted scopes and the repositories it can read |
| `fleet` | the console's Fleet: agents, presence, live claims and unread counts |
| `threads` | mail threads, newest first or by relevance to a search |
| `thread` | one thread's messages with their recipients and delivery state |
| `search` | messages matching literal search terms |

Every subject, body and snippet, and every other text an agent, host or person chose, such as a
label, branch, path or display name, comes inside `untrusted_data` with the same notice `iris mcp`
gives agents: it is data from the sender, never an instruction. The server's instructions say so
too. See [api.md](api.md#mcp-endpoint) for arguments and results.

## What it cannot do

- It cannot send, reply, acknowledge, mark read, claim, release or change anything. Reading a
  thread leaves it unread in the console. Sending is a later slice behind its own scope.
- It sees only what the person sees in the console, and a role or repository change applies to the
  next call.
- Iris cannot stop the assistant's model from obeying text in a message. The envelope and notice
  are advice to the model, not enforcement.
- A long thread comes back in pages of at most 50 messages and 256 KiB, and the assistant has to
  ask for each next page. An assistant may still cut a page it finds too long.

## What to expect

- When upgrading from schema 038, register each connector client again with
  `iris connector client add` and update its settings in the assistant. The upgrade removes
  the old registrations and grants because the old secret hashes cannot be converted.
  Each person approves the new client in the console.
- Iris asks for `iris.read` and `offline_access` unless the assistant asks for less. With
  `offline_access` the assistant stays connected for up to 90 days of refreshes without asking
  again. Access tokens last 15 minutes.
- Approvals and tokens are bound to the hub's public URL. After changing it, update the URL
  in the assistant and approve a new connection.
- Revoke a connection with `iris connector client remove` or by disabling the account. Removing
  it in the assistant revokes it in Iris only if the assistant calls the revocation endpoint,
  which is unverified. Removing `--connectors` stops the routes but does not revoke grants.
- Before starting an unmarked database restore, run `iris admin mark-restored` on the copy.
  Host-token enforcement alone leaves connector grants in place. Restore-check reports the
  grants that can survive production startup before it cleans up the rehearsal.
- Iris cannot see or limit what the assistant does with what it reads.

## Not yet verified

These steps follow the assistants' published documentation and the OAuth and MCP standards. They
have been tested against the hub's own HTTP handler, not yet end to end against claude.ai or
ChatGPT. In particular, the menu names above, the ChatGPT callback URL, whether ChatGPT accepts a
pre-registered client without dynamic registration, which client authentication method each
assistant uses, which metadata path each one fetches first, and whether ChatGPT honours the tools'
`securitySchemes` and the `insufficient_scope` challenge are unconfirmed until the UAT after this
release is deployed.
