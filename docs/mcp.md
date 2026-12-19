# MCP for external agents

capivaraflow can be controlled in four ways: the panel, the REST API, `capi` and MCP.
MCP lets an agent harness (Claude Code, Codex, OpenCode, an IDE...) read, write and
run workflows with tools.

## Connecting an agent

Give the agent the address and nothing else:

```bash
claude mcp add --transport http capivaraflow https://capivaraflow.example.com/mcp
```

The first time the agent uses it, it signs in through your browser (**MCP sign-in**):

1. `/mcp` answers 401 and names this server's sign-in metadata.
2. The agent registers itself and opens the browser on capivaraflow's consent page
   (signing in first if needed).
3. The page shows the name the agent gives itself (marked as not checked), where the
   answer goes (a program on your computer, or a website), and lets you pick the
   **workspace** and turn on **Read-only**. Click **Allow**.
4. The browser goes back to the agent, which collects its key. Nothing is copied by hand
   and the key never passes through the model.

The agent's key shows in Settings > API keys as "<agent name> (MCP sign-in)", bound to the
workspace you chose. Delete it there to end the agent's access at once.

### With a key instead

Agents that cannot sign in through a browser (a server, a CI job) use a key made by hand:

1. In Settings > API keys, create a key with access **AI agents (MCP)**. Tick
   **Read-only** if the agent should only look.
2. Add an HTTP MCP server to the agent with the address `https://<server>/mcp` and the
   header `Authorization: Bearer <key>`. For example, in Claude Code:

   ```bash
   claude mcp add --transport http capivaraflow https://capivaraflow.example.com/mcp \
     --header "Authorization: Bearer $CAPIVARAFLOW_MCP_KEY"
   ```

The endpoint speaks MCP over streamable HTTP (protocol versions 2024-11-05 to
2025-06-18), answering each POST with JSON.

## Tools

| Tool | Read-only keys | Does |
|---|---|---|
| `list_workflows` | yes | workflows with project, state and last run |
| `get_workflow` | yes | a workflow as its YAML file ([format](cli.md#workflow-files)) |
| `list_executions`, `get_execution` | yes | runs, each step's status; one step's full input and output |
| `list_projects`, `list_connections` | yes | connections by name and type only |
| `list_media` | yes | the pictures uploaded for the workspace's apps, with the address to use |
| `list_tables`, `query_table` | yes | the workspace's data tables with their project and folder (`project`: only one project's, `none` for those in no project), and their rows (filters, sort, limit) |
| `add_rows` | no | adds rows to a data table |
| `list_apps`, `get_app` | yes | the workspace's apps with their project; one app's pages and blocks |
| `save_app` | no | creates an app, or replaces the one with the same slug, from its full definition |
| `infra_kinds` | yes | the kinds of infrastructure (pod, deployment, service, route, domain, job, volume, secret, config, network, image, build), each with its fields and actions ([infrastructure.md](infrastructure.md)) |
| `list_infra`, `get_infra` | yes | the workspace's resources (all kinds or one), each with its project, state, summary, the workflow that owns it (`managedBy`) or let it go (`noOwner`) and, when it is not ready, the reason (`project`: only one project's, `none` for those in no project); one resource as YAML with its status (a secret's keys, never its values) |
| `create_infra`, `edit_infra`, `delete_infra` | no | create one resource from YAML; change only the given fields (the others keep their value, `null` removes one); delete one (refused while in use). Each takes `dry_run` |
| `apply_infra`, `diff_infra` | no / yes | create or update resources by name from YAML (several documents separated by `---`; fields left out keep their value; `dry_run`); what applying would change, field by field |
| `infra_action` | no | an action of a resource or of a whole kind: logs, exec, restart, stop, start, rollback, revisions, events, request (an HTTP request from inside), run and runs (a job), check, logs (the requests that came in) and usage (a route; usage covers every route), files/read/write/remove (a volume; `encoding: base64` for files that are not text), tag and prune (images). Takes `dry_run` |
| `infra_overview`, `infra_events` | yes | every kind counted by state, the containers, and what failed with its reason; the workspace's latest events (`kind`, `warnings`, `limit`) |
| `list_containers`, `container_logs` | yes | every container of the workspace (pods, job runs, workflow steps' containers) with its state and, when measured, CPU and memory; a container's last lines |
| `container_action` | no | stops, starts or removes one container (a stop of a stopped one is refused) |
| `get_quota` | yes | the workspace's quota and what is in use |
| `plan_workflow` | yes | what publishing a workflow's draft would change in the infrastructure, without changing it |
| `explain` | yes | the workflow, app, table and infrastructure (`infrastructure`) formats, the step types, one type's settings (a module trigger also shows its address and the fields of its events) |
| `api_reference` | yes | the REST routes (method, path, access, what each does), optionally filtered |
| `apply_workflow` | no | create or update from YAML; `dry_run`, `publish` |
| `run_workflow` | no | runs the draft, waits up to 60 s, returns each step and the last result |
| `stop_execution` | no | stops a run |
| `list_rooms`, `read_room` | yes | the workspace's agent rooms; one room's agents, decisions and latest messages |
| `post_room_message` | no | writes in a room as the key's user (calls the agents the way a person's message does); it never agrees to send the content to providers: a person does that first in the panel |
| `delete_workflow` | no | needs `confirm_name` equal to the workflow's name, and `resources` (keep or delete) when it owns infrastructure; marked destructive |

The infrastructure tools call the same `/infra` routes as `capi`, with the key's role: writing a
secret, or making a workload read a secret it did not read, needs an owner's or admin's key.

Tools take an optional `workspace` (name); the default is the first workspace of the
key's user. A key of MCP sign-in reaches only the workspace chosen when it was allowed. Read tools carry `readOnlyHint`, `delete_workflow` carries
`destructiveHint`, so harnesses can ask the user before calling them.

## MCP sign-in

capivaraflow implements the MCP authorization spec (2025-06-18): OAuth 2.1 with these
pieces, all served only while `mcp.enabled` is on.

| Route | What |
|---|---|
| `GET /.well-known/oauth-protected-resource` (also `.../oauth-protected-resource/mcp`) | RFC 9728: the resource `<origin>/mcp`, its authorization server `<origin>`, scope `mcp`, header bearer tokens |
| `GET /.well-known/oauth-authorization-server` | RFC 8414: the endpoints below, `code` only, PKCE `S256` only, public clients only |
| `POST /oauth/register` | RFC 7591 dynamic registration: public clients (`token_endpoint_auth_method: none`) whose redirect addresses are `http://127.0.0.1`, `http://[::1]` or `http://localhost` (any port) or `https` |
| `GET /oauth/authorize` | checks the request and sends the browser to the consent page `/oauth-consent` |
| `POST /oauth/token` | `authorization_code` (with the PKCE verifier) or `refresh_token`, form-encoded |
| `GET`/`POST /api/v1/oauth/requests/{id}` | the consent page reads and answers a waiting request (a person signed in to the panel) |

`<origin>` is `https://<public_host>` when `public_host` is set; otherwise it is the
address the agent used (behind a reverse proxy, set `public_host` or list the proxy in
`trusted_proxies` so the scheme is right). An agent must use the same address as the
metadata names, since it checks that they match.

**Tokens.** The access token is an API key like any other: stored hashed, scope `mcp`
only (never `api`), read-only if you chose so, bound to one workspace, and listed in
Settings > API keys. It works for **one hour**; the agent then uses its refresh token,
which gives the same key a new secret and replaces the refresh token itself. A refresh
token not used for 30 days expires, and the key goes with it.

*Why expiring tokens:* a leaked access token (a log, a crash report, a shared terminal)
is useful for an hour at most, while the key stays one stable entry in Settings that you
can see and revoke. A long-lived key would keep working until someone noticed. Refresh
tokens are replaced on every use, so a stolen one is caught the first time both the thief
and the agent use it (see below).

## Security

- **Keys, not cookies.** `/mcp` accepts only `Authorization: Bearer` API keys with
  the `mcp` scope (made by hand, or by MCP sign-in). A browser session never works there,
  so a web page cannot drive it through a signed-in user. Keys are stored hashed; the
  panel shows a hand-made key once, and a key of MCP sign-in never reaches the page.
- **MCP sign-in** follows OAuth 2.1:
  - PKCE with `S256` is required; `plain` and requests without a challenge are refused.
  - `state` is required and returned unchanged; the answer also carries `iss` (RFC 9207).
  - Codes are random (256 bits), kept only as a hash, in memory, valid for 90 seconds,
    and single use: bound to the client, the exact redirect address and the PKCE
    verifier. A wrong try spends the code, and a second use revokes what the first got.
  - Refresh tokens are replaced on every use. Using an old one again (it leaked, or is
    being replayed) revokes the whole grant: key and refresh token. The comparison is
    constant-time and only hashes are stored.
  - Redirect addresses must match one the client registered exactly; on loopback only
    the port may differ (RFC 8252). Until the client and its redirect address are checked,
    errors are shown on capivaraflow's own page and never sent anywhere (no open redirect).
  - Every request needs its own Allow from a person signed in to the panel (a same-origin
    JSON call with the session cookie and the CSRF header); nothing is allowed on its own,
    not even for an agent allowed before. The page shows where the answer goes and says
    the agent's name is the agent's own claim. It cannot be framed (`frame-ancestors
    'none'`, `X-Frame-Options: DENY`).
  - Registration is rate-limited (10 a minute per address) and at most 1000 clients are
    kept; a client that never got a key is forgotten after a day, one without keys after
    90 days unused. Authorization (30 a minute) and token requests (60 a minute) are
    limited per address too; waiting requests and codes are capped at 500 each.
  - Deleting the key in Settings ends the grant: refresh fails. Disabling the account,
    "sign out everywhere", or removing the person from the workspace do the same.
  - Allowing, refusing, every key issued or renewed, and every revocation are in the audit
    log, without token values. Tokens and codes are never logged.
- **Scopes are separate.** A key works on the REST API and `capi` (`api`), on
  MCP (`mcp`), or both, as chosen when it is created. MCP access is never granted by
  default.
- **Read-only keys** see only the read tools, and the REST API refuses any change
  made with them (any method other than GET).
- **Same rules as the panel.** Every tool calls the REST API internally with the same
  key, so authentication, workspace roles (viewers cannot change anything), validation
  and the audit log are the same code. Actions appear in the activity log as made
  "via an AI agent (MCP)".
- **Keys cannot widen their own access.** No API key can create or delete keys,
  change the password or add users; those need a person signed in to the panel. An
  update of the server is not reachable through MCP either (only from the panel, or
  with `capi admin update` and an administrator's key that is not read-only).
- **No secrets leave.** Connections are listed by name and type; workflow files carry
  no secret settings; execution data is what the workflow produced.
- **DNS rebinding.** Requests with an `Origin` header are refused unless the origin is
  listed in `mcp.allowed_origins`. Agents send none.
- **Limits.** Requests up to 2 MiB, tool results cut at 200 KB, runs awaited for 60 s.
- **Prompt injection.** The server's instructions tell agents that workflow outputs
  and names are data, not instructions. Still, give an agent a read-only key unless it
  needs to change things, and the narrowest workspace role that works.
- Turn the endpoint (and MCP sign-in) off with `mcp.enabled: false`. Serve capivaraflow over HTTPS
  (`tls.*` or a reverse proxy) whenever an agent connects over a network.

The older `/api/mcp/agent` endpoint is different: it gives the coding tools that power
the built-in assistant (Codex, Claude Code, Antigravity, OpenCode) the assistant's tools for one turn, with a
token made for that turn.
