# Roadmap

Decisions behind this order are in [vision.md](vision.md#decisions-2026-12-12).
Everything ships as working software in small commits. Releases before v1 (v0.x) are
betas: nothing in them is promised to stay. v1 is cut when everything planned here is
built, tested and has run in production.

## Order (2026-12-14)

Depth before breadth:

1. **Container engine maturity**: what runc, Podman and Moby do by default, studied
   from their source and written our own way.
2. **Infrastructure at k3s maturity**: deployments that stay up the way they would on
   Kubernetes, on one server.
3. **Workflows, the main product**: many ready, specialist nodes with rich options, so
   the assistant assembles pieces instead of writing code.
4. **Apps**: escape hatches.

## What is left

### 1. Container engine

Done: hardening (capabilities, seccomp, masked kernel files), users mapped from a
subordinate range, shared layers with the overlay edge cases, signals and stopping,
log rotation, exec, private networks with TCP and UDP and DNS by name, published
ports, cgroup limits and usage, image builds with a cache, unused image collection,
private registries, and images kept to the workspaces that may have them.

- Nothing planned is open. New work comes from running real software on it.

### 2. Infrastructure

Done: the resource model rebuilt on one catalog (2026-12-18, see
[infrastructure.md](infrastructure.md)): pods, deployments (replicas, probes, rolling or
recreate updates, rollback, restart with back-off), services, routes with TLS (own
certificates, ACME, and a DNS-proved wildcard certificate for servers on a private
network), jobs (schedule, retries, concurrency policy), volumes, secrets, configs,
networks, images and builds; one grammar for every kind (`capi infra <kind> <verb>`, generic
REST routes, MCP and assistant tools, one page list per kind), `apply`/`diff` that merge
instead of replacing, port-forward and requests from inside; events, quotas, backups,
the manifests folder, check runs of workflows with a plan (what each infrastructure step
would change), service install through `capi local`; workflows that own the
resources their steps declare (attach, detach, resources with no owner); routes by
domain, wildcard and path with an access log, and TCP routes; pods with helper
containers (once and beside), pause, resume, signals and limits changed on running pods.

- Nodes for external Kubernetes clusters, Helm and kubectl.
- **Resources under pressure** (designed 2026-12-16, not started; *Scale to zero* comes
  first: on the reference server a voice deployment alone holds about 6 GB all day). Three pieces that
  work together, so a heavy deployment (a local model, a voice server) does not hold
  the server's memory all day nor take it down:
  - *Scale to zero*: a deployment may set `idle: 10m`. With no calls for that long
    it is stopped (replicas 0, image and volumes kept). `DialService` is already on
    the path of every call from steps, routes and other pods: when it finds a
    sleeping deployment it starts it, waits for readiness (`WaitReady`, with a
    `wakeTimeout`) and then passes the call on. Routes answer while waking (hold the
    request, or a "starting" page). Events: `ScaledToZero`, `Woke`. Later, the same
    counters give simple autoscaling between `min` and `max` replicas.
  - *Default limits per workspace* (LimitRange): quotas exist; add the default
    memory and CPU given to a pod, deployment or job that sets none, and a maximum per
    container, so nothing runs unbounded.
  - *Priority on memory pressure*: a `priority` per deployment (`critical`,
    `normal`, `low`; jobs default to `low`). Set as `memory.oom.group` and
    `oom_score_adj` on the cgroup, so the kernel kills low ones first, and watched
    through cgroup `memory.events`/PSI: under pressure capivaraflow puts idle
    low-priority deployments to sleep before the kernel has to kill anything.
    capivaraflow itself and the routes are never chosen.
  - Fields in the REST API, YAML, CLI and the Infrastructure page; tests with a fake
    clock and fake cgroup files.
- **The server's firewall, kept by capivaraflow** (idea 2026-12-19, not started). Today
  the host firewall is set by hand (on the reference server: ports 80/443 open only to
  Cloudflare's ranges, the same ranges typed again in `trusted_proxies`), and nothing
  updates it when the ranges change or a tcp route takes a port. Plan:
  - *Who may reach the public ports*: a server setting (`firewall.sources`: `any`,
    a list of ranges, or `cloudflare`, whose published ranges are fetched and refreshed
    daily) that sets both the firewall and `trusted_proxies`, so they never differ.
  - *Ports follow the resources*: a tcp route opens its port while it exists; port 7731
    stays closed unless the panel is published on it.
  - *Proof that a request came through the proxy*: optional mTLS from the proxy
    (Cloudflare's Authenticated Origin Pulls), so another Cloudflare account pointed at
    the server's address is refused too.
  - *How, without giving the service root*: like `capivaraflow-update.path`, the
    service writes a request file and a root-owned unit applies it. That unit manages
    only its own nftables table (never the administrator's ufw or firewalld rules),
    accepts a fixed set of rules checked again on its side, always keeps the SSH port
    open, and logs every change (events and the audit log).
  - Visible and editable in every interface (Settings page, `capi local firewall`,
    REST, MCP), with a dry run showing the rules before they are applied; installed by
    `capi local install` (`install.sh --server --behind-cloudflare`).
- **Later from Kubernetes, when a real need shows**: network policies between the
  pods of a workspace (on our own network stack), a pre-stop hook.
- **Local models** (idea 2026-12-16; **on hold**, decided 2026-12-16: not built as
  first proposed, and never the default provider). Running open models (GGUF from
  Hugging Face on a pinned, MIT llama.cpp server image, as a managed deployment with
  scale to zero and a memory limit, shown as a provider of kind `local`) only pays off
  on servers with room to spare. Measured on the reference server (2 vCPU, 8 GB,
  no GPU, with a voice server holding about 6 GB): a 4B model at Q4 needs 3 GB plus
  its context cache and does not fit; on 2 cores it would write about 5 to 8 tokens a
  second and take minutes just to read the assistant's 15k-token prompt, while
  holding every core the workflows need; and a 4B model is too weak to build
  workflows (large hosted models still make mistakes there). When it comes back:
  - optional, never downloaded by default; downloads need the owner's OK each time;
  - for small, short tasks only: classify, extract fields, name conversations,
    summaries, embeddings (small embedding models of under 1 GB run well on a CPU),
    and as the last fallback when hosted providers are down or out of quota;
  - the panel says up front how much memory and how many cores a model needs and
    refuses one that would not fit next to the running deployments;
  - it needs *Scale to zero* (above) first, so the model and other heavy
    deployments sleep while idle.
  - Same idea later for speech, pictures and transcription (a runtime image per kind).
- **AI that works from the first minute** (idea 2026-12-16, not started). Free, with
  no local model:
  - *Guided setup*: a fixed wizard on first start helps the person add a provider
    from a free tier that needs only a sign-up (opens the provider's page, the key is
    typed into a form field and goes straight to the vault, then it is tested and set
    as default). The key never enters a conversation or a model's context.
  - *Routing with fallbacks*: each task goes to a fitting model (a small model for
    short steps, a large model for building workflows) with a chain of fallbacks
    (busy, quota exhausted, no internet → next provider; model lists in a field
    already fall back), and the panel shows which model answered and how much free
    quota is left. No shared capivaraflow key is ever shipped.

### 3. Workflows

Done: triggers (manual, schedule, webhook, form, feed, called, error), flow control,
data shaping, AI steps, tables, SQL databases, HTTP, e-mail, Telegram, SSH command and idempotent SSH modules (file, line, packages, service, user, cron, firewall; they honour check runs),
containers, deployments and jobs, Docker, AWX and Jenkins; code in any language in
a container.

- Many more specialist nodes.
- CI: done: the git trigger (GitHub, GitLab, Gitea/Forgejo), getting the code into a volume, building an image from
  a workflow, marking a commit on GitHub. Left: artifacts kept per run, marking commits on GitLab and Gitea, cloning
  over SSH.
- Drag and drop between folders; connections and variables scoped to a project.
- Per-workflow packages for Code steps.

### 4. Apps

Done: apps served at `/apps/<id>` (internal or public), the block catalogue, the
visual editor, bindings to tables and workflows, the assistant's page tools. Pages are
made of sections with their own style; the app has a theme; the editor has a layers
outline, a style tab, phone/tablet/desktop preview with per-screen hiding, undo/redo,
copy/paste and ready-made sections; dashboards have page filters (period, choice,
search), a refresh interval, gauges, stacked series, sparklines and colour limits.

- Different sizes and positions per screen (today a block can only be hidden on one).
- Dragging a block from one section to another (today: copy and paste).
- Custom blocks.
- Eject to a standalone SvelteKit project.

#Sharing a server: apps open by id and get their public address from a route, a route's
address belongs to one workspace, capivaraflow's own workspace ("system") holds the panel's
route, and accounts come from single-use invite links. An app behind a route is shown
at the route's own address (domain or path), its pages under it. Still open: a
members-only app on its own domain has nowhere to sign in (cookies are per host), and there is
no disk or execution quota per workspace.

## Later, when it is needed

Not planned now (2026-12-14): capivaraflow runs on one server for one team.

- More than one machine: workers that join the control plane over mTLS, scheduling by
  labels, high availability, WireGuard between hosts.

### Known gaps

- Postgres and MySQL as capivaraflow's own database need verification against live
  servers.
- SQLite uses one connection for everything (`internal/store/store.go`,
  `SetMaxOpenConns(1)`), so reads wait behind writes: a panel page waits while a large
  execution is being saved. Split it into a writer pool (1 connection) and a reader
  pool (several, WAL allows concurrent reads), with `bun` queries routed by kind.
  Decision 2026-12-16: SQLite stays the default (as k3s does); Postgres is an external
  option for many machines, never a container capivaraflow runs for itself.
- Node display names are English in the API (the interface translates the catalogue).
- Data key rotation per workspace is supported by the format but has no command.
- Undo history is per editor session (not persisted).
- The expression syntax mirrors a familiar `$json` style on purpose; it may
  get our own syntax later.

### Before v1

- End-to-end scenarios built by the assistant (a video factory with a results panel).
- Running in production.
- Then the first tag and release; maybe a Docker image and Helm chart of capivaraflow.

## Done, by area

- **Process core**: workflows, versions, publish/activate, executions, cron and
  webhooks; queue, worker goroutines, parallel branches, JS expressions; sub-workflows;
  projects and nested folders.
- **Assistant**: tools and modes (plan/ask/auto) with risk-based approvals; subagents
  (researcher, tester, reviewer); summaries of long conversations; providers:
  Anthropic, OpenAI-compatible, Ollama, NVIDIA, ChatGPT via Codex CLI, Claude plans via
  Claude Code CLI, Google AI plans via Antigravity CLI.
- **Accounts**: multi-user, workspaces, RBAC, API keys, audit log, per-project
  activity; envelope-encrypted vault with the master key from the environment.
- **Data**: each workspace's own tables (a database apart from capivaraflow's), external
  SQL databases; SQLite, Postgres and MySQL for capivaraflow itself through bun.
- **Interface**: own visual identity with three themes; i18n en/pt-BR/es; editor
  undo/redo; embedded code editor.
- **Operations**: `deploy/install.sh` installs the binary, `capi local` runs the
  systemd service; updates approved in the app; `capi` with `data_dir/ctl.yaml`
  on the server and browser sign-in elsewhere; backups and offline restore; manifests
  folder; MCP server.
