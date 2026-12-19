# AGENTS.md

Guidance for AI coding agents (Claude, Codex, Gemini, local models…) working on
**capivaraflow**. Read this first, then the docs it points to. Keep this file current:
when a change alters a rule, a command or the architecture, update this file and the
matching page in `docs/` in the same commit.

## What capivaraflow is

The product is **capivaraflow**; its command is **`capi`** (the binary is installed as
`/opt/capivaraflow/bin/capi` and linked on the PATH as `capi`). Settings from the
environment are `CAPIVARAFLOW_*`.

A self-hosted, single-binary platform where an AI assistant builds and runs
automations on a visual canvas. It aims to centralise three kinds of work in one tool:

1. **Process workflows**: business rules and integrations (send a message when X happens).
2. **Application development**: the AI assembles real interfaces from prebuilt blocks.
3. **Infrastructure**: containers, servers, networks, deployments.

Pillar 1 is implemented. Integrations beyond the built-in core come as node modules
(a `module.yaml` per product: the official ones in `modules/` come embedded, others are
installed at run time; see [docs/modules.md](docs/modules.md)), so the
binary does not grow with every product. Pillar 2 has started with low-code Apps: pages of blocks
(numbers, charts, tables, forms, buttons) bound to the workspace's tables and workflows,
served at `/apps/<id>` to members or to anyone (a route gives one an address of one's choice). Projects group a workspace's workflows, tables, apps and infrastructure (names stay unique per workspace, so moving between projects changes nothing that refers to them); the panel shows one project or all of them. Pillar 3 (infrastructure) is its own layer on the Infrastructure page, a small
Kubernetes-like model where everything is a flat YAML resource of a kind: pods,
deployments (copies kept running with health checks and rolling updates, each with a
service of the same name), routes (the only way in from outside: a domain or path to a
service or an app), jobs (run to completion, on a schedule or from a workflow), volumes,
secrets, configs, networks, images and builds, all with the same verbs
(`capi infra <kind> list|show|create|edit|delete`, `capi apply`/`diff`; see
[docs/infrastructure.md](docs/infrastructure.md)), on a built-in container engine (no Docker or root needed: private networks with
names and internet run on an embedded network stack, and images are built from a
Dockerfile or a YAML recipe), plus idempotent Container and Docker nodes, a Code block that
runs many languages in containers, plus SSH, AWX and Jenkins nodes. Nothing is switched on by
server flags: code always runs in containers, commands on a host go through SSH, and Docker
is an integration reached through a Docker host connection. The vision and how each pillar will be built are in
[docs/vision.md](docs/vision.md), and the plan is in [docs/roadmap.md](docs/roadmap.md).

## How work is done here

- Code, comments, docs, commit messages and UI keys are written in **English**. Talk to
  the person you are working with in their own language.
- A request says *what* is wanted; the agent explains and implements *how*. Deliver
  working software in small commits and let feedback steer it. Ask only about real
  decisions (product direction, irreversible choices).
- Never ask for, print or commit secrets, and keep personal data (names, e-mail
  addresses, paths of someone's machine) out of code, docs and commits. Downloads of
  large models or new external services need the maintainers' OK.

## Hard rules

- **Nothing is committed straight to `main`.** Work on a branch (`feat/...`, `fix/...`,
  `chore/...`), open a pull request so CI runs, and try the change on a development
  server (never on production). Merge into `main` only when a block that makes sense to
  the people using it is done and tested. **The merge is the release**: when the `VERSION`
  file on `main` holds a version not yet published, CI publishes it. Raise `VERSION` in
  the branch that completes a release; a merge that leaves it alone publishes nothing.
  Production is updated only from a published release.
- **Few releases, each with a batch of changes.** Production restarts on every update and
  every release is one more version for people to follow, so pull requests are merged into
  `main` **without** raising `VERSION`, and the work piles up there, tested. A release is
  its own small pull request that only raises `VERSION`, made when a batch is worth it:
  about **once a week at most**, or when the owner asks for one. The only exception is an
  urgent security fix, which may be released alone at once. Say in each pull request that
  it is "unreleased"; say in the release pull request what the batch brings, in plain words.

- **Every change is reviewed for security before its pull request**, following
  [docs/security-review.md](docs/security-review.md): the code (authorization scoped to the
  workspace, input limits, `internal/netguard` for outbound connections, audited writes)
  *and* everything that could leak in the diff, commit messages, comments, docs, test data
  and error messages (secrets, personal data, details of real servers). Write the review in
  the pull request (the template asks for it). CI's Security workflow (gitleaks and
  `scripts/check-private.sh`) must pass. A new large part gets a full security review.
- **Conventional Commits, in English**:
  - format: `type(scope): summary`;
  - types: `feat`, `fix`, `docs`, `refactor`, `perf`, `test`, `build`, `ci`, `chore`;
  - scopes: package or area (`agent`, `engine`, `crypto`, `ui`, `editor`, `nodes`, `api`, `store`, `cli`, `docs`);
  - body explains the why;
  - no `!` or `BREAKING CHANGE:` before v1: until the first release nothing is promised,
    so changes are just `feat`/`fix`/`refactor` (from v1 on, a breaking change takes them).
- **No copying n8n** (or any other product): take ideas only, never their UI,
  names, layout or code. This is a legal concern. Node names, screens and terms must be
  our own. Existing exception, kept on purpose: the `{{ $json }}` expression
  syntax.
- **Learn from mature projects, write our own.** For the container engine and the
  infrastructure layer, read how Podman, Moby, runc, Buildah or Kubernetes/k3s solve a
  problem (their public source) before building it, then write our own version with only
  what capivaraflow needs, the way k3s is Kubernetes with just the essentials. Understand the
  logic; never copy code.
- **One way in for every feature: the REST API.** The interface, the CLI (`capi`),
  YAML files (`capi apply`/`export`), MCP and the assistant all go through
  `/api/v1`, and the handlers call one service per area (`internal/infra.Manager` for
  infrastructure). Nothing may exist only in the interface: every field is in the REST API
  and in the YAML format (so `apply`/`export` round-trip it), and every action has a CLI
  command or is reachable with `apply`. Handlers never change state themselves; they
  validate, call the service and audit. Every route has an entry in `internal/api/reference.go`
  (served at `GET /api/v1/reference` and by `capi api`); a test fails when one is missing.
- **Every fix and every feature comes with tests, so what was fixed stays fixed.**
  A fix has a test that fails without it (unit, at the level where the bug lived) and,
  when people could see the bug, a browser test (`internal/ui/web/e2e`, Playwright, on a
  desktop and a phone screen) that walks through it. A feature has unit tests for its
  rules and an end-to-end test of its main path (the API driven over HTTP, as the
  `internal/api` tests do, and a browser test when it has a screen). **Coverage: at least
  80% of the Go statements a change adds or edits are run by tests**, and the total
  never falls below `.coverage-baseline` (raise it when it goes up). CI checks both
  (`scripts/covercheck`, `make cover` locally) and runs the browser tests (`make e2e`).
  How to write them: [docs/development.md](docs/development.md#tests).
- **Every screen a change touches is checked on a desktop and on a phone** before its
  pull request: at 1280 px or wider and at 390 px (also 360 px when the screen is dense),
  in the dark and the light theme. Not just "it renders": use it there. Every action
  can be reached and tapped (targets of at least 40 px, nothing hidden behind the
  bottom bar or the keyboard), dialogs and sheets fit and scroll, nothing scrolls the
  page sideways, text and buttons do not overlap or get cut off. A screen that cannot be
  used on a phone is a bug, not a polish item. The checklist is in
  [docs/frontend.md](docs/frontend.md#checking-a-screen-on-desktop-and-phone); the pull
  request says which screens were checked at which widths.
- **Every picture is reviewed before it enters the project** (logo, icons, favicon,
  mascot poses, illustrations, screenshots): follow the checklist in
  [docs/frontend.md](docs/frontend.md#reviewing-pictures) on the picture itself, at full
  size and at the smallest size the panel shows it, and show the owner the result
  before merging. For the capybara the mouth is the usual mistake: it sits inside the
  lower snout, under the nostril, never on the cheek. A picture that fails is fixed
  (regenerated as a picture, never redrawn as SVG) or left out.
- **Permissive licenses only** (MIT, BSD, Apache-2.0, ISC, MPL-2.0 at most). No GPL,
  AGPL, SSPL or BSL dependencies. capivaraflow itself is Apache-2.0 (`LICENSE`).
- **ChatGPT access only through the official Codex CLI**; never use unofficial or
  internal ChatGPT APIs.
- **The master key never touches disk through capivaraflow**. It comes only from
  `CAPIVARAFLOW_MASTER_KEY`, `CAPIVARAFLOW_MASTER_KEY_FILE` or `--master-key-file`. Never add a
  fallback that generates or stores it. See [docs/security.md](docs/security.md).
- **Single self-contained binary**, and it must keep working without external software
  (no Docker, no system libraries): optional integrations degrade gracefully.
- Binary details:
  - Go with `CGO_ENABLED=0`, frontend embedded;
  - workers are goroutines, not separate services;
  - the CLI uses **cobra + viper**.
- The schema is **bun migrations in Go**, in `internal/store/migrations`, one per file
  `<YYYYMMDDHHMMSS>_<what>.go`, working on SQLite, Postgres and MySQL. The first files
  create one resource each (`…_create_users.go`…); a migration that creates a table
  declares its own frozen copy of it, never the row types of `internal/store`. A
  released migration is never edited: a change is a new file (`…_alter_users_add_phone.go`)
  in a transaction, and `internal/store/schema_test.go` must still pass. In
  `internal/store`, one file per resource named after its table holds its row type and
  queries. See [docs/development.md](docs/development.md#database-migrations).
- **Stored data is kept.** A change to the schema, to the stored format of workflows,
  steps, apps or executions, to configuration keys or to data files must keep working
  with what servers already hold (a migration, or reading the old form). Prefer
  additions; ask the owner before a change that cannot keep old data. Recorded
  exception: the infrastructure redesign (pods, deployments, services, routes, jobs,
  volumes, secrets, configs, networks, images) does not keep the old infrastructure
  data: existing infrastructure resources may be wiped on that update. Workflows,
  tables, apps and executions are kept.
- Every user-visible string goes through i18n with **en, pt-BR and es** entries
  (`internal/ui/web/src/lib/i18n/dict.ts`).
- **Documentation moves with the code.** A change that alters what people see or do (a
  command, a flag, a setting, a default, a screen, a step, an install or update path) updates
  in the same pull request every place that describes it: `README.md` (the three
  languages), `AGENTS.md` and the pages in `docs/`, and `deploy/config.example.yaml`. Look
  for the old wording (`grep`) instead of trusting memory, and remove what is no longer
  true. The pull request says which docs changed, or why none had to.
- `README.md` holds three languages (English, Portuguese, Spanish, each a section
  reached from the links at the top): change the three together. It names no other
  product (no container tools, chat apps, AI vendors or coding agents): say what capivaraflow
  does in plain words. Its screenshots (`docs/images/`) come from
  a demo server with made-up data, never from a real install.

## Commands

| Task | Command |
|---|---|
| Build everything | `make build` (frontend, then `dist/capi`) |
| Backend only | `make backend` |
| Frontend only | `make web` |
| Tests | `go test ./...` (`go test -race ./internal/agent` for concurrency) |
| Coverage rule | `make cover` (80% of what the branch changes, total not below `.coverage-baseline`) |
| Browser tests | `make e2e` (Playwright on a throwaway server; first time: `cd internal/ui/web && bunx playwright install chromium`) |
| Full check | `make check` (tests, `go vet`, `svelte-check`) |
| Frontend type-check | `cd internal/ui/web && bun run check` |
| Frontend unit tests | `cd internal/ui/web && bun test src` (pure logic in `*.test.ts`) |
| Run | `CAPIVARAFLOW_MASTER_KEY=$(./dist/capi local keygen) ./dist/capi local run` (throwaway key: only for a scratch data dir) |
| Frontend hot reload | `make dev-web` (Vite proxies the API on :7731) |
| Release binaries | `make web && make release` (Linux amd64 and arm64 + SHA256SUMS in `dist/release`) |
| Publish a release | a pull request that only raises `VERSION` (about once a week, or a security fix), merged into `main`; `.github/workflows/release.yml` builds and publishes it |

The frontend uses **bun**. Before committing, run at least `make cover`, and
`bun run check` and `make e2e` when the UI changed.

## Where things are

```
main.go                 cobra entry point
internal/cli            the root command (root.go: help headings, --context, the hidden older forms: capi server, capi install), `capi self-update` (selfupdate.go: this machine's capi only, refused on a server machine) and `capi local` (this machine's server): the service (install, uninstall, start, stop, restart, enable, disable, status, logs), run (in the foreground), migrate, config, user (create, invite, password, list, disable, enable, admin), keygen, rotate-master-key, recover, restore; version
internal/ctl            the client commands, REST clients (contexts.go: saved server logins in ctl.yaml, the current one, `local`, the target line and the version warning; context_cmds.go: use, status; update.go: `capi admin update [VERSION|list]` on the current context's server; tree.go: the command tree, grouped like the panel (workflow, data, app, infra, room, settings, workspace, admin) with the same verbs list/show/create/edit/delete, and the older top-level forms (workflows, tables, pod…, update, auth, ctl) kept hidden, each saying where it went; commands.go: login, logout, run, logs, export, apply, explain, api; ctl_resources.go, ctl_data.go, ctl_workspace.go: workflows, executions, assistant, tables, apps, connections, providers, workspace, admin; rooms.go: `capi room`; resources.go: `capi infra <kind> <verb>` for every infrastructure kind, built from the catalog, and `capi diff`; infra*.go: `capi infra` (events, top, containers))
internal/manifest       workflows (`workflow:`), apps (`app:`) and tables (`table:`) as simple YAML files (export/apply), and the `explain` references; infrastructure documents (`kind:`) go to internal/infra/resource
internal/config         viper config (flags > env CAPIVARAFLOW_* > YAML > defaults); every key in schema.go
internal/app            composition root (wires everything), vault bootstrap
internal/domain         entities and pure rules (workflow graph, patches, RBAC)
internal/store          bun persistence: one file per resource (row type + queries); migrations/: the schema, one migration per file
internal/engine         workflow executor (queue, workers, readiness scheduling; flow.go: loop bodies, pauses, webhook answers, error workflows; drain.go: finishing running work before a stop)
internal/nodes          Node interface, registry; core/ (logic, data, triggers; transform*.go: data shaping, dates, crypto, formats, files; flow.go, form.go, feed.go: loops, stop, answers, forms, feeds, approvals), native/ (integrations; infra_steps.go: the infra.<kind> steps that declare a workflow's infrastructure and infra.action)
internal/modules        node modules: module.yaml (declarative HTTP or sandboxed JS steps, and triggers: webhook calls at /hooks/m/<workflow id> with a declared handshake and signature, a JS events script, filters and deduplication; trigger.go), the ones that come with capivaraflow (modules/) and those installed at run time from GitHub or a .zip
internal/netguard       the one way out for addresses users choose: a dialer and HTTP client that check the resolved address (loopback, link-local, private ranges refused unless outbound.allow / outbound.allow_private open them); every outbound client of steps, the assistant, providers and connections uses it
internal/oauthconn      connections that sign in to an account (OAuth 2 with PKCE on golang.org/x/oauth2): authorization address, callback, sealed tokens, renewal before use
internal/script         goja JavaScript for expressions and the Code node; Code languages run in containers (runtimes.go)
internal/gitevent       events of git hosts (GitHub, GitLab, Gitea/Forgejo): signature check and one common shape, for the trigger.git step
internal/mailbox        reads a mailbox over IMAP (go-imap, go-message): newest, unread or after a known message; for email.read and trigger.email
internal/media          the workspaces' pictures for apps: uploads checked by their bytes (PNG, JPEG, GIF, WebP), files under data_dir/media, served by id
internal/userdata       the users' own data: tables in an SQLite file per workspace, apart from capivaraflow's database
internal/container      container engines: built-in (namespaces, overlayfs, cgroups v2, gVisor netstack networks; no Docker) and Docker; usage.go: CPU/memory per container (top); imagegc*.go: unused image collection; pod_linux.go: helper containers started by the pod's init; native_control_linux.go: signal, pause/resume (cgroup freezer), limits changed while running
internal/oci            OCI image registry client and layered image store (pull, import, unpack, commit); access.go: which workspaces may use each stored image
internal/build          image build plans from a Dockerfile or capivaraflow's YAML recipe (run by container.Native.Build)
internal/orchestrator   keeps pods and deployments (stored as services) in their desired state (replicas, health, restarts, rolling updates, ports); rollout.go: progress deadline, crash loops, automatic rollback to the last complete revision
internal/routing        routes: proxies a host (exact, wildcard or .localhost) and path to a service, shares traffic among services (split) or sends it to an app; accesslog.go: every request of a route, written in batches; tcp.go: tcp routes (a server port within routes.tcp_ports passed to a service, each connection logged); public :80/:443 listeners with automatic HTTPS (ACME)
internal/dnscert        HTTPS on a private network: a name at a DNS service (DuckDNS, deSEC) pointed at the server and a wildcard certificate proved through DNS (ACME DNS-01); internal/app/dnscert.go wires it (one port for HTTP and HTTPS)
internal/jobs           jobs: containers run to completion, on demand, on a cron schedule or from a workflow; retry.go: retries with back-off; concurrency.go: overlapping scheduled runs (skip, queue, replace)
internal/runconfig      configuration and secrets of pods, deployments and jobs: env and files from secret and config resources, resolved at container start; registry.go: the registry connection (login) each image pull uses
internal/events         event history of infrastructure resources (deployments, pods, jobs, routes…) (Kubernetes-style: type, reason, merged count), coalesced and written in batches
internal/infra          the one place that changes infrastructure (API, CLI, YAML files, MCP, the assistant): Manager with List/Get/Create/Edit/Delete/Apply/Diff/Act/Export over the catalog; kind_*.go: one implementation per kind (workloads, services including those that reach pods by labels, routes and jobs, domains and which workspace owns each, the generic store of volumes/secrets/configs/networks, images and builds); resource/: the catalog of kinds (kinds.go), objects, merge, diff and the reference; projects.go: which project a resource is in; managed.go: infrastructure a workflow owns (its infra.<kind> steps applied on publish, attach/detach, what a deleted workflow lets go); plan.go: what a dry run would make or delete, so a file or a workflow can refer to its own resources
internal/docker         Docker Engine API client (containers, images, networks, volumes, exec)
internal/agent          AI assistant harness: tools, modes, subagents, MCP for external agents; compact.go (small models), summarize.go (conversation summaries, reasoning level)
internal/room           agent rooms: several agents (provider, model, instruction) and people in one discussion; who answers, each agent's context (context.go), rounds, approved tasks through the assistant (tasks.go)
internal/llm            model providers (Anthropic, OpenAI-compatible, Ollama, NVIDIA; Codex CLI, Claude Code CLI, Antigravity CLI and OpenCode adapters)
internal/crypto         envelope-encryption vault
internal/scheduler      trigger activation: cron, webhooks, hosted forms, polling of feeds, Telegram bots and mailboxes (poll.go)
internal/eventbus       in-memory pub/sub for live UI events (SSE)
internal/api            REST /api/v1, SSE, webhooks (hook_handlers.go: module triggers' /hooks/m/), /mcp for external agents (mcp_handlers.go) and its browser sign-in (mcp_oauth.go: OAuth 2.1 metadata, registration, consent, tokens that are API keys), /api/mcp/agent for the assistant
internal/ui/web         SvelteKit SPA (embedded via internal/ui)
internal/autodeploy     the manifests folder: YAML files applied through the API (ctl.Apply in process) when they change: tables, then infrastructure (`kind:`) in one apply, then workflows and apps
internal/backup         backups of the whole server (tar.gz: SQLite database, users' tables, volumes, certificates, modules) on a schedule, and the offline restore
internal/update         release checks and verified self-update (GitHub releases, SHA256SUMS); releases.go: the list of releases; machine.go: whether this machine runs a server
brand/                  the mascot: masters of every pose (mascot/), the reference sheet, the rules (README.md) and tools/ that cut new art and make every icon and picture the product shows
modules/                official node modules, embedded in the binary (one folder per module with module.yaml, scripts and testdata/samples.json; see docs/modules.md)
deploy/install.sh       installs the binary (/opt/capivaraflow/bin as root, ~/.capivaraflow/bin as a user); --server then runs `capi local install` (also `capi local install`)
internal/service        `capi local`: installs capivaraflow as a systemd service under /opt/capivaraflow (user, units, the socket unit that keeps the ports open across restarts, master key; idempotent) and starts/stops/uninstalls it
.github/workflows       CI (tests on pull requests and on main), Security (gitleaks and scripts/check-private.sh on every pull request and push) and releases (Linux amd64/arm64 binaries when main gets a new VERSION)
scripts/                check-private.sh: personal and server data in a change's added lines and commit messages; covercheck/: the coverage rule (changed statements and the total)
internal/ui/web/e2e     browser tests (Playwright): serve.sh starts a throwaway server, auth.setup.ts signs in once, specs run on a desktop and a phone project
docs/                   documentation for humans and agents
```

## Read next

- [docs/architecture.md](docs/architecture.md): how the pieces fit, request and execution flow.
- [docs/development.md](docs/development.md): setup, running, testing, migrations, releases.
- [docs/conventions.md](docs/conventions.md): Go, frontend, i18n, UI design rules.
- [docs/nodes.md](docs/nodes.md): how to add a node or connection type.
- [docs/modules.md](docs/modules.md): node modules: the module.yaml format, installing, limits.
- [docs/cli.md](docs/cli.md): `capi` and the workflow YAML format.
- [docs/infrastructure.md](docs/infrastructure.md): the infrastructure model: kinds, the YAML format, `capi infra <kind> <verb>`, merge rules, REST and MCP.
- [docs/mcp.md](docs/mcp.md): the MCP endpoint for external agents and its security.
- [docs/agent.md](docs/agent.md): the AI assistant, its tools, modes and subagents.
- [docs/frontend.md](docs/frontend.md): UI structure, visual identity, editor.
- [docs/security.md](docs/security.md): vault, auth, RBAC, risk levels.
- [docs/security-review.md](docs/security-review.md): the security checklist for every change and what CI checks.
- [docs/vision.md](docs/vision.md) and [docs/roadmap.md](docs/roadmap.md): where the product is going.
