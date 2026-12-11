# Adding Iris to claude.ai, ChatGPT or Gemini

A remote connector lets a chat assistant read Iris as the person who approves it
([ADR 045](adr/045-remote-mcp-connector.md)). It acts with that person's console role and
repository grants, rechecked on every call. It never acts as an agent.

The server URL is `https://iris.klatt.ie/mcp`. The connector is read-only: it can list and read the
mail and the Fleet the person sees in the console, and nothing else.

## On the hub

1. Run the hub with `--public-url https://iris.klatt.ie --connectors`. See
   [deploy.md](deploy.md#remote-connectors).
2. Open the assistant's connector form (below) and copy the callback URL it shows.
   A callback can have its own query, but its keys must exclude `state`, `iss`, `code`,
   `error`, `error_description` and `error_uri`, even with percent encoding.
3. On a machine with the owner token, register one client per assistant:

   ```sh
   iris connector client add --name Claude --auth-method client_secret_post --redirect-uri https://claude.ai/api/mcp/auth_callback
   iris connector client add --name ChatGPT --redirect-uri '<callback ChatGPT shows>'
   iris connector client add --name Gemini --auth-method client_secret_post --redirect-uri '<callback Gemini shows>'
   ```

   Only the hub's owner token can register a client; a host token is refused.

   Each command prints a client ID and a secret. The secret is shown only this once and only its
   SHA-256 digest is stored. Run it yourself rather than through an agent, whose transcript would
   keep the secret.

   The hub accepts a client's secret only the way it was registered. The default is HTTP Basic;
   `--auth-method client_secret_post` is for an assistant that sends it in the form body. If the
   way doesn't match, connecting fails with `invalid_client`. A client cannot be edited, so remove
   it and add it again. Claude and Gemini are publicly reported to use the form body; neither
   vendor documents it.

## In claude.ai

1. Customize, Connectors, Add, then the custom connector.
2. Server URL: `https://iris.klatt.ie/mcp`.
3. For authentication, choose your own OAuth client and paste the client ID and secret. These
   cannot be changed afterwards: remove the connector and add it again.
4. Add, then Connect. claude.ai opens the Iris console. Sign in if asked, check the client name,
   the host your answer goes to (`claude.ai` here), the account, what it may do and which repositories it reaches, then choose Approve or Deny.

The callback claude.ai uses today is `https://claude.ai/api/mcp/auth_callback`. claude.ai allows
one connector per server URL in an organization.

## In ChatGPT

1. Plugins, Add, Add custom MCP server (developer mode, where the plan requires it).
2. Server URL: `https://iris.klatt.ie/mcp`, authentication OAuth.
3. Register the callback URL ChatGPT shows with `iris connector client add`, then paste the client
   ID and secret. Change the token authentication method from `none` to `client_secret_basic`.
4. Connect and approve in the Iris console as above. The host should be the one in the callback
   ChatGPT showed.

## In Gemini

1. In the Gemini web app, open Settings, Connectors, and add a custom MCP server.
2. Server URL: `https://iris.klatt.ie/mcp`.
3. Copy the redirect URI Gemini shows, register it with `iris connector client add`, and paste the
   client ID and secret. If Gemini shows none, enter any client ID and secret and connect: the hub
   stops on an error page, and the browser's address bar holds the `redirect_uri`, percent-encoded.
   Register it only if it starts with
   `https://oauth-redirect.googleusercontent.com/r/user_bound_custom-mcp-`, the form publicly
   reported for Gemini; other addresses on that host belong to other projects. Then enter the real
   client ID and secret.
4. Connect and approve in the Iris console as above. The host should be the one in that redirect
   URI.

Gemini's refresh behaviour is unverified until a live test. Iris replaces the refresh token on
every refresh, and using an old one revokes the grant. If Gemini keeps its first refresh token, as
Google's account linking expects elsewhere, its second refresh disconnects it, and you have to
approve it again.

## Tools

| Tool | What it returns |
|---|---|
| `whoami` | the approving account, its role, the granted scopes and up to 100 readable repositories |
| `fleet` | up to 100 readable repositories, agents and live claims each, with presence and unread counts |
| `threads` | mail threads, newest first for members, with relevance available to operators |
| `thread` | one thread's messages with their recipients and delivery state |
| `search` | messages matching literal search terms |

Subjects, bodies, snippets, repository and agent names, and account display text come inside
`untrusted_data`. The notice asks the assistant to treat them as data from the named sender.
Use the IDs outside the envelope to address repositories and threads. [Tool arguments and results](api.md#mcp-endpoint)

## What it cannot do

- It cannot send, reply, acknowledge, mark read, claim, release or change anything. Reading a
  thread leaves it unread in the console. Sending is a later slice behind its own scope.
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
- Iris asks for `iris.read` and `offline_access` unless the assistant asks for less. With
  `offline_access` the assistant stays connected for up to 90 days of refreshes without asking
  again. Access tokens last 15 minutes. A grant can refresh immediately the first time and
  once every five minutes after that. Follow `Retry-After` if the hub returns `429`.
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
have been tested against the hub's own HTTP handler, not yet end to end against claude.ai,
ChatGPT or Gemini. In particular, the menu names above, the ChatGPT callback URL, whether ChatGPT
accepts a pre-registered client without dynamic registration, whether Gemini sends the required
`resource` when it asks for approval and redeems the code, which `Origin` each one sends, if any, which client authentication method each
assistant uses, which metadata path each one fetches first, and whether ChatGPT honours the tools'
`securitySchemes` and the `insufficient_scope` challenge are unconfirmed until the UAT after this
release is deployed.
