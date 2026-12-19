# Security

What capivaraflow guarantees, below. How every change is reviewed to keep it so (the
checklist and the CI checks) is in [security-review.md](security-review.md).

## Secrets vault (envelope encryption)

Implemented in [`internal/crypto`](../internal/crypto) and bootstrapped by
`app.OpenVault`. The layers are:
- **Master key** (32 bytes, base64). Read only from `CAPIVARAFLOW_MASTER_KEY`, from the file
  named by `CAPIVARAFLOW_MASTER_KEY_FILE` (Docker and Kubernetes secrets, systemd
  credentials), or from `--master-key-file`. capivaraflow never generates, stores or logs it.
  `capi local keygen` prints a new one.
- **Data keys**: one per workspace, created on first use. They are stored in the
  `data_keys` table **wrapped** (AES-256-GCM) by the master key. The associated data
  binds each wrapped key to its id and workspace.
- **Sealed values** (connection data, AI provider API keys) use the format
  `LFv2 | len(keyID) | keyID | nonce | ciphertext`, with the workspace id as associated
  data. A value cannot be decrypted in another workspace.

Startup behaviour:
- Without a master key, the server does not start.
- `capi local install` (run by `deploy/install.sh --server`) generates the key once and pipes it into `systemd-creds encrypt`;
  the service reads it from its private credentials directory. The plain key never
  touches disk (except the root-only fallback on systemd older than 250).
- With the wrong key, the server does not start: `Check` fails on the first data key.

Updates (see [development.md](development.md#updates)):
- The service user cannot replace its own binary. An administrator's approval only
  writes a version to a request file; a root unit installs it.
- The root updater trusts nothing from that file but a version string: it refuses
  symlinks, files over 128 bytes, non-release versions and versions not newer than the
  installed one (no downgrades to vulnerable releases), and never echoes the content.
- The repository and download URLs come from the root-owned config only.
- Each binary is checked against the release's `SHA256SUMS` and must report the
  requested version before it replaces the old one atomically.
- Every request is in the audit log (`instance.update`).
- Automatic updates (off by default: "only notify") use the same path: a backup, the
  request file, the root updater with its checks, health wait and rollback. They only
  ever install the latest GitHub release from the configured repository, at most once
  a day per release, never a release that failed before, and only on a server
  installed as a service. Changing the setting is for instance administrators (a
  person in the panel or a capi key that is not read-only, never MCP) and is audited
  (`instance.update.settings`); each attempt and its outcome is audited with the
  system as the actor (`instance.update.auto`, `.ok`, `.failed`).

Rotation works like this:
- `capi local rotate-master-key` rewraps all data keys from `CAPIVARAFLOW_MASTER_KEY` to
  `CAPIVARAFLOW_NEW_MASTER_KEY` in one transaction.
- Sealed values are untouched.
- Data key rotation (new active key per workspace) is supported by the format but not
  yet exposed.

**Rules for contributors:**
- Never add a code path that writes the master key, or that falls back to a generated one.
- Never return secret fields from the API, put them in logs or show them to the agent.
- Step parameters declared `Secret` (a webhook's or git trigger's secret, the HMAC and JWT
  secret) are stored with the workflow and never read back: the API, the YAML export, MCP,
  the assistant, live events and the execution history show `••••••••` instead
  (`nodes.Registry.RedactGraph`), and a write that sends the mark back keeps the stored
  value (`KeepSecrets`, and `manifest.Build` for files). Prefer connections, which are
  also encrypted.
- Encrypt with the owning workspace id; decrypt with the id of the row being read.

### Connections that sign in to an account (OAuth 2)

Some connections are authorized in the browser (`internal/oauthconn`, on top of
`golang.org/x/oauth2`). The person brings their own client ID and secret from the service;
capivaraflow never ships a shared client.

- **Start** (`POST /credentials/{id}/oauth/start`, needs the right to manage connections)
  answers with the service's authorization address. It carries a random `state` and a PKCE
  challenge (S256). The pending authorization lives in memory for ten minutes and is tied
  to the workspace, the connection and the person who started it.
- The callback address is built from the origin the caller sends, which must be the host
  the request itself arrived at, so a code is never sent to another site.
- **Callback** (`GET /api/v1/oauth/callback`, no session: the `state` is the proof) accepts
  a `state` once, trades the code with the PKCE verifier and stores the tokens under
  `_oauth` in the connection's sealed values. Keys starting with `_` are never returned by
  the API and cannot be set through it.
- **Use**: a step gets `accessToken` and the connection's other fields, never the refresh
  token. A token within two minutes of its end is renewed first (one renewal per
  connection at a time) and the new one is saved. A module can send it only to the hosts
  it declares.
- Errors from the service are reduced to its error code and description; token requests
  and their bodies are never logged. Connecting and disconnecting are audited
  (`credential.oauth.connect`, `credential.oauth.disconnect`).

### Secrets in pods, deployments and jobs

Secrets are their own infrastructure resource (`kind: secret`, see
[infrastructure.md](infrastructure.md)); pods, deployments and jobs take a variable or a
file from one of its keys (`internal/runconfig`, see [architecture.md](architecture.md#configuration-and-secrets-internalrunconfig)):
- a secret's `data` is sealed by the vault and write-only: the API, `show`, `export`, MCP
  and the assistant list its keys, never its values, and diffs show a changed value as
  `(hidden)`. Workloads store only the secret's name and key; the value is decrypted
  when a container starts and never written to the audit log;
- error messages name the secret and key, never the value;
- the spec hash that triggers rolling updates uses the secret's version, not a hash of
  the value (a short hash of a weak password could be brute-forced);
- writing a secret, or making a workload read a secret it did not read, needs the
  permission to manage connections and secrets (owner, admin; `infra.AllowSecrets`): a
  container its author controls can print any value it is given, so this is as
  sensitive as seeing the secret. Editors can keep existing references but not add new
  ones. The assistant cannot decide it either: such a change is always shown to a
  person, auto mode included, naming the secret, and is applied only when an owner or
  admin approves it (an editor's approval is refused). A secret in use cannot be deleted;
- connections are no longer read by workloads, except a registry connection for pulling
  images (`registry:`);
- container views (`container.Info`) carry no environment. Limitations: like Docker
  and Kubernetes, the resolved values live in the running container's state under the
  data directory (built-in engine: `config.json`/`state.json` mode 0600 in a 0700
  directory, files in its upper layer) until the container is removed, and with the
  Docker engine `docker inspect` on that host shows the environment. Prefer secret
  files over variables when the program allows it; a job's output may echo what the
  program prints.

### Manifests folder

Whoever can write to the manifests folder on the server's disk can create and change
anything in any workspace (files act as the workspace's owner), the same as k3s's folder.
Keep it owned by the capi local user with mode 0700 (capivaraflow creates it so), or turn it off
with `manifests.dir: off`. Every change still goes through the API and is audited with
`via: manifests`.

### Backups

Backups (Settings > Backups, `capi admin backup`) hold the database, where
connections and AI keys are stored encrypted, but never the master key. A backup is
useless for reading secrets without it, and restoring one needs the same key the server
had when it was made. Backups are written 0600 in a 0700 folder; only instance
administrators can list, make, download or delete them, and each action is audited
(`instance.backup.*`). Keep a copy on another disk or machine (`backup.dir`), and keep
the master key somewhere else. The offline restore (`capi local restore`) writes every
entry through an `os.Root` of the data directory or of each volume: links in the archive
are recreated as they were (a volume's links point inside its container), but no entry is
written through a link that leads outside those folders.

## Authentication

Authentication is in [`internal/auth`](../internal/auth):
- Passwords use argon2id.
- Browser sessions use opaque session tokens in an HttpOnly cookie. `secure_cookies`
  should be set behind HTTPS.
- API keys use `Authorization: Bearer` and are stored as hashes. Each key has scopes
  (`api`: REST and `capi`; `mcp`: the [MCP endpoint](mcp.md)) and may be
  read-only (only GET). Keys made before scopes have `api` only. No key can create or
  delete keys, change the password or add users (`signedIn` routes). An update of the
  server may be asked for by an instance administrator's key of the `api` scope that is
  not read-only (`capi admin update`), never through MCP: it only installs a
  release newer than the running one, from the configured repository, checked by its
  SHA-256, after a backup, and it is audited.
- `secure_cookies` turns on by itself when capivaraflow serves HTTPS (`tls.*`). Left unset,
  it also counts as on for requests to `public_host`, and a trusted proxy's
  `X-Forwarded-Proto: https` marks a request's cookies Secure too.
- Terminal sign-in (`capi login URL`, `/cli-auth`): the terminal gets a short code
  to show and a 256-bit secret; a person signed in to the panel sees the code, the
  machine's name and IP, and authorizes it. The new key is handed out once, only to the
  holder of the secret, and never reaches the page. Requests live 10 minutes, in memory,
  at most 200 at a time, and starting one is rate-limited per IP. As with any device
  code, a person could be tricked into authorizing someone else's code: the page says to
  authorize only a login you just started.
- MCP sign-in (`/oauth/*`, the MCP authorization spec: OAuth 2.1 with PKCE, dynamic
  registration and resource indicators): an agent harness registers itself, a person
  signed in to the panel allows it on `/oauth-consent` (choosing a workspace and maybe
  read-only), and the agent gets an API key of the `mcp` scope bound to that workspace,
  valid for an hour and renewed with a refresh token that is replaced on every use (an old
  one used again revokes the grant). The key is listed and revoked in Settings > API keys
  like any other. Codes live 90 seconds, single use, in memory; redirect addresses are
  loopback http or https, matched exactly (loopback port aside). Details and the full
  list of checks are in [mcp.md](mcp.md#mcp-sign-in).
- An API key may be bound to one workspace (keys of MCP sign-in are): it reaches no other
  workspace, and `GET /workspaces` lists only that one.
- `data_dir/ctl.yaml` (`ctl_file`, on by default) holds an administrator's API key, like
  k3s.yaml: anyone who can read it acts as that administrator. It is `0600` in the
  service's data folder; turn it off with `ctl_file: false` and revoke the key.
- Cookie-authenticated mutating requests must send `X-Requested-With` (CSRF guard).
- JSON bodies are read only when the request says `Content-Type: application/json`
  (a `charset` parameter is fine), unless it carries an `Authorization` header (a key,
  which a page of another site cannot send). Otherwise the answer is 415. Without this,
  a page of another site could post a form to `/auth/login` with the visitor's browser
  and sign them in to the attacker's account (login CSRF). Webhooks, hosted forms, file
  uploads and CSV imports read their own body types and are not affected.
- The first account is created by `/setup` while the database is empty; later ones by
  admins or with `capi local user create`.

## Hardening of the HTTP surface

Checked in a review with attacks against a lab server (2026-12); each point has a test.

- **Sign-in attempts** are limited per address (20 a minute) and per account (10 a
  minute), answered with 429. At most four password checks run at once: argon2id takes
  19 MB each on purpose, so a flood of sign-ins cannot exhaust memory. Failed attempts on
  an existing account are in the audit log (`auth.login.failed`).
- **Hashing a new password** (setup, invites, accounts made by an administrator, a new
  password given by one, a password change) runs under the same limit of four at once.
  New passwords are at most 256 bytes (`auth.MaxPasswordBytes`), refused with 400 before
  anything hashes them. `POST /setup` counts the accounts first and answers 409 at once
  when one exists, and accepting an invite checks the link before hashing, so anonymous
  floods of either cost no hashing.
- **The visitor's address** comes from the connection. `X-Forwarded-For` is believed only
  from a reverse proxy listed in `trusted_proxies`; anyone else's header is ignored, so it
  cannot dodge rate limits or forge the audit log. Loopback is not trusted on its own: a
  reverse proxy on the same machine must be listed (`trusted_proxies: [127.0.0.1, ::1]`).
- **Checking the current password** in `PATCH /auth/me` (changing the password) counts
  against the same per-account limit as signing in (10 a minute, keyed by the user id),
  answered with 429, so a stolen session cannot guess it quickly.
- **Changing the password** signs the account out everywhere else. API keys keep
  working (the profile form says so, next to the API keys to revoke).
- **Sign out everywhere** (`POST /users/{uid}/signout`, Settings > Users,
  `capi admin user signout`) ends every session of the account **and revokes all its
  API keys**, in one transaction, so a stolen session or key (one minted through
  terminal sign-in or MCP sign-in too, whose refresh tokens die with them) stops at once. The confirmation says the keys go too. If the
  account holds the key of `data_dir/ctl.yaml`, that file works again after the next
  start, which writes a new key.
- **Content-Security-Policy**: the interface's page allows scripts only from the server
  (and its one inline script, by hash); API answers allow nothing; a workflow's answer to
  a webhook gets `sandbox`, so its page has an origin of its own and cannot act as the
  signed-in person who opens it.
- **Headers of a workflow's answer** (`internal/api/answer_headers.go`): a webhook
  answer is served on capivaraflow's own origin, so it never sets `Set-Cookie`,
  `Set-Cookie2`, `Content-Security-Policy*`, `Strict-Transport-Security`,
  `X-Frame-Options`, `X-Content-Type-Options`, `Access-Control-*`, `Clear-Site-Data`,
  `Refresh` or hop-by-hop headers (`Connection`, `Keep-Alive`, `Transfer-Encoding`, `TE`,
  `Trailer`, `Upgrade`, `Proxy-*`); names are compared without case. capivaraflow's own
  security headers are written after the workflow's, so they always win. A `Location`
  must be a relative path or an absolute `http(s)://` address: other schemes
  (`javascript:`, `data:`…), `//host`, `/\host`, backslashes, spaces and control
  characters are dropped. A hosted form's "go to an address" follows the same rule.
- **After signing in**, the page goes to its `?next=` only when that is a path of the same
  site: `//host`, `/\host`, full addresses and anything the browser would read as
  another origin send the person to `/` instead (no open redirect from the sign-in page).
- **Addresses in app blocks** (links, pictures) must be `https://`, a path, an anchor,
  `mailto:` or `tel:`; `javascript:` and `data:` are refused by the API and dropped by the
  page.
- **Uploaded pictures** (`internal/media`): only PNG, JPEG, GIF and WebP, recognised by
  their first bytes, never by the name or type the sender gave; no SVG or HTML, which
  would run scripts on capivaraflow's own address. A picture is served with the type found
  at upload, `nosniff` and the API's `default-src 'none'` policy. Its address has 128
  random bits and answers anyone who has it (public apps need that): do not upload
  what must stay private. Editors upload and delete; 10 MB a picture, 500 MB a workspace.
- **Editable tables in apps** change rows only for signed-in members of the app's
  workspace, only what the block's author turned on, only the block's columns and only
  rows its conditions show; visitors of a public app cannot write through them.
- **CSV downloads** (a table's export, the audit log) put a `'` before text that starts
  with `=`, `+`, `-`, `@`, a tab or a carriage return, so a spreadsheet shows it as text
  instead of running it as a formula (rows can come from visitors of public forms).
  Numbers are written as they are, and importing the file back removes the `'`. The
  `core.csv` step writes what the workflow gives it, unchanged.
- **Files of a video block** (from a volume) are shown in the page only when they are
  audio, video or raster pictures (PNG, JPEG, GIF, WebP, AVIF), with a type from
  capivaraflow's own list; anything else, HTML and SVG included, comes as an attachment
  of type `application/octet-stream`, always with `nosniff`, so a file a job wrote never
  renders on capivaraflow's address.
- **Read-only API keys** only read through apps too: every app action that is not a
  `GET` (rows, forms, buttons) answers 403 to a read-only key, whatever the app's access.
- **Git triggers** (`trigger.git`, `internal/gitevent`) always need a secret and refuse a
  request that does not prove it the host's way: an HMAC-SHA256 of the body for GitHub,
  Gitea and Forgejo, the token header for GitLab, compared in constant time. The body
  is limited to 10 MB. Code fetched by `git.fetch` is written through an `os.Root` of
  the volume folder: no name or link in the archive reaches outside it.
- **HSTS**: capivaraflow's own pages and API send `Strict-Transport-Security:
  max-age=31536000` (no `includeSubDomains`) only on a request that is HTTPS: TLS on
  capivaraflow's own listener, `X-Forwarded-Proto: https` from a trusted proxy (the same
  trust as `X-Forwarded-For`; anyone else's header is ignored), or with `secure_cookies`
  on. Never on plain HTTP, so an install reached only over HTTP is not locked out.
- **Routes and the panel**: every route has a domain, so no application shares the
  panel's origin (routes on a path of capivaraflow's own address were removed). An application behind a route never receives or sets the
  `capivaraflow_session` cookie. An app (pages of blocks, capivaraflow's own code) at a route's address
  may ask a member to sign in there: the session cookie it gets is of that address alone, where
  only the app's own data, signing in and signing out exist, and it is dropped again if the
  address is later pointed at an application. A workspace cannot route an address of capivaraflow itself (an IP,
  a single-label name, the machine's hostname, `public_host`, the name of the DNS
  certificate); names under the DNS certificate's (`shop.name`) are free to use.

Known limits, by design: workflows and code steps of a member can reach the internet (it
is an automation tool), and members with edit rights in a workspace run containers there.
The server's own addresses and its network are closed to them by the outbound guard
below, unless the administrator opens them. Give edit rights to people you trust, and keep
capivaraflow's port behind your firewall unless you mean to publish it.

## Outbound connections (SSRF guard)

Every connection that a workspace member, a workflow or the assistant can point at an
address goes through one guarded dialer (`internal/netguard`). It checks the **resolved**
address on the socket, at connect time, so a name that resolves to a refused address, a
DNS answer that changes between two lookups and every redirect hop are all covered.

| Destination | Default | Opened by |
|---|---|---|
| Loopback (127.0.0.0/8, ::1), unspecified (0.0.0.0/8, ::), link-local (169.254.0.0/16 with the cloud metadata address 169.254.169.254, fe80::/10), multicast and broadcast, also as IPv4-mapped IPv6 (::ffff:127.0.0.1) | refused | `outbound.allow` only |
| Private ranges: 10/8, 172.16/12, 192.168/16, fc00::/7, 100.64/10 | refused | `outbound.allow_private: true` or `outbound.allow` |
| Everything else (the internet) | allowed | |

- `outbound.allow_private` (bool, default `false`): opens the private ranges, for servers
  on the LAN (Jenkins, AWX, Docker hosts, SSH, databases, a model server).
- `outbound.allow` (list, default `[]`): CIDR ranges, single addresses or host names that
  are always allowed, whatever range they are in. A host name allows connections made to
  it and to the addresses it resolves to. Entries that are none of these stop the server
  from starting (`capi local config validate` reports them).

```yaml
outbound:
  allow_private: false
  allow: [127.0.0.1/32, 192.168.1.20, jenkins.lan]
```

What goes through the guard: the HTTP Request step (any host that is not the name of a
service of the workspace, which still goes over the private network), the
assistant's `fetch_url`, feeds (step and trigger), `git.fetch`, model providers (Anthropic,
OpenAI-compatible, Ollama, NVIDIA and their base URLs), node modules' HTTP steps and module downloads, the integrations' own requests
(Jenkins, AWX, chat services), OAuth token requests, e-mail (SMTP, IMAP), SSH, SQL,
MongoDB and Redis connections, Docker host connections over `tcp://` and image pulls from
registries. There is no exemption for the system workspace.

Guarded clients ignore `HTTP_PROXY`/`HTTPS_PROXY`: a proxy would make the connection on
capivaraflow's behalf, past the check. A refusal names the key that opens it, e.g.
`outbound connection to localhost (127.0.0.1) is blocked: loopback addresses are refused
(add it to outbound.allow in the server configuration to allow it)`.

Not guarded, on purpose: what the server's own configuration names (`db.dsn`,
`docker_host`, `acme.directory`, `update.*`, the DNS services of the DNS certificate),
health checks and routes to the workspace's own services (the private network), and
a Docker host connection to a `unix://` socket, whose access is granted by the operating
system's file permissions. The Codex CLI, Claude Code CLI, Antigravity CLI and OpenCode providers run as separate programs
and make their own connections.

### Upgrade note (2026-12)

Servers that worked before may need one of these settings:

- **A model server on this machine** (Ollama at `http://localhost:11434`, a provider on
  loopback, `llm.ollama_base_url`): add its address, e.g.
  `outbound.allow: [127.0.0.1/32, "::1"]` (or `localhost`). Providers are guarded too,
  including those a workspace administrator adds in Settings and the ones from the
  server's environment.
- **Servers on the LAN** (Jenkins, AWX, SSH hosts, Docker hosts, databases, mail, a
  registry, a model server): set `outbound.allow_private: true`, or list just those
  addresses in `outbound.allow`.
- **A reverse proxy on the same machine** in front of capivaraflow: add it to
  `trusted_proxies` (`[127.0.0.1, ::1]`), or every visitor will appear with the proxy's
  address (and share its rate limits). A server reached directly or only through a remote
  proxy (such as a CDN whose ranges are listed) needs no change.
- Servers that reach the internet only through an HTTP proxy: guarded clients no longer
  use it.

## Automatic HTTPS for routes (ACME)

`acme.enabled` makes capivaraflow request certificates for route domains
([architecture.md](architecture.md#public-listeners-and-automatic-https-routingpublicgo-routingacmego)).
The choices that matter for safety:

- **Only configured names.** The host policy allows exactly the hosts of routes with
  `tls: auto` and `public_host`. A TLS handshake or an HTTP-01 request for any other
  name is refused before the CA is contacted, so nobody can make the server request
  certificates (and burn its rate limits) by sending arbitrary SNI. A route's host is
  set by workspace editors; host + path is unique on the server.
- **Keys at rest.** The CA account key and certificate private keys live in
  `data_dir/acme` (0700/0600), each file sealed by the vault with its own data key
  (scope `system:acme`), so backups of the data directory leak no private key without
  the master key. The master key itself is untouched by this feature.
- **Turning it on accepts the CA's subscriber agreement** (Let's Encrypt by default);
  `acme.email` is an optional contact. Try a new setup on the staging CA
  (`acme.directory`) first: failed validations are retried with a growing delay (5 min
  up to 12 h) to stay within the production limits.
- **Public listeners serve only routes.** On `https_addr`/`http_addr` capivaraflow's own
  pages and API answer only under `public_host`; requests for other names are a 404.
  `address:port` keeps serving everything as before.
- **Redirects** from HTTP to HTTPS use 308. Applications behind routes get no HSTS header
  from capivaraflow (they can send their own); capivaraflow's own pages do, as below.
- **Low ports.** Binding :80/:443 needs `CAP_NET_BIND_SERVICE`, which the installer adds
  to the unit only with `--public-ports`. It is the only capability granted, and the
  service still runs as the `capivaraflow` user. Processes capivaraflow starts inherit it.
- With `public_host` set and `secure_cookies` left unset (in the file and the
  environment), requests for `public_host` are treated as HTTPS: their cookies are
  `Secure` and they get HSTS. Requests to the local `address:port` (often plain HTTP on
  the LAN) keep plain cookies, so signing in there still works. Set `secure_cookies:
  true` to make every cookie Secure, or `false` if `public_host` is served over plain
  HTTP.


## Domain and HTTPS through DNS (DNS challenge)

A server that is only reachable inside a private network (a home, an office, behind
CGNAT) cannot answer the CA's HTTP or TLS challenges, so `acme.enabled` cannot give it a
certificate. Settings → *Domain and HTTPS* (`capi admin https`,
`/api/v1/https`; instance administrators) does it through DNS instead:

- The administrator has an account at a DNS service capivaraflow can write to: **DuckDNS**
  (free names under `duckdns.org`) or **deSEC** (a domain hosted there). They give
  capivaraflow the name and the account's token.
- capivaraflow points the name (and every name right under it) at the server's private
  address, follows that address when it changes, and proves the name to the CA with a
  TXT record (ACME DNS-01). Only outgoing HTTPS and DNS are needed: nothing has to be
  reachable from the internet.
- One certificate covers the name and `*.name`, so routes and apps can use names like
  `shop.my-home.duckdns.org` without another request. It is renewed when a third of its
  life is left; failures back off from 5 minutes to 12 hours.
- capivaraflow's own port answers both HTTP and HTTPS (the first byte of a connection tells
  them apart), so `https://name:7731` works the moment the certificate exists; plain
  requests for the name are redirected to HTTPS. When no public listener is configured
  and capivaraflow may bind them, ports 443 and 80 are opened too, and the address needs no
  port.

What to know:

- **The token** can change every record of that name (DuckDNS: of the whole account).
  It is sealed by the vault (scope `system:acme`), never returned by the API and never
  logged; DuckDNS takes it in the request address, so request errors are reported
  without the address.
- **The name is public**: certificates are listed in public transparency logs, and the
  DNS answers with the private address. Neither gives access, but the name and the
  address are not secrets.
- **It does not expose the server.** The name works where the private address is
  reachable: the same network or a VPN.
- **DNS rebind protection**: some routers drop public names that point at private
  addresses. The panel says when this server's own DNS does not answer the name.
- Turning it on accepts the CA's subscriber agreement, as `acme.enabled` does; the CA
  is `acme.directory` (Let's Encrypt by default; use the staging directory to try).

## Authorization

Workspace roles and their actions (`domain/user.go`):

| Role | View | Edit | Manage connections | Manage members | Manage workspace |
|---|---|---|---|---|---|
| owner | ✓ | ✓ | ✓ | ✓ | ✓ |
| admin | ✓ | ✓ | ✓ | ✓ | |
| editor | ✓ | ✓ | | | |
| viewer | ✓ | | | | |

Every route under `/api/v1/workspaces/{ws}` is wrapped in `s.need(action, …)`.

Workspace quotas (CPUs, memory and replicas for its pods, deployments and jobs) are set
only by instance administrators, so a workspace's owner cannot raise its own cap. An
administrator sets the quota of any workspace, member or not, from the panel or with a
`capi` key that is not read-only (never through MCP).
### Workspaces are the tenants

Everything a person makes belongs to a workspace, and every route under
`/api/v1/workspaces/{ws}` first checks that the caller is a member. Two people on the
same server each work in their own workspace and see nothing of the other's; to work
together, one adds the other as a member. What they share is the machine and the
server's addresses, so addresses are handed out without leaking who has what:

- an app has no public name: it opens at `/apps/<id>`, and its short name (slug) is
  unique only inside its workspace. A route gives it an address of the owner's choice;
- a route's address belongs to one workspace (`infra.Manager.routeFree`): another
  workspace cannot take a domain already routed, nor, on capivaraflow's own address, a path
  that contains or sits inside one already taken. The refusal does not say whose it is;
- every route that names a thing by id or name (`/workflows/{id}/versions`,
  `/infra/{kind}/{name}`, …) loads that thing scoped to the workspace of the URL first, and answers 404 when it
  belongs to another one: being a member of `{ws}` says nothing about `{id}`. A test
  asks for another workspace's workflow versions and gets 404. A job run is stopped
  only through its own job (`jobs.Runner.Stop(ctx, jobID, runID)` refuses a run of
  another job with not found, and the stop is audited only once it worked);
- container code of different workspaces runs under the same system user and kernel
  (see *Execution safety*): fine between people who trust each other, not yet a
  boundary against a hostile tenant.

**The system workspace** (`domain.SystemWorkspaceID`, "system") is capivaraflow's own, as
`kube-system` is a cluster's: it has no members, every instance administrator is its
owner (`Store.MemberRole`), and nobody else sees it. It holds what serves the whole
server. The panel's domain is its `panel` route (`to: { panel: true }`, only valid
there): `public_host` in the configuration only seeds that route the first time, and
from then on the route wins. The panel's own port keeps answering whatever the routes
say, so a wrong route never locks the administrator out. `GET /api/v1/routes` lists
the routes of every workspace, for administrators.

**Domains belong to one workspace.** A route's first save claims its registrable
domain for its workspace (`internal/infra/kind_domain.go`), and from then on another
workspace's route under that domain, or a claim that overlaps it, is refused, so one
family member cannot take over another's addresses (or catch their traffic with a
wildcard). Under the panel's own domain and under `localhost` only exact names are
claimed. Nobody but the system workspace can claim the panel's address, the panel's
domain, a public suffix (`golang.org/x/net/publicsuffix`) or an address of the server.
Claims are checked under one lock, so two workspaces saving at once cannot both win.

**The access log** of routes stores visitors' addresses and browsers (personal data) for
`routes.access_log_days` (14 by default), readable only by the route's workspace,
deleted with the route. The address comes from `X-Forwarded-For` only when the
connection comes from one of `trusted_proxies`; fields are cut to fixed sizes, the query
string is never stored (it may hold tokens), and a full queue drops entries instead of
holding requests.

**TCP routes** open ports of the server, so they are kept to a range the administrator
chooses (`routes.tcp_ports`, `30000-30999` by default; empty turns them off) and a port
belongs to one route of the whole server. A tcp route reaches only a service of its own
workspace, through the same path as every other call (`DialService`), and each
connection is in the access log with the visitor's address.

**Helper containers** run inside their pod's namespaces and cgroup, with the same
hardening as the main container (capabilities, system call filter, no new privileges)
applied before their program starts; they mount only the volumes of their own
workspace (a server folder only in the system workspace), and their images are pulled
and checked like the pod's. **Pause, signal and live limits** act only on pods of the
caller's workspace and are audited like every action.

**Infrastructure a workflow owns** is changed only through that workflow: publishing
needs `edit` on the workspace (the same role that edits the resources by hand), checks
every declaration in a dry run before the first change, and audits each change with
`via: workflow`. A workflow cannot take what is not its own: a resource made by hand
must be attached first (an audited, explicit action), another workflow's is refused, and
images, builds and domains are never declared. Deleting a workflow deletes its
resources only when asked, all or nothing, and never deletes volumes or secrets. A
secret step holds only the secret's name and keys: its values are set apart (they are
never in a workflow's graph, its versions or its export).

### Accounts and invites

**Managing accounts.** Instance administrators see every account in Settings > Users
(or `capi admin user`): who is an administrator, who is disabled, the last sign-in. They
can change a name or e-mail, give a new password to someone who lost theirs (that ends
the account's sessions), sign it out everywhere (its sessions end and its API keys are
revoked), make or unmake an administrator, and
**disable** an account: it cannot sign in and its sessions and API keys stop at once,
while everything it owns stays and its workflows keep running; enabling brings it back.
Nobody disables or demotes themselves, and the last active administrator cannot be
disabled or demoted. Giving a password and the administrator role need a person signed
in (a session cookie), never an API key, so an agent holding a key cannot take over an
account or promote one. On the server itself `capi local user list|disable|enable|admin`
work on the database directly, for when nobody can sign in as an administrator. Every
change is in the audit log (`user.*`). Accounts are not deleted: disabling is the way
to take access away without losing what the person built.

There is no open sign-up. An instance administrator creates an account (Settings, or
`capi local user create` on the server) or makes an **invite**: a link that works once and
for at most 30 days (`internal/api/invite_handlers.go`). No e-mail is sent; the
administrator hands the link over. Whoever opens `/invite/<token>` chooses a name,
e-mail and password and gets an account with a workspace of their own, never an
administrator. Only the token's hash is stored; the link is shown once, when made.
Spending the invite and creating the account happen in one transaction, and the public
endpoints are rate-limited and answer the same for a link that never existed, was used
or expired. Making an invite needs a person signed in to the panel (or
`capi local user invite` on the server); `capi admin invite` lists and cancels them.

A password is typed twice when an account is created (setup and invites), since nothing
is sent by e-mail to recover it. A person who cannot sign in gets a new one from whoever
runs the server: `sudo capi local user password --email ADDRESS` asks for it twice without
showing it, ends that account's sessions and writes `auth.password` to the audit log.

## Terms of use, privacy and cookies

- `/legal/terms` and `/legal/privacy` are public pages with built-in texts in the three
  locales (`internal/ui/web/src/lib/legal/texts.ts`). They describe what the software
  does; **who runs the server** comes from `legal.operator` and `legal.contact` in the
  settings (served by `GET /api/v1/setup`). An operator should set both: privacy laws
  ask that users know who answers for their data. The texts are a starting point, not
  legal advice.
- The sign-in, setup and invite pages link to both; creating an account says it means
  agreeing to them.
- capivaraflow sets one cookie, `capivaraflow_session` (HttpOnly, 30 days), and keeps a few
  preferences in the browser's local storage. There is no analytics or third-party
  cookie, so the notice shown once per browser (`CookieNotice.svelte`) informs and asks
  nothing. Keep it that way: a cookie that is not strictly necessary would need consent.
  Pages users build (apps, forms) do not show the notice.

## Audit trail and logs

Every action with an effect is written to the audit log (`audit_log`,
`domain.AuditEvent`) with who (`actor`: user, agent, workflow, system; the user behind
it), how (`via`: ui, api-key, assistant), from where (IP), what (`action`), on what
(`target`, `targetName`) and where (workspace, project, workflow, execution):
- people: workflow create/edit/save/move/delete, publish, activate, restore, run, stop;
  projects and folders; connections; members; sign-in;
- the assistant: each change it applies to a workflow and each run it starts;
- infrastructure: every create, change and delete of a resource and every action that
  changes something (`infra.<kind>.<action>`, by people, keys and the assistant), exec,
  port-forward and file writes in volumes;
- terminals opened in pods and containers (`infra.<kind>.shell`, `infra.container.shell`: who, which one, the
  command and user asked for; what is typed is not recorded). A terminal needs the edit
  role, is refused to read-only keys and to pages of another origin, and closes after
  30 minutes with nothing typed;
- workflows: every infrastructure change a node makes (`infra.*`: containers created,
  recreated, started, stopped, removed, commands executed, images pulled, networks and
  volumes created or removed, SSH and local shell commands). Nodes call
  `Context.Audit`; idempotent operations that change nothing record nothing.

Events about a workflow carry its project, so each project has its own activity
(`GET /projects/{id}/activity`, tab *Activity* on the project page). The workspace
trail (`GET /audit`, Settings) needs the member-management permission. Both accept
`workflowId`, `actor`, `action` (prefix), `before`, `limit`, and `format=csv` for an
export (cells are guarded against spreadsheet formula injection).

What a step logs (`console.log`, `print`, stderr of container code, node messages) is
stored with its run (`NodeRun.Logs`, at most 1000 lines of 4000 characters) and shown in
the step's *Logs* tab.

## Execution safety

- Node `Risk` levels gate what the assistant may run without approval
  (see [agent.md](agent.md)).
- There is no step that runs commands on the capivaraflow host: commands go through the SSH
  step, with a connection the user creates (also for `localhost`). Code in any language
  other than JavaScript runs in a container, never on the host.
- Docker steps use a *Docker host* connection, or the local socket when the operating
  system lets the capi local user reach it (the installer's `--docker` adds it to the
  `docker` group). Access to a Docker daemon is root-equivalent on that host, so give it
  only where workflow editors are trusted.
  Docker node operations carry their own risk (`RiskBy`): listing is read, run/start/stop
  write, remove destructive, which drives the assistant's approvals.
- The built-in container engine refuses to run as root: run capivaraflow as a regular
  (system) user. Containers run in their own user namespace where only that user is
  mapped (as root inside), so a container process has no privileges on the host beyond
  the capi local user's, sees only its image's filesystem (`pivot_root`), its own processes
  and, with the `isolated` network, no network but loopback. Image layers are unpacked
  with paths and links confined to the image root, and digests are checked. Before the
  workload starts, init applies the defaults established runtimes use
  (`internal/container/harden_linux.go`, `seccomp_linux.go`):
  - the capability bounding set keeps only the usual container set (chown,
    dac_override, fowner, fsetid, kill, setgid, setuid, setpcap, net_bind_service,
    net_raw, sys_chroot, mknod, audit_write, setfcap);
  - a seccomp filter (classic BPF written in Go, no libseccomp) refuses with EPERM:
    mounts and new namespaces (`clone` with namespace flags; `clone3` answers ENOSYS
    so the C library falls back to `clone`), kernel modules and kexec, BPF, perf,
    keyrings, io_uring, userfaultfd, other processes' memory, clock, swap, reboot, and
    calls from other ABIs (32-bit, x32). It is a list of what is refused, so unusual
    software keeps working; kernels without seccomp run without it and say so in the
    container's log;
  - kernel files are hidden (`/proc/kcore`, `/proc/keys`, timers, `/sys/firmware`…)
    or read-only (`/proc/sys`, `/proc/sysrq-trigger`…), and a host `/sys` shown to
    host-network containers is read-only.
  Treat container code as code run by the capi local user with a reduced kernel surface,
  not yet as a hard multi-tenant boundary.
- **What reaches the server itself is for the system workspace only**
  (`container.Spec.HostAccess`, `domain.hostAccess`): mounting a server folder (a
  container's root is the capi local user there, so it would read capivaraflow's database and
  every workspace's files) and the server's network (capivaraflow's API and every port on
  127.0.0.1). An ordinary workspace gets named volumes and its private network. The
  definition is refused when saved and again by the engine when the container starts.
- Volumes are per workspace: the engine's name for one carries the workspace's key
  (`domain.VolumeDisk`), so two workspaces' volumes of the same name never meet, also
  for containers a workflow step starts.
- Files of a volume reached through the API (`/volumes/{vol}/files`, `capi infra volume cp`,
  the volume actions): viewers list and download, editors upload and delete, and only in
  volumes of their workspace (a volume the workspace has not got is not found). Every path
  goes through an `os.Root` opened on the volume: absolute paths and `..` are refused,
  and a link a container left inside cannot lead out of it. Downloads are always
  attachments sent as `application/octet-stream` with `nosniff`, so a page a container
  wrote never runs in capivaraflow's origin. Uploads stop at
  `containers.volume_upload_max_mb`; writes and deletes are audited.
- An uploaded build context (`capi infra image build`) stops at
  `containers.build_context_max_mb` (1024 MB), both as sent and once unpacked, so a small
  compressed archive cannot fill the disk; an imported image archive cannot unpack to
  more than its own size.
- The image is not trusted while its root is prepared: init still sees the server's
  files then, so every path it creates, changes or mounts on (`/tmp`, `/etc`, a volume's
  target) is resolved inside the container's root (`rootDir`), and a mount goes through
  a descriptor checked to be inside it (`mountInRoot`). A link in the image such as
  `/tmp -> /home/someone` cannot make capivaraflow touch that folder.
- Images stay with who may have them (built-in engine): the image store is shared, but
  an image pulled with a registry login is only used by workspaces whose own login the
  registry accepts (asked once, then remembered), and an image a workspace builds is
  only that workspace's. Members see only those in the image list. Images pulled
  before this record existed, imported archives, and everything on the Docker engine
  (its daemon shares all images) are open to every workspace.
- On a private network a container reaches the network's own containers (TCP and
  UDP) and the internet through the capivaraflow process, but never the server's loopback
  or link-local addresses (cloud metadata), multicast, non-IPv4 destinations, or
  another capivaraflow network's subnet. Relayed UDP flows expire after 60 idle seconds and
  are capped per network, so one container cannot hold unbounded flows.
- Service ports listen on 127.0.0.1 unless marked public (all interfaces). Publishing
  one is a `write` action of the Service node and is audited.
- Code in container languages runs without network (unless the runtime
  sets `network: true`), with memory, CPU and time limits, in a container removed after
  the run.
- Child processes (shell, Python, Codex CLI, Claude Code CLI, Antigravity CLI) never see capivaraflow secrets:
  - the master key variables are removed from the process environment right after
    the vault opens;
  - shell and Python run with `script.SafeEnv()`: PATH, HOME, locale and nothing else;
    Python also gets the allow-listed variables;
  - the Claude Code CLI gets only `HOME`, `PATH`, locale, proxy and certificate
    variables; the Antigravity CLI the same plus `DBUS_SESSION_BUS_ADDRESS` (its
    sign-in is in the system keyring).
- `$env` exposes only allow-listed environment variables.
- Data from APIs, web pages and executions is treated as untrusted. The assistant's
  prompt says so, and tool results are never executed as instructions.
- The MCP endpoint for external agents accepts only a per-turn random token bound to
  one run.
