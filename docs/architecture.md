# Architecture

capivaraflow ships as one Go binary (`CGO_ENABLED=0`). The same process serves:
- the REST API and the SvelteKit UI;
- webhooks;
- the scheduler;
- the workflow workers;
- the AI assistant.

Nothing runs as a separate service.

```
                    ┌─────────────────────────── capi local run ───────────────────────────┐
 browser ── HTTP ──▶│ api (chi) ──▶ domain/store ◀── engine (queue + worker goroutines)   │
   ▲   SSE ◀────────│    │              ▲                 ▲        │                       │
   │                │    ▼              │                 │        ▼                       │
   │                │ agent (LLM loop) ─┴── tools ────────┘     nodes registry ──▶ SSH, HTTP,│
   │                │    │  ▲                                    (core + native)    Docker…│
   │                │    ▼  │ MCP (/api/mcp/agent) for external agents (Codex CLI)        │
   │                │  llm manager ──▶ Anthropic / OpenAI-compatible / Ollama / NVIDIA /  │
   │                │                  Codex CLI                                          │
   │                │ scheduler (cron, webhooks) ──▶ engine                               │
   │                │ eventbus (in-memory pub/sub) ──▶ SSE streams                         │
   │                │ crypto vault (envelope encryption) ◀── connections, provider keys  │
   └────────────────┴─────────────────────────────────────────────────────────────────────┘
                                    │
                         SQLite (default) / Postgres / MySQL via bun
```

## Composition root

[`internal/app/app.go`](../internal/app/app.go) wires everything in `New`:
1. config;
2. logger;
3. store (runs migrations when `auto_migrate`);
4. vault (`OpenVault`);
5. node registry (core + native);
6. event bus;
7. LLM manager;
8. engine;
9. agent;
10. scheduler.

`Run` starts the workers, loads the triggers and serves HTTP. The CLI commands in
`internal/cli` call `app.New` or, for maintenance commands, `app.OpenStore` only.

## Domain model

[`internal/domain`](../internal/domain) holds pure types and rules with no I/O.

- **Workspace**: the tenant boundary. Every workflow, connection, provider and data key
  belongs to one. Members have roles (owner, admin, editor, viewer). Permissions are
  checked by `domain.Act*` actions in `api.need`.
- **Project / Folder**: a project groups work inside a workspace, like a repository,
  and holds nested folders (`domain/project.go`). Every workflow has a `projectId`
  and a `folderId` (empty = project root). A workspace always has at least one project;
  new workspaces get "General".
  Folder and project deletes refuse when they are not empty.
  Tables, apps and infrastructure resources (deployments, routes, jobs, volumes, secrets,
  builds…) may belong to a project too (`project_id`, empty or NULL for "no
  project"); their names stay unique per workspace, so a move never changes what refers
  to them by name. A project that still holds any of them is not deleted. The panel
  shows one project at a time, or all of them, with a selector in the sidebar
  (`lib/workspace/scope.svelte.ts`).
- **Workflow**: has a draft `Graph` and published `Version`s. Triggers only run the
  published version. `active` toggles its triggers.
- **Graph**: `Nodes` (id, type, name, params, position, disabled, pinned data: sample
  output that stands in for the step in runs of the draft only, never in a published version) and
  `Edges` (source and port, target and port). Edits go through **patches**
  (`domain/patch.go`: `add_node`, `update_node`, `move_node`, `remove_node`, `connect`,
  `disconnect`, `arrange`). The UI and the agent use the same patch API, so every change is
  validated in one place. The automatic layout lives once, in `domain/layout.go`:
  `Arrange` (the `arrange` op, the editor's Arrange button) lays the whole graph out, and
  `AutoLayout` (after every patch and YAML apply) arranges a graph whose steps all lack a
  position, or places only the new steps next to what feeds them. `Arrange` is a layered
  left-to-right layout (`LayoutColumn` 380 px per layer, `LayoutRow` 150 px per step):
  loops are broken by a depth-first search and each step's layer is its longest path from
  a trigger; long edges get placeholder slots and the layers are ordered by barycenter
  sweeps (the order with fewest crossings wins, a note's steps stay together); each step
  sits at the mean height of what feeds it shifted by its output, so branches stack in
  output order; a part much wider than tall (over 2400 px and 2.4:1) wraps into rows of
  layers cut where few edges cross, chosen for about 16:10; notes are kept clear of steps
  they do not frame and re-fitted around theirs; parts not linked to each other stack
  below one another, and steps linked to nothing go in a grid at the bottom.
  Migration `20261212000005` transposed workflows laid out top to bottom before that.
  The graph also holds `notes`: Markdown annotations drawn behind the steps that never run
  (`add_note`, `update_note`, `remove_note`; `around` sizes a note to frame named steps and
  is kept in the note as step ids, so a layout fits it again; resizing a note by hand makes
  it frame the steps then lying wholly on it, and notes saved before `around` was kept get
  the steps wholly on them at the next arrange).
- **Item**: the unit of data flowing between nodes, a JSON object
  (`domain.Item = map[string]any`). A node receives a list of items on each input port
  and returns lists per output port (`nodes.Result`).
- **Execution**: one run of a workflow:
  - mode: `manual`, `schedule`, `webhook`, `agent` or `subworkflow`;
  - status: `queued`, then `running` (or `waiting`), then `success`, `error` or `canceled`;
  - one `NodeRun` per executed node, holding its input and output samples.
- **Conversation / Message**: the chat with the assistant for one workflow. Messages
  are lists of `llm.Part` (text, thinking, tool_call, tool_result, session).
- **Credential** (shown as "Connection" in the UI): typed secret data, encrypted by the
  vault.

## Execution engine

[`internal/engine`](../internal/engine) runs executions in four steps:
1. A run request persists the execution as `queued`.
2. A pool of worker goroutines (`--workers`, default 8) picks it up.
3. The graph is scheduled by **readiness**: a node starts once all its connected inputs
   are ready, so independent branches run in parallel.
4. Each node gets a `nodes.Context`, which resolves `{{ }}` expressions per item
   through goja, gives access to credentials and to the LLM, and enforces the
   timeout.

Live progress is published on the event bus and streamed to the editor by SSE. If the
process stops while executions are running, they are marked failed on the next start.

### Stopping without cutting work short (`engine/drain.go`, `app.drain`, `app/inherit.go`)

A restart (an update, a changed setting) loses nothing that can finish:

- **Drain.** On SIGTERM the engine starts no more executions (`Engine.Drain`) and the
  server waits for the ones running and for the assistant's answers under way, up to
  `exec.drain_timeout` (10 minutes; `0` stops at once), while it keeps answering
  requests. Schedules, webhooks and forms that arrive meanwhile are saved as queued and
  run when the server is back (`Start` queues them again). What a caller would wait for
  (a test run, the assistant, a webhook that answers with the run's output) is refused
  with `503 restarting` and `Retry-After`. `GET /health` says `draining` and, to whoever is signed in or asks on the server
  itself, how many executions (`running`) and assistant answers (`answering`) are left and
  `until` when it waits at the latest (the version and the database are kept to the same
  callers; without a session an unknown route answers 401 like a protected one). A second
  signal, an administrator's `POST /restart/now` (the panel's "Restart now", `capi admin update
  --now`; `Engine.StopWaiting`), or the limit cuts what is still running (failed as
  interrupted on the next start). An execution paused in a wait step is not waited for:
  waits live in memory and still end with the process. Nor is an assistant answer waiting
  for a person (an approval, a question, a connection; `Agent.Answering` leaves it out):
  the person may be away for hours.
- **Ports that stay open.** As a service, the ports belong to `capivaraflow.socket`,
  not to the process (socket activation: `LISTEN_FDS`, taken by `listen` in
  `app/inherit.go` for the panel's port and the public ones). During the seconds
  between the old process and the new one a connection waits in the port's queue and is
  answered by the new process, instead of being refused. Without a service manager
  capivaraflow opens the ports itself, as before.

### Check runs (`Execution.Check`, `domain/plan.go`)

A run started with `check: true` changes nothing and answers with a plan, like
`ansible --check` or `terraform plan`. `Engine.checkPart` decides for each step:

- steps that only read (`nodes.RiskFor` is `read`) run as usual, so data flows;
- steps whose descriptor sets `Check` are called with `Context.Check()` true: they
  compare what is asked with what exists and return the items they would return, with
  `changed` and `action`, without doing it (containers, images, deployments, jobs;
  HTTP calls send GET/HEAD/OPTIONS and only announce the others, without the query
  string). Their step run is marked `planned`;
- other steps with side effects (Code in a container, SSH, messages, tables, SQL
  writes, Docker) are not called: their input goes on unchanged and the step run is
  marked `skipped`, the way Ansible skips modules without check support. Steps after
  them that need their real output may fail the check; that is reported, not hidden.

Pauses do not wait (time has passed, the approval is taken as given), called
workflows are checked too, and error workflows are not started. `domain.PlanOf`
reads the plan from the step runs (per step: `change` with its changes, `none`,
`skipped` or `error`) and the store attaches it to the execution it returns, so the
API, `capi workflow run --check`, the assistant's `run_workflow` (`check: true`, no
approval needed) and the editor's plan panel show the same thing. A check run is an
ordinary execution in the history, flagged `check`.

### Steering a run (`engine/flow.go`, `nodes.Flow`)

Steps that steer the run itself reach the engine through the optional interface
`nodes.Flow` (`c.(nodes.Flow)`), so `nodes.Context` stays unchanged for other steps:

- **Loops without cycles.** Graphs stay acyclic (`Graph.Validate`). A step lists
  *branch outputs* in `Descriptor.BranchOutputs` (`core.loop`: `batch`). The scheduler
  does not follow those edges; the steps after them are the loop's **body**, and the
  loop step runs it itself, once per batch, with `Flow.RunBranch(port, items)`. That
  runs a nested scheduling scope (`runScope`) over the same graph, starting at the
  branch's targets, leaving out steps that also come after the loop's other outputs
  (a step both inside and after the loop is an error). The body's node runs are added
  to the execution (a body step has one run per batch), and its last steps' items are
  returned to the loop, which sends everything on `done`. Loops nest. This was chosen
  over cycles in the graph (no change to validation, readiness or the canvas model) and
  over "batch to a sub-workflow" (the body stays on the same canvas).
- **Pauses.** `Flow.Suspend` (Wait, Ask for approval) registers a wait in memory and
  blocks the step until `Engine.Resume`, its timeout or the run's end. The run's time
  limit is a *budget* that stops counting while any of its steps is paused, so a run may
  wait for days (a step caps a pause at 30 days); the execution shows `waiting` meanwhile.
  Waits are answered through the API (`/waits`), the run's resume address
  (`/webhook-resume/<execution>/<token>`) or its approval page
  (`/approval/<execution>/<token>`). The token is an HMAC of the execution id with a
  per-process key: links and waits both end with the process, and a restart fails
  waiting runs like running ones. `$execution.resumeUrl` and `$execution.approvalUrl`
  give the links (absolute with `public_host`, else the listen address).
- **Answering the request.** A webhook whose `respond` is `respondNode` registers its
  execution (`Engine.ExpectResponse`) before queuing it; the first `core.respond` step
  hands the status, headers and body back (`Flow.Respond`). If the run ends without one,
  the request gets the last step's output, like `lastNode`. Answers carry
  `Content-Security-Policy: sandbox`, so an HTML page a workflow serves cannot act on
  capivaraflow's origin.
- **Error workflows.** When a run of a published version fails, the engine queues the
  workflow named in the failed workflow's `errorWorkflowId` (its published version, else
  its draft) at its `trigger.error` step, mode `error`, with the workflow, the execution,
  the failing step, the message and the `core.stop` code. A failing error run does not
  call another one.

Workflows are **deterministic once built**: the engine runs the published graph
exactly as configured, with no AI involved unless a step is an explicit AI node. The
assistant only builds and edits workflows; humans can review and change every step.

The Code node is one block with an open-ended language list:
- **JavaScript** runs in the goja sandbox (no network or filesystem), instantly.
- **Container languages** (`script.Runtime`) run in a throwaway container of the
  language's image through `script.ContainerRunner`, on capivaraflow's container engine
  (see below). Built in: Python, Node.js, Shell,
  Go, Ruby, PHP. Administrators add or override languages with `code_runtimes` in the
  configuration (id, label, image, file, cmd, protocol, editor, starter).
  - Two protocols. `wrapped`: a harness runs the code as a function body with the same
    globals as JavaScript (Python and Node.js). `stdio`: a complete program reads
    `/capivaraflow/input.json` and prints JSON; stderr goes to the log (any language).
  - Code and input are copied in through the API (works with a remote daemon). The
    container runs as `nobody`, with no network unless the runtime asks for it,
    512 MB and 1 CPU, a timeout, and is removed afterwards.

Expressions use JavaScript in `{{ … }}`, evaluated with
[goja](https://github.com/dop251/goja) in `internal/script`. Available helpers:
- `$json`, the current item, and `$itemIndex`;
- `$node["Name"].json`, the output of another node;
- `$input`;
- `$workflow`, `$execution` and `$vars`;
- `$now` and `$today`;
- `$env`, limited to allow-listed variables;
- `$if` and the `$h` utility helpers.

## Container engine

capivaraflow runs its own containers (Code languages, the *Container* nodes, and later
services) through `container.Engine`. Two implementations, picked by `container_engine`
(`auto` by default):

- **Built-in** (`container.Native`, Linux): needs no Docker, root or other software,
  the way k3s embeds its runtime. `internal/oci` pulls images from any OCI/Docker
  registry (token or basic auth, digests verified, paths confined to the layer). Each
  layer is stored once, by diff ID, in its own directory (`layers/<id>/fs`) and shared by
  every image that uses it; a pull only fetches layers it does not have, and removing the
  last image of a layer frees it. Images stored before layers were shared keep their
  flattened `rootfs`. `docker save` archives can be imported offline. A layer is unpacked
  (`oci.ApplyDiff`) into overlayfs' own format, the way containers/storage and Moby do:
  - `.wh.<name>` becomes a whiteout, a character device 0/0 (no privilege needed since
    Linux 5.8); where mknod is refused, an empty file with `user.overlay.whiteout` in a
    directory marked `user.overlay.opaque=x` (read by Linux 6.8+). A whiteout never
    deletes what its own layer wrote (spec rule): a directory of the layer becomes opaque
    instead. Deleting inside a deleted directory (`rm -rf` layers) is accepted, and
    writing into one makes it opaque. Invalid names (`.wh.`) fail; AUFS metadata
    (`.wh..wh.plnk`) is skipped;
  - `.wh..wh..opq` sets `user.overlay.opaque=y`, before or after the directory's entries.
    Containers mount with `userxattr` (in a user namespace `trusted.*` cannot be read),
    so layers carry the `user.*` forms; a layer's own `*.overlay.*` attributes are dropped;
  - hard links inside the layer are links (to a symlink: the symlink); to a file of a
    lower layer (spec-invalid, but real images have them) the layer gets a copy, found
    through the stack with whiteouts and opaque directories honoured;
  - modes, owners (when unpacked as root of the containers' namespace; set-ID bits only
    then), times (symlinks' too) and the `user.*`, `security.capability` and POSIX ACL
    attributes are kept where the kernel allows; devices are left out (the runtime gives
    `/dev`), FIFOs are made. Directories a layer has no entry for copy the lower layer's
    mode, owner and time, since overlayfs shows the top-most one;
  - symlinks keep their targets as written (absolute ones are the container's paths);
    everything resolving paths on the host does so inside the layer, and directory
    attributes set at the end skip directories a later entry replaced with a symlink.
  With a user range, unpacking runs in the containers' namespace, given the layers below
  for hard links. `RUN` layers are overlay upper directories, already in this format
  (kernel whiteouts, `user.overlay.opaque`); `userxattr` also turns off redirects and
  metacopy, so they stack as they are. Each container is:
  - the capivaraflow binary re-executed as PID 1 (`__container-init`, see `main.go`) inside
    new user, mount, PID, UTS, IPC and (except with the `host` network) network namespaces;
  - an overlay of the image's layers (read-only lowers, given relative to the layer
    store to keep mount options short) and a per-container upper directory,
    then `pivot_root`, fresh `/proc`, a minimal `/dev`; `/etc/hostname`, `hosts` and
    `resolv.conf` are bind-mounted from the container's directory, so they never land
    in a layer;
  - users mapped like rootless Podman: the capi local user is root inside, and, when the
    user has a range in `/etc/subuid` and `/etc/subgid` and `newuidmap`/`newgidmap`
    (package `uidmap`) are installed, container users 1..N are that range. Init starts
    paused, the engine maps the range, then lets it go; init then executes itself once
    more, since the kernel cleared its capabilities when it first ran unmapped (runc
    pauses before exec in C instead). Images that switch users
    (`USER postgres`, apt's `_apt`) then run as those users, layers are unpacked inside the
    namespace so files keep their owners, and trees other users wrote are removed from
    inside it too. Without the range, only root exists inside and a container's `USER` is
    noted and ignored;
  - hardened before the workload starts, like runc's defaults: the usual capability
    set, a seccomp filter refusing mounts, namespaces and kernel interfaces, and kernel
    files in `/proc` and `/sys` hidden or read-only (see security.md);
  - its output kept as JSON lines (`log.jsonl`), its state in `state.json`. Init
    rotates the log as it writes, like Docker's json-file driver: past 10 MiB the file
    becomes `log.jsonl.1` (older ones shift to `.2`, the oldest beyond 3 files is
    removed) and a new one starts, so a long-running pod never fills the disk
    (`Spec.LogMaxSizeMB` and `LogMaxFiles` change the limits per container). Init
    renames and reopens through a descriptor of the container directory opened before
    `pivot_root` (`renameat`/`openat`). Reading the logs (`--tail`, run output) goes
    through every kept file, newest first until enough lines are found; following
    (image builds) keeps the old file open, finishes it after a rotation, then moves to
    the new one (`log_linux.go`).
  Networks:
  - `none` (isolated, loopback only);
  - `host` (shares the host network);
  - a **named network** (private, like rootless Podman's but built in). Each container on
    one gets a TUN device, `eth0`, in its own network namespace, which init creates as
    root of the container's user namespace. Init passes the descriptor to the engine over
    `ctl.sock`, and the engine runs a user-space TCP/IP stack (gVisor's netstack,
    `network_linux.go`) per network, one subnet of `10.89.0.0/16` each. That stack:
    - routes between the network's containers. TCP is terminated and opened again, so
      peers see the gateway address. UDP keeps the sender's address and port: each
      flow (sender and receiver address and port) is relayed through two stack
      endpoints, one facing the sender as the receiver and one facing the receiver as
      the sender, so replies find their way back. A flow expires after 60 seconds
      with no datagram either way (one-way flows such as logs live while they send),
      and a network holds at most 512 UDP flows at once (peers, DNS and internet);
      new flows past that are dropped;
    - keeps networks apart: an address of another capivaraflow network (`10.89.0.0/16`
      outside its own subnet) is refused, for TCP and UDP;
    - answers DNS on the gateway: container names, hostnames and aliases, and anything
      else from the server's resolvers;
    - carries outbound traffic through ordinary sockets of the capivaraflow process, with no
      bridge, veth or iptables; the server's loopback and link-local addresses (cloud
      metadata) are refused.
    Containers keep their address across capivaraflow restarts; init keeps `eth0` open and
    hands it over again when the container is adopted.
  **Exec** (`exec_linux.go`, `POST /containers/{id}/exec`, `POST /infra/{kind}/{name}/exec`,
  `capi infra <kind> exec`, `capi infra containers exec`):
  the engine sends init the command with three pipes (stdin, stdout, stderr) over
  `ctl.sock`; init, already inside the namespaces and root filesystem, starts it as the
  container's user (or the one asked for) and reports the exit code. Init's reaper hands
  those children's statuses to the waiting request. Closing the request kills the
  command's process group.
  **Terminal** (`pty_linux.go`, `GET /containers/{id}/shell` or `/infra/{kind}/{name}/shell` over a WebSocket,
  `capi infra <kind> shell`, `capi infra containers exec -it`, the Terminal item of the
  Infrastructure page): the engine opens a pseudo-terminal, keeps the master and sends
  init the other end as the command's three files; init starts the command as the leader
  of a new session with that terminal as its controlling one, so a shell has job control
  and Ctrl-C reaches what runs in it. The WebSocket carries keys and the screen as binary
  messages and window sizes as text. It needs the edit role, refuses read-only keys and
  pages of another origin, is audited (`infra.container.shell`) and closes after 30
  minutes with nothing typed. Built-in engine only.
  **Signals and stopping** (`init_linux.go`, `signals/`): init passes every signal it
  gets to the workload's process alone, as tini (`docker --init`) and catatonit
  (`podman --init`) do, so a daemon's master decides what its workers get (nginx's
  `SIGHUP` reload, PostgreSQL's smart shutdown). It keeps the Go runtime's own
  (`SIGURG`, `SIGPIPE`, `SIGPROF`), ignores `SIGTTIN`/`SIGTTOU`, and catches signals from
  its first moment, so a stop during setup reaches the workload once it runs. It reaps
  on `SIGCHLD` and every second (a lost `SIGCHLD` never leaves the container running).
  When a forwarded signal ends the workload and processes remain (a shell script's
  command), they get the same signal and up to 10 seconds before the PID namespace
  ends. `Stop` works like Docker's: the container's stop signal (the spec's
  `StopSignal`, else the image's `STOPSIGNAL`, else `SIGTERM`; shown as `stopSignal` in
  the container's info) goes to init, then `SIGKILL` after the timeout. A negative
  timeout means the container's own (`Spec.StopTimeout`, else 10 seconds). Signals are
  read as names or numbers (`SIGQUIT`, `quit`, `3`, `SIGRTMIN+3`). The orchestrator
  retires replicas this way (stop, grace period, kill, remove), together, like
  Kubernetes ending a pod.
  Published ports work on every network: init dials the port inside the container and
  passes the socket back over `ctl.sock`. Memory, CPU and process limits use cgroup v2
  when capivaraflow owns a delegated cgroup (a systemd service with `Delegate=yes`); otherwise
  they are reported as not enforced. Containers keep running across capivaraflow restarts
  and are adopted again on start. Their limits are written again then: systemd switches the
  controllers of the service's child groups off when it starts the new capivaraflow, which
  leaves those groups without limits (memory used before the restart stays counted on the
  service, not on the container).
- **Docker** (`container.Docker`): the same operations on a Docker daemon (named networks
  become Docker networks, created on first use), used when
  `container_engine: docker`, or by `auto` when the built-in engine is unavailable and
  the daemon at `docker_host` answers.

Data lives under `<data_dir>/containers` (`images/`, `layers/`, `run/<id>/`,
`volumes/<name>/`, `build-cache/`, `networks.json`).

### Resource usage (`container/usage.go`, `infra/usage.go`)

Like `kubectl top` (the kubelet reads cAdvisor, which reads the cgroups), capivaraflow
reads each running container's cgroup: CPU from `cpu.stat` `usage_usec`, memory as the
working set (`memory.current` minus `inactive_file` in `memory.stat`, what the kubelet
reports), and the limits from `memory.max` and `cpu.max`. CPU is a rate, so the
engine keeps the previous reading of each container (`usageSampler`): a new reading is
compared with one between 0.5 s and 2 min old, else with a second reading 300 ms
later. `cpuPercent` 100 is one core busy. Containers are only measured when they have
their own cgroup (a delegated cgroup, see above); otherwise `GET /infra/usage` answers
`available: false` with a note and the interface shows nothing. The Docker engine
uses the daemon's one-shot stats (`/containers/{id}/stats?stream=false&one-shot=true`)
with the same sampler, without limits. `infra.Manager.Usage` sums a deployment's
pods (by the `io.capivaraflow.service` label); the Infrastructure page shows it in the
containers tab and `capi infra top` prints it.

### Image collection (`container/imagegc*.go`, `infra/imagegc.go`)

Images fill the disk over time (every new tag a deployment runs is a new image), so
the built-in engine collects them like the kubelet's image garbage collection: when the
file system holding `<data_dir>/containers` is at least `containers.image_gc_high`
(default 85%) full, images are removed least recently used first until it is below
`containers.image_gc_low` (default 80%). It is checked every
`containers.image_gc_interval` (5 min) and before each download (at most every 30 s);
`image_gc_high: 0` turns it off. Never removed: images a container uses (running or
not), images named by a pod, deployment, job or build of any workspace
(its `local/NAME` tag, built image id and `FROM` images), and images used or stored in
the last 10 minutes (a pull whose container has not started yet). No collection runs
while an image is being built. When an image was last used is the time of an empty
`images/<id>/used` file, touched when a container is created from it (no database
row: images live in the store's files); without it, when it was stored. Each removal
is an event (kind `image`, reason `ImageRemoved`) in every workspace with
infrastructure, and an audit entry `image.gc` by the system. Administrators can remove
every unused image at once (the image kind's `prune` action: `POST /infra/image/actions/prune`,
the button on the Images tab, `capi infra image prune`), audited as `image.prune`. Docker keeps
its own images (`docker image prune`).

Pods, deployments and jobs choose a `network`: `default` (the workspace's network,
`container.WorkspaceNetwork`, so they reach the internet and each other by name, a
deployment by its service's name for any of its pods), a `kind: network` of the workspace,
`none`, or `host` (only in the system workspace). Code steps
that ask for network access use the workspace's network too, and image builds run on
`capivaraflow-build`.

### Building images (`internal/build`, `container/build_linux.go`)

The built-in engine builds images without root or a daemon. `internal/build` reads a
Dockerfile (stages, `ARG`, heredocs, `COPY --from/--chown/--chmod`,
`RUN --mount=type=cache`) or capivaraflow's YAML recipe (`from`, `packages`, `pip`, `npm`,
`copy`, `files`, `run`, `user`, `stopSignal`…; entries are validated so they cannot inject shell),
and both become the same `build.Plan`. `Native.Build` runs it:

- `RUN` runs in a container on the stage's layers; the overlay's upper directory,
  tidied of runtime files, becomes the next layer as it is (renamed, not copied);
- `COPY`/`ADD` write a layer from the build context (globs confined to it), heredocs or
  another stage, read through the stacked layers with whiteouts honoured; `ADD`
  extracts local archives and refuses URLs;
- recipe installs tell apt to download as root (`APT::Sandbox::User=root`), so they
  work on servers where containers have a single user; base images stored flattened by
  older versions are downloaded again in layers;
- each layer is named by its step's cache key (the previous key, the instruction, its
  inputs and, for `COPY`, the files' contents), so unchanged steps are skipped;
- cache mounts persist in `build-cache/`;
- `STOPSIGNAL` is checked once `ARG` values are in and stored by its usual name
  (`SIGQUIT`), so a bad signal fails the build rather than every stop.

Builds reach the product two ways:

- **Builds** (`kind: build`; `domain.ImageBuild`, table `image_builds`; the *Builds* tab,
  `capi infra build`):
  a recipe or Dockerfile, an optional build context (a folder of one of the workspace's
  volumes) and args. Saving one builds it in the background when the
  definition's hash changed, one build at a time, keeping a live log; the outcome
  (status, image ID, the log's end, steps and cached steps) is stored on the definition.
  The image is `local/<name>:latest`; names are unique on the server since images are
  shared. Builds cut short by a restart are marked failed on start.
- **Uploads** (`POST /images/build`, `capi infra image build`): the terminal sends
  a folder as a gzip tar (honouring `.dockerignore`) with the Dockerfile or recipe; the
  build output streams back as text and ends with a `result:` line.

## Infrastructure: pods, deployments, services, routes, jobs, volumes, secrets

Infrastructure is its own layer. The model (kinds, the flat YAML format, merge rules,
commands and routes) is described in [infrastructure.md](infrastructure.md); this
section is how it is built. `internal/infra/resource` is the catalog every interface
reads (`kinds.go`: each kind's fields, verbs and actions; `object.go`: the one shape of a
resource with `status` and `meta`; `merge.go`: the JSON-merge of edits and applies and
the field diff; `reference.go`: `capi explain infrastructure`). `internal/infra.Manager`
is the one place that changes anything: `List`, `Get`, `Create`, `Edit`, `Delete`,
`Apply`, `Diff`, `Act` and `Export` work over the catalog and hand each kind to its
implementation (`kind_workload.go`: pods, deployments and services;
`kind_route_job.go`: routes and jobs; `kind_store.go`: volumes, secrets, configs and
networks; `kind_image.go`: images and builds). The page, the generic REST routes
(`/infra/{kind}…`), `capi infra <kind> <verb>`, `capi apply`, MCP and the assistant all call
it, so each path gets the same checks and side effects (project checked, references
checked, router and schedules reloaded, audit). A workflow is never needed to keep it
running. A resource created without a project stays in no project (`infra.WithProject`
lets the assistant put it in the project of the workflow it builds); an update without
one keeps its project, and `project:` changes it without touching running containers.
`Apply` orders a file's resources itself (networks, volumes, secrets and configs before
what uses them, routes last). Volumes, secrets, configs and networks must exist before a
workload names them; workflow steps that name a volume create it when missing
(`Store.EnsureVolumes`).

### Pods and deployments (`internal/orchestrator`)

A **deployment** or **pod** (`domain.Service`, table `services`; a pod is one with kind
pod and one replica) is a long-running workload declared by its desired state: image,
command, environment, volumes, network, replicas, ports, health checks, restart policy,
limits, stop and log settings. Each one with ports has a **service** of the same name,
the stable name its ready pods are reached by. It is created with `kind: deployment` or
`kind: pod` (`POST /infra/{kind}`, `capi apply`, the page), or by an `infra.deployment`
step of a workflow, applied when the workflow is published (see "Infrastructure a workflow
owns" in [infrastructure.md](infrastructure.md)); from then on the orchestrator keeps it
running:

- a control loop (every 5 s, or at once after a change) compares each deployment and pod with
  its containers (label `io.capivaraflow.service`, spec hash in `io.capivaraflow.spec`);
- missing replicas are started; stopped ones restart per policy (`always`,
  `on-failure`, `never`) with exponential backoff, and the reason is reported;
- health checks work like the kubelet's probes (`internal/orchestrator/probes.go`):
  each running replica gets one worker per check (`domain.Probe`: `http` GET with a
  2xx/3xx answer, `tcp` connection, or `exec`, a command run in the container through
  `container.Execer` that passes with exit code 0), started `initialDelaySec` after the
  replica started and repeated every `periodSec` (default 5) with a `timeoutSec`
  (default 3); `failureThreshold` failures in a row (default 3) count. The **startup**
  check runs first and holds the other two back until it passes once; the
  **readiness** check decides which replicas take traffic (without one, the first
  container port must accept connections); a failed **liveness** check, or a startup
  check that runs out of tries, gets the replica stopped with its grace period and
  started again by the loop, like a crash: it counts toward the backoff (which starts
  over only after `StableAfter`, a minute, of health), is audited
  (`infra.service.replica.unhealthy`, then `...restarted` with the reason) and shows in
  the status (`healthRestarts`, each replica's `check`: `starting`, `unready`,
  `unhealthy`). `health: {path, port}` is the short form of a readiness check;
  `Normalize` stores it as `health.readiness`;
- a replica is **ready** only after running for `MinReady` (5 s), its startup check
  passed and its readiness check passing. A crash-looping replica is never shown as
  ready;
- a spec change is a rolling update: new replicas start first, old ones are removed
  once the new ones are ready, so the deployment never goes down;
- **revisions and rollbacks**, like a Deployment's ReplicaSet history (`kubectl rollout
  history/undo`): every change to what the replicas run (`Service.TemplateHash`: the
  spec hash plus ports, checks, restart policy and configuration references; not
  replicas, stopped or the rollout policy) is recorded by `store.SaveService`, in the
  same transaction, as a numbered revision in `service_revisions` (whole definition,
  secret references only; source and actor from `domain.WithRevisionInfo` on the
  context: form, cli, yaml, workflow, assistant, mcp, restart, rollback, auto-rollback;
  what changed; rollout state). The last 10 are kept; a definition that comes back
  replaces its older entry under a new number, as Kubernetes reuses a ReplicaSet.
  The `rollback` action (`POST /infra/deployment/{name}/actions/rollback`,
  `capi infra deployment rollback`) applies an older revision's definition, keeping replicas, stopped and the
  rollout policy, and its restart time as it was, so the replicas it had match again;
- **rollout tracking and automatic rollback** (`internal/orchestrator/rollout.go`):
  after each pass the current revision's rollout is `progressing` until every desired
  replica runs it and is ready (`complete`); it `failed` when no new replica became
  ready for `progressDeadlineSec` (default 600, Kubernetes' progressDeadlineSeconds) or
  its replicas restarted `CrashLoopRestarts` (3) times. The state is kept on the
  revision row. A failed rollout is audited and, unless `autoRollback: false`, goes back
  to the newest earlier revision that completed (never to an unproven one): that
  makes a new revision (source `auto-rollback`, with the reason), the old replicas match
  it again and the failed new ones are retired as outdated. The status shows `rollout`
  (`progressing`, `complete`, `failed`, or `rolled-back` with the reason and the
  revision brought back);
- ports are reached through the service (`Orchestrator.DialService`, over the ready
  replicas), a route or `port-forward`, so replicas need no host ports of their own;
- containers of deleted deployments and pods are removed; every action is audited (actor
  `system`);
- `stopSignal`, `stopTimeoutSec` (Kubernetes' `terminationGracePeriodSeconds`),
  `logMaxSizeMb` and `logMaxFiles` (`domain.Lifecycle`, shared with jobs) go into the
  container spec; empty means the engine's defaults. They are part of the spec hash
  only when set, so setting one rolls the replicas and older ones keep their hash.
  Replicas retire and liveness kills use the replica's own grace period.

### Events (`internal/events`)

Events are each object's history of what the system did or noticed, like Kubernetes
Events (`kubectl describe`, `kubectl get events`): the audit log says *who changed
what*; events say *what happened next*. A `domain.InfraEvent` (table `infra_events`)
belongs to a resource (a deployment, pod, job, route…) and has a type (`normal` or `warning`), a
short CamelCase reason, a message, a count and first/last seen times.

- **Who records**: the orchestrator (`orchestrator/events.go`: `Pulling`/`Pulled`
  when an image had to be downloaded, `Started` replica, `Ready`, `Unhealthy` for a
  failed readiness check (only once a new replica is past its check's allowance, or
  when a ready one stops passing) or a liveness/startup kill, `Restarted`, `BackOff`
  from the third restart in a row, `ScaledUp`/`ScaledDown`, `RolloutStarted`/
  `RolloutDone`, `Stopped`, `Failed` for a reconcile error); the job runner
  (`jobs/events.go`: `Started`, `Succeeded`, `Failed`, `TimedOut`, `Killed` when stopped
  by hand or replaced, `BackoffRetry` before a retry, `Skipped`/`Queued`/`Replaced` for
  overlapping scheduled runs); the router for certificates (`routing/events.go`: `CertIssued` the first
  time, `CertFailed` on the first and every fifth failure, on every route of the host
  with `tls: auto`). Messages leave run ids and counters out, so a repeat merges (a retry names its
  attempt, "attempt 2/4", so the same attempt of another run merges).
- **No flooding**: `events.Recorder.Record` never touches the database; it merges
  identical events in memory (at most `MaxPending` distinct ones, the rest dropped
  and logged) and `Start` writes them every 2 s in one transaction. The store merges
  an event into an identical one last seen within `MergeWithin` (1 h): count added,
  last seen moved. Each object keeps its 100 most recent events, and events not seen
  for 72 h are deleted every 10 minutes. Reads flush first, so they see everything.
- **Reading**: the `events` action of a resource (`POST /infra/{kind}/{name}/actions/events`,
  `capi infra <kind> events NAME`) and `GET /infra/events?kind=&type=&since=&limit=` (view
  role, through `infra.Manager.Events`/`ObjectEvents`), `capi infra events [-w]`.

### Routes (`internal/routing`)

A **route** (`domain.Route`, table `routes`) sends requests for a host and a path
prefix to a service's port, or to an app. `routing.Router` wraps
the whole HTTP handler: a matching request is proxied (`httputil.ReverseProxy` whose
dialer is `Orchestrator.DialService`, so the pods need no published port),
everything else goes on to capivaraflow. Rules:

- every route has a host, and longer paths come first; a host belongs to the first
  workspace that routed it. There are no routes on capivaraflow's own address: a path there
  would share the panel's origin, so a deployment's pages could act as the signed-in
  person who opens them. A server with a name from *Domain and HTTPS* gives every name
  right under it (`shop.<name>`) the same certificate;
- an address of capivaraflow itself (an IP, the machine's hostname, `public_host`, the DNS
  certificate's name) is never handed to a workspace's route;
- `stripPath` removes the prefix before proxying; `X-Forwarded-*` headers are set;
- an app route shows the app at the route's own address, with nothing redirected: the
  app's data API (`/api/v1/apps/<id>/…`) and the build's assets go to capivaraflow as they
  are, and so do signing in and out (`/api/v1/auth/login`, `/api/v1/auth/logout`: an app
  for members shows its own sign-in form there, `lib/apps/AppSignIn.svelte`, because the
  panel's cookie belongs to another address, and once a member is in, its header has
  *Sign out*; the *Edit* button stays in the panel's `/apps/<id>` only, and `/apps/<id>/edit` there
  redirects to the app); any other `/api` path is a 404 there, and every other address under the route
  gets the frontend's page with `<meta name="capivaraflow-app" content="<id>" data-base="<path>">`
  (`ui.SPA.ServeApp`, wired as `Router.AppPage`). The frontend's `reroute` hook
  (`src/hooks.ts`, `lib/apps/mount.ts`) then renders the app page for those addresses
  and the app's own links stay under the route (`/prices` on a domain, `/shop/prices`
  on a path);
- each route with a host has `tls`: `auto` (default), `manual` or `off` (below).

The router reloads after each change through the API. The route's `check` action
(`capi infra route check`, `infra_action` for the assistant and MCP) sends a test GET through the
router as a visitor would and returns the status and the start of the body.

#### Public listeners and automatic HTTPS (`routing/public.go`, `routing/acme.go`)

capivaraflow itself listens on `address:port` (127.0.0.1:7731 by default), which serves
everything, routes included, with capivaraflow's own certificate when `tls.*` is set. For
routes on the internet there are two more listeners, the way k3s puts Traefik on :80
and :443 in front of its Ingress rules:

- `https_addr` (e.g. `:443`): the certificate is chosen per handshake by SNI
  (`Router.GetCertificate`): capivaraflow's own certificate when it covers the name (it is
  preferred, so nothing is requested), else the ACME certificate of a route with
  `tls: auto`, else capivaraflow's certificate for `manual`. A name that no route claims gets
  no certificate. Requests are served only for route hosts (paths of their routes, plus
  the app page and assets of app routes) and for `public_host`, capivaraflow's own domain;
  anything else is a 404, so capivaraflow's login page is not reachable under a route's
  domain. The protocol list includes `acme-tls/1`, so TLS-ALPN-01 validation works with
  port 443 alone.
- `http_addr` (e.g. `:80`): answers HTTP-01 challenges
  (`/.well-known/acme-challenge/`), redirects requests for `auto` and `manual` hosts to
  HTTPS with 308 (method and body kept) when the HTTPS listener can present a
  certificate for them, and serves `tls: off` routes in plain HTTP.

`acme.enabled` turns on `routing.Certs`, a thin layer over
`golang.org/x/crypto/acme/autocert` (BSD):

- **HostPolicy** allows exactly the hosts of routes with `tls: auto` and `public_host`
  (minus those capivaraflow's own certificate covers). It is rebuilt on every router reload
  and checked before autocert even for cached certificates, so a deleted route stops
  getting its certificate. Arbitrary SNI never reaches the CA (Caddy's on-demand TLS
  without an `ask` endpoint is the anti-pattern avoided here).
- **Issuance ahead of time**: a background loop requests certificates for new hosts
  right away (like Caddy), instead of on the first visitor's handshake.
- **Renewal**: autocert renews 30 days before expiry by itself; the loop re-checks each
  host every 12 h.
- **Rate limits**: a failure is remembered and retried after 5 min, doubling up to
  12 h; handshakes in between fail fast without contacting the CA. Let's Encrypt allows
  only a few failed validations per domain per hour; try a new setup with
  `acme.directory` set to the staging CA first.
- **Storage**: `data_dir/acme` (`autocert.DirCache`: folder 0700, files 0600), each file
  sealed by the vault under its own data key (scope `system:acme`). The account key and
  every certificate's private key are thus as safe as the other secrets: a copy of the
  data directory is useless without the master key, and `rotate-master-key` re-wraps
  that key like any other. An entry that no longer opens counts as missing and is
  requested again.
- **Status**: `GET /routes` returns each route with `tlsStatus` (`off`, `manual`,
  `disabled` when ACME is off, `pending`, `issued` with issuer and dates, or `error` with
  the CA's message and the next try). The Routes panel shows it as a badge, `capi
  list routes` in an HTTPS column, and the MCP `list_infra` tool passes it on.
- **HSTS** is not added: a wrong HSTS header locks browsers out of a domain for its
  max-age. An application that wants it sends the header itself (the proxy passes it on).

#### HTTPS on a private network (`internal/dnscert`, `app/dnscert.go`)

`dnscert.Manager` keeps one wildcard certificate for a name at a DNS service, proved
with ACME DNS-01 through `golang.org/x/crypto/acme` (no extra dependency). A `Provider`
(DuckDNS, deSEC) writes the address and the `_acme-challenge` TXT record; the name and
its wildcard are authorized one after the other because DuckDNS holds a single TXT value.
Before telling the CA, the manager asks the zone's own name servers for the record. The
settings live in the instance setting `https.dns` (token sealed by the vault), the
account key and certificate in `data_dir/acme`. The router takes the manager as
`TLSOptions.Private`: covered hosts get that certificate, are left out of the HTTP-01
requests, and the name itself is one capivaraflow's pages answer at. `app.dualListener` makes
capivaraflow's own port serve HTTP and HTTPS; `privateListeners` opens 443/80 when allowed.
See [security.md](security.md#domain-and-https-through-dns-dns-challenge).

### Jobs (`internal/jobs`)

### CI: from a push to a deploy

CI is a workflow, not a separate system. *When the code changes* (`trigger.git`) is a
webhook at `/webhook/<path>` whose request `internal/gitevent` verifies and turns into
one shape for every host (`event`, `repository`, `branch`, `tag`, `commit`, `message`,
`author`, pull request fields, and the host's own `payload`); the trigger chooses events
and branches, and anything else is answered 200 without a run. *Get the code*
(`git.fetch`) downloads the repository at that commit as an archive over the host's API
(no git program, no SSH) into a folder of a volume; *Build image* (`image.build`) builds
an image definition whose context is that folder and waits; `job.run` runs tests in a
container that mounts the volume; `infra.action` restarts the deployment that runs the
new tag. The GitHub module's *Mark a
commit* reports the result on the commit.

A **job** (`domain.Job`, tables `jobs` and `job_runs`) is a container that runs until
it finishes: by hand, on a cron `schedule`, or from the *Run job* step (`job.run`,
waits by default and fails the step when the job fails). Each run records its trigger,
exit code, error and the last 64 KB of its output; a run past `timeoutSec` (or stopped
by hand) gets the job's stop signal and grace period (`stopSignal`, `stopTimeoutSec`),
then a kill; `logMaxSizeMb`/`logMaxFiles` bound its log. Runs cut off by a restart are
marked failed at start. The newest `historyLimit` runs of each job are kept (default
50, at most 1000). Containers get `CAPIVARAFLOW_JOB`/`CAPIVARAFLOW_JOB_RUN` and the label
`io.capivaraflow.job`.

Failures and overlaps follow the Kubernetes Job and CronJob ideas, in a smaller form
(`jobs/retry.go`, `jobs/concurrency.go`):

- **Retries** (`retries`, default 0, at most 20; Kubernetes' `backoffLimit`): a failed
  attempt (non-zero exit, time limit, image or start error) is tried again after
  `domain.JobBackoff`: 10s, 20s, 40s… doubling, capped at 5 minutes. A run stopped by
  hand (or replaced) is not. Each attempt is its own `job_runs` row with `attempt`,
  `attempts` (retries + 1 when the run began) and `retryOf` (the first attempt's id),
  shown as "attempt 2/4" in the Runs window and `capi infra job runs`; a failed attempt that
  will be tried again carries `retryAt`. The runner keeps one *chain* per run (its
  attempts) in memory: `Runner.Run`, and so the *Run job* step, returns the last
  attempt; `Running` counts chains, a chain waiting for its next attempt included.
  Stopping any attempt's id stops the chain (the job's `stop` action also cancels a
  pending retry). The wait lives in memory: at start, `FailRunningJobRuns` clears the
  `retryAt` of attempts whose next attempt never began. The next attempt runs the job's
  current definition; a job removed meanwhile is not tried again. Events: `BackoffRetry`
  for each wait, and `Failed` "no retries left" when the last attempt fails.
- **Concurrency** (`concurrency`; CronJob's `concurrencyPolicy`) decides what a
  *scheduled* run does while another run of the job is in progress: `skip` (default;
  event `Skipped`), `queue` (event `Queued`; it starts with the job's current
  definition when the job is free; at most one waits, later ones are skipped) or
  `replace` (event `Replaced`: the runs in progress are stopped with their grace
  period, with no retry, and the new one starts once they ended, or after the grace
  period plus 30 seconds). Runs by hand and from workflows are not subject to it: they
  always start, beside any run in progress, as before.

### Configuration and secrets (`internal/runconfig`)

Secrets and configs are resources of their own (`kind: secret`, `kind: config`), kept
in the generic table `infra_resources` with volumes and networks (`infra/kind_store.go`);
a secret's `data` is sealed by the vault and never shown back, only its keys. Pods,
deployments and jobs carry `secretEnv` (variable → `{secret|config, key}`) and `files`
(`{path, content | secret|config + key, mode}`), defined in `domain/config.go`. Only
names are stored, so the workload rows, the API, `export` and the audit log never hold a
value. The design follows Kubernetes `secretKeyRef` and ConfigMap/Secret volumes and
Docker's `/run/secrets`, reduced:

- `runconfig.Apply` reads the referenced secrets and configs right before a container
  starts (orchestrator replica start, job run) and adds the values to a copy of the
  container spec: variables, and files (`container.Spec.Files` and `FileModes`, written
  by the built-in engine into the container's upper layer before it starts, or copied by
  the Docker engine). A secret file without a folder goes to `/run/secrets`, mode 0400
  by default; text files default to 0644.
- The replica hash (`io.capivaraflow.spec`) folds in `runconfig.Digest`: the env and file
  definitions plus each secret's or config's version (never its value). Changing one
  changes the digest and rolls the deployment, as a changed pod template would.
- `infra.Manager` checks every reference when saving (the secret or config exists and
  has the key) and refuses new secret references unless the caller may manage secrets
  (`infra.AllowSecrets`, set by the API for owners and admins). The refusal is an
  `infra.SecretsNeeded` naming the secrets: the assistant then asks a person whatever
  the mode, and applies the change only when the one who approved may manage them
  (`Answer.ManagesConnections`, set by the API from their role).
- A secret, config, volume or network in use (its status lists `usedBy`) cannot be
  deleted. Table `credential_refs` now records only the optional `registry` connection
  a workload pulls with, so that connection cannot be deleted or renamed while in use.

### Private registries (`runconfig/registry.go`)

Registry logins are ordinary connections of the `dockerRegistry` type; there is no
registries file. `Resolver.RegistryLogin(ws, image, name)` picks the login for a pull:

- the image's registry host comes from `oci.RegistryHost` and a connection's `server`
  is put in the same form by `oci.NormalizeRegistry` (scheme and path dropped,
  lowercase, `:443` dropped, other ports kept; empty, `docker.io`, `index.docker.io`
  and `registry-1.docker.io` are Docker Hub);
- with an explicit `registry` (pods, deployments and jobs), that connection must be a
  `dockerRegistry` for the image's host, checked on save by `infra.Manager`
  (`checkRegistry`), so a login is never sent to another registry; adding one needs
  no connection permission since the container never sees the login;
- without it, the workspace's registry connections for that host are used, the first
  by name; none pulls anonymously.

The orchestrator (before starting replicas), the job runner (before a run), image
builds (`BuildLogins` gives `container.BuildRequest.Auth` the login of each base image)
and `POST /images/pull` use it. `oci` wraps 401/403 answers in `oci.ErrUnauthorized`
(the Docker engine maps the daemon's "denied"/"unauthorized" messages to it), and
`runconfig.ExplainPull` turns it into an error, and a `Failed` event, that says which
host needs a connection or which connection's login to check. Changing `registry`
does not change the spec hash: it replaces no replica.

### Who may use an image that is already here (`oci/access.go`)

Every workspace shares one image store, so a name being present says nothing about
who may run it. Without a check, an image one workspace pulled with its registry
login, or built, would run for any workspace that names it (Kubernetes has the same
gap; the kubelet closes it by remembering which credentials pulled each image). The
store keeps `access.json` (mode 0600), one record per image name:

- `public`: a registry gave it without a login. Anyone uses it, with no request.
- `scopes`: the workspaces that pulled it with a login the registry accepted. `Auth`
  carries the workspace as `Scope` (set by `RegistryLogin` and the container nodes;
  never sent anywhere). They use it again without a request, even offline.
- `local`: built on this server; its scope is the workspace that built it
  (`BuildRequest.Scope`), and nobody else may use it, build over it or replace it
  with a pull (`oci.ErrNotYours`).

`Store.Ensure` applies it: a workspace that is not on the record is sent to the
registry with its own login. The registry decides; the layers are already here, so
the answer costs one manifest request and no download, and the workspace is added to
the record. A pull with a login that moves the name to another image clears the
record. An image asked for by id is allowed when one of its names is. Names with no
record (imported archives, images stored before records existed, images built by the
server itself) are open. `container.VisibleImages` filters lists the same way:
`GET /images` shows a member what the workspace may use and instance administrators,
who manage the store, everything; the *Container image* node lists and removes only
the workspace's. The Docker engine keeps no such record: its daemon shares every
image, as Docker does.

### Workspace quotas (`domain/quota.go`, `infra/quota.go`)

Workspaces already separate infrastructure the way Kubernetes namespaces do (names,
networks, DNS, permissions). A quota is the ResourceQuota part: an instance
administrator caps the CPUs, memory and replicas a workspace's pods, deployments and
running jobs may use in all (`PUT /workspaces/{ws}/quota`, `capi workspace
quota`, the bar on the Infrastructure page). A deployment counts its limits times its
replicas; with a CPU or memory cap every pod, deployment and job needs that limit.

- `Orchestrator.Apply` checks it, so every way of changing a deployment or pod (edit,
  file, rollback, workflow node) is covered. A change that does not grow a
  capped amount is always allowed, so a workspace over a lowered quota can still
  shrink; a rollback is never refused for a missing limit.
- Saving a job refuses one without the capped limits or bigger than the whole quota.
  At run time `jobs.Runner.admit` reserves the run's share (one replica plus its
  limits) next to the deployments and the other runs in progress; a run that does
  not fit fails at once with the reason and, with retries, is tried after the back-off.
- Deployments made before the quota without a limit are listed as not counted
  (`unlimited`) until they get one. Quotas live in `workspace_quotas` (one row per
  capped workspace) and every change is audited (`workspace.quota`).

### Volumes

A volume is a resource (`kind: volume`, optional `sizeMb`) in the generic table; the
engine knows it by a name that carries the workspace's key (`domain.VolumeDisk`), so two
workspaces' volumes of the same name never meet. A pod, deployment, job or build that
names a volume that does not exist is refused; a workflow step that names one creates it
(`Store.EnsureVolumes`), and it then shows with the others. Engines that keep volumes
implement `container.VolumeStore` (sizes for the built-in engine). A volume's status
lists who mounts it, and it can be deleted only when nothing does.

Files go in and out of a volume without a workflow (inputs for jobs in; their
results out) through the volume's actions (`files`, `read`,
`write`, `remove`), `capi infra volume cp` and the page's *Files* window, over
`/workspaces/{ws}/volumes/{vol}/files` (list, download, upload, delete). The handlers
validate and audit (`infra.volume.file.write`, `infra.volume.file.delete`);
`infra.Manager` (`volume_files.go`) does the work on an `os.Root` that the engine opens on
the volume (`container.VolumeRoots`, built-in engine only; with Docker the routes answer
501, as Docker keeps volumes inside the daemon). Paths are relative: an absolute path or
`..` is refused, and the root keeps links a container left from reaching outside the
volume. An upload needs the volume to exist, makes missing folders, streams to a file
beside the target that is renamed into place, and stops at
`containers.volume_upload_max_mb` (512 MB). A folder is deleted only with
`recursive=true`.

## Docker integration

`internal/docker` is a small Docker Engine API client over the daemon socket (standard
library only). It backs the Docker engine above and the *Docker* nodes, which manage an
existing Docker host (local or remote) directly. Nodes reach it via `Context.Docker()`,
which dials the host of the step's *Docker host* connection (`dockerHost`), or the local
socket without one. Infrastructure nodes (`docker.container`, `docker.exec`,
`docker.image`, `docker.network`, `docker.volume`) are **idempotent**:
- `run` creates a container, or recreates it only when its spec changed (a hash of the
  spec is kept in the `io.capivaraflow.spec` label), otherwise just makes sure it runs;
- `ensure` creates networks and volumes only when missing;
- every result says `changed` and `action`, so re-running a workflow is safe.

Everything capivaraflow creates is labelled `io.capivaraflow.managed`, `io.capivaraflow.workspace`
and `io.capivaraflow.workflow`. `run` refuses to replace a container capivaraflow did not create.

## Node modules

`internal/modules` loads integrations that are not compiled in.

- A module is a folder in `<data_dir>/modules/<id>/` with a `module.yaml` (see [modules.md](modules.md)).
- At start, `modules.Manager.LoadAll` registers its step and connection types in the same `nodes.Registry` as the built-in ones. The engine, palette, assistant and MCP see no difference, apart from `source: module`.
- A step either builds one HTTP request from its settings with `{{ }}` templates, or runs a `.js` file in a fresh goja runtime (`script.RunModule`) whose only outside access is `http.request`.
- Both paths go through one HTTP client. It allows only the module's declared hosts, over HTTPS, redirects included, with time and size limits.
- Administrators install and remove modules through `/api/v1/modules`, from GitHub (`codeload.github.com`) or a .zip. The archive is unpacked into a temporary folder, checked, then swapped in. A failed load restores the previous version.

## Triggers

[`internal/scheduler`](../internal/scheduler) activates the triggers of every
**published and active** workflow:
- **cron** schedules, through robfig/cron;
- **module triggers**: `/hooks/m/<workflow id>` takes a service's signed calls for an
  active workflow whose trigger comes from a module (handshake, signature, events script,
  filters, deduplication in `trigger_events`, one queued run per event);
- **webhooks**: `/webhook/<path>` runs the published version, and `/webhook-test/<path>`
  runs the draft while the editor listens;
- **hosted forms** (`trigger.form`): the SPA page `/form/<path>` (`/form-test/<path>` for
  the draft) reads `GET /api/v1/forms/<path>` and posts the answers to it; the server
  checks them (`core.Form.Check`: required, e-mail, number, date, choices) and starts
  the run with one item of answers (mode `form`). Submissions are rate limited per
  address;
- **Telegram messages** (`trigger.telegram`): each check asks the bot's updates and waits
  up to 20 seconds for one (long polling), so a message starts its run within a second or
  two; the connection's token is read through `Scheduler.Secrets`.
- **feeds** (`trigger.feed`): checked every N minutes (`scheduler/poll.go`); the ids
  seen are kept per workflow and step in `trigger_states`, so each new entry starts at
  most one run, also across restarts.

**Workflows calling workflows**:
- A workflow that starts with `trigger.called` is a reusable unit.
- The `flow.call` block runs it **inline** (`engine/subflow.go`), once with all items or
  once per item. The callee's items become the call's output: the main output of the
  callee's steps that have no outgoing connection.
- The callee is recorded as its own execution (mode `subworkflow`, trigger data names
  the caller).
- Production runs use the callee's published version. A draft run may call an
  unpublished callee's draft.
- Calls nest at most `engine.MaxCallDepth` (8) levels, which stops runaway recursion.

## AI assistant

See [agent.md](agent.md). In short, `internal/agent` runs a tool-using loop per
conversation turn. Its tools are:
- read the graph;
- search node types;
- apply patches;
- run the workflow;
- ask the user;
- request a connection;
- delegate to subagents.

External agents (the Codex, Claude Code and Antigravity CLIs, OpenCode) get the same tools over an internal MCP endpoint.

`internal/room` runs agent rooms: several agents (each a provider, model and
instruction) and people of a workspace in one discussion. It decides who answers a
message (mentions, replies, the room's setting), builds each agent's context
(`context.go`: system prompt, decisions, quoted message, recent messages fitted to the
window), runs one round per room (local providers one at a time, remote APIs
`llm.room_parallel` at once) as plain completions without tools, and streams to
`room:<id>`. Tasks (`tasks.go`) run only after the creator or an administrator approves
them, through the assistant in Ask mode on a room conversation of the workflow
(`conversations.room_id`), with approvals limited to the same people
(`agent.Options.ApproveBy`). See [agent.md](agent.md#rooms-several-agents-and-people-in-one-discussion).

## LLM providers

[`internal/llm`](../internal/llm) exposes the `Provider` interface (streaming chat with
tools) and `ExternalAgent` (agents that run their own loop and call our tools over MCP).
The `Manager` resolves providers per workspace from the database or from environment
variables (`env-anthropic`, `env-openai`, `env-ollama`, `env-nvidia`) and caches them.

Workflow AI steps use the manager through `nodes.LLM.Complete` (one turn, optionally with
a JSON schema and a temperature: `Request.Schema` becomes `response_format: json_schema`
on OpenAI-compatible servers, llama.cpp included, and structured outputs on Anthropic) and
`nodes.ToolLLM.Chat` (one turn of a tool-calling conversation, for `ai.agent`; refused
with `nodes.ErrNoToolCalls` for Codex CLI, Claude Code CLI, Antigravity CLI and OpenCode). See [nodes.md](nodes.md#ai-steps).

## Persistence

[`internal/store`](../internal/store) uses [bun](https://bun.uptrace.dev). The same
code runs on SQLite (pure-Go driver, `data_dir/capivaraflow.db`, WAL mode), Postgres and
MySQL/MariaDB. One file per resource, named after its table, holds its row struct and
queries; the schema is in [`internal/store/migrations`](../internal/store/migrations), one
migration per file, each with its own frozen copy of the tables it creates (see
[development.md](development.md#database-migrations)).

## Manifests folder

[`internal/autodeploy`](../internal/autodeploy) applies a folder of YAML files when they
change, like the manifests folder of k3s (`manifests.dir`, default `data_dir/manifests`;
`off` turns it off). Every 10 seconds it reads the folder and applies new or changed
files, several documents per file with `---`, in dependency order: tables, then every
infrastructure document (`kind:`) in one apply (which orders the kinds itself), then
workflows and apps; a file that failed is tried again once a
minute. Files at the top go to the oldest workspace, files in a subfolder to the
workspace with that name or id.

It does not apply anything itself: each document goes through `ctl.Apply`, the code
behind `capi apply --publish`, with a client whose transport is the server's own
router (`api.Server.InProcess`). The request carries a context value naming the user it
acts as (the workspace's owner) and the audit log says `via: manifests`; no token
exists, and routes that need a person signed in stay closed, as for an API key. So the
folder has exactly the validation, permissions and audit of the API. Deleting a file
deletes nothing. `GET /manifests` (administrators), `capi admin manifest` and Settings
show what each file did.

## Backups

[`internal/backup`](../internal/backup) makes one `.tar.gz` of the whole server, like a
k3s etcd snapshot: `manifest.json` first, then a consistent copy of the SQLite database
(`VACUUM INTO`, no downtime), each workspace's tables (`userdata/<ws>.db`, same way),
`acme/`, `modules/` and, with the built-in engine, the named volumes. The engine archives
each volume itself (`Native.PackVolume`, a helper inside the containers' user namespace):
a database keeps its files closed to every user but its own, the server's included.
Owners in the archive are the container's; a restore writes the files as the server's
user (root inside containers) and does not set owners yet. Images are left out
(they are pulled or built again) and so is the master key: secrets stay sealed by it.
With Postgres or MySQL the manifest says `database: external` and that database is
backed up with its own tools. Backups run in the background, one at a time, written to
`.<name>.partial` and renamed when complete, on a schedule, in `backup.dir` (default `data_dir/backups`). The schedule
and the retention (newest N, at most D days; the newest backup always stays) are
`backup.Settings`: an administrator changes them while the server runs (Settings >
Backups, `PUT /backups/settings`, `capi admin backup settings`), they are kept as an
instance setting, and `backup.schedule` / `backup.keep` in the configuration are only
what a new server starts with. Restoring is offline
(`capi local restore FILE`): it refuses while the server answers, moves what it
replaces to `data_dir/before-restore-<time>` and extracts, refusing paths that leave the
data directory and never following symlinks.

## User data

The data users keep is not capivaraflow's: [`internal/userdata`](../internal/userdata) keeps
it in an SQLite file per workspace, `<data_dir>/userdata/<workspace>.db`, whatever
database capivaraflow itself uses. The file holds its own table definitions
(`_capivaraflow_tables`), so it is complete on its own for backup, export or removal.

- A table has typed columns (`text`, `number`, `boolean`, `date` as RFC 3339, `json`)
  plus `id`, `created_at` and `updated_at`. Physical tables are `t_<name>`; names are
  checked (`^[a-z][a-z0-9_]{0,62}$`) and every value is a bound parameter.
- Values are converted to the column type (`"5,41"` becomes 5.41); unknown columns are
  an error, so a typo does not vanish. Writing steps can create the table and add the
  columns new fields need (`EnsureTable`).
- A table can belong to a project and a folder of it, like a workflow: `project_id` and
  `folder_id` in `_capivaraflow_tables`, nullable (NULL is "no project"; older files get
  the columns when opened, and their tables stay in no project). The file does not know
  the projects, so the API checks the place (a project of the workspace, a folder of that
  project) and refuses to delete a project or folder that still holds tables. Names stay
  unique per workspace: steps, app blocks and MCP find a table by name wherever it is.
  A table the assistant creates, or that a `table.insert`/`table.upsert` step creates,
  goes into the project of the workflow it belongs to.
- One writer per workspace file; queries return at most 1000 rows.
- Reached by the `table.*` steps (`Context.Tables()`), the REST API
  (`/workspaces/{ws}/tables…`, rows, query, CSV import and export), the Data page, the
  assistant (`list_tables`, `create_table`, `query_table`), MCP and `ctl`.

The user's own databases (PostgreSQL, MySQL/MariaDB) are reached through connections
by the `postgres.query` and `mysql.query` steps; they have nothing to do with
capivaraflow's database either. Both dial through `nodes.Context.Dial`: a host that is
the name of a service of the workspace (a database in a deployment) is reached
through `Orchestrator.DialService`, on the container's own port, so nothing needs
publishing on the server; any other host is dialled as usual. The container takes its
password from a secret (`POSTGRES_PASSWORD: {secret: db, key: password}`) and the SQL
steps' connection holds the same password.

## Apps

An app (`domain.App`, table `apps`) is a set of pages. A page is a stack of
**sections** (bands with their own background, width and spacing), and each section
is a 12-column grid of **blocks**: heading, text, card, button, image, video, divider,
spacer, stat, gauge, chart, table, list, form. Blocks are bound to the workspace's
tables and to workflows; nobody writes HTML. The panel manages apps under
`/workspaces/{ws}/apps`; visitors open them at `/apps/<id>` (or at a route's own
address), served by the embedded UI.

- Looks are data, never CSS: the app has a `theme` (`AppTheme`: colours, light or dark,
  fonts, corner radius) and every section and block an optional `style` (`AppStyle`:
  background, text colour, picture with a dark overlay, padding, corners, border,
  shadow, horizontal and vertical alignment, text size and weight, frame, a
  section's minimum height, and the screens it is hidden on).
  `App.Normalize` only lets hex colours and plain `https://` or `/` addresses
  through, so the values can be written into a style attribute as they are.
- `blocks` straight on a page is the short form of a page with one section;
  `App.Normalize` stores it as a section.
- A page can have **filters** (`AppFilter`: a period, a choice, a search). The page
  sends what the visitor picked as `?f.<filterId>=value` with each data request and
  the server (`pageFilters`) turns it into table filters, only for blocks whose table
  has the filter's column and only with values the filter allows.
  `GET /apps/{app}/filters/{filter}/options` lists a choice filter's values when they
  come from a table. `refresh` on the page says how often the data is read again.
- A chart with a `series` column is grouped twice (`userdata.Store.AggregateSeries`,
  at most 8 series); a stat with `spark` also gets its latest 40 values.

- **Pictures** come from an address or from the workspace's media library
  (`internal/media`, table `media`, files in `data_dir/media/<workspace>/<id>`): PNG,
  JPEG, GIF or WebP up to 10 MB, 500 MB per workspace, told by the file's first bytes.
  `GET`/`POST /workspaces/{ws}/media` and `DELETE …/media/{id}` manage them
  (`capi app media`, `list_media` for the assistant and MCP); `GET /media/{id}`
  serves one to anyone who has its address (the id is 128 random bits), also on an
  app route's own domain. The editor's picture fields open the library
  (`lib/media/MediaPicker.svelte`). Backups carry the folder.
- An **editable table** block (`edit`, `add`, `remove` in its settings) lets workspace
  members change rows in place (`api/app_rows.go`: `POST …/blocks/{block}/rows`,
  `PATCH`/`DELETE …/rows/{row}`; `lib/apps/TableBlock.svelte`). Each right is the
  author's choice; a change reaches only the block's table, its columns and the rows its
  conditions show; and a signed-out visitor of a public app always gets the table
  read-only. The data answer carries `can` for the caller.
- A **video** block (`api/app_video.go`) plays a file from a named volume of the app's
  workspace: its `file`, or the file in `column` of the newest `table` row that matches
  its `where`. `GET …/blocks/{block}/file` streams it with range requests. With `list`
  (1–50) the data answer also carries the newest rows as `choices` and the viewer picks
  one with `?row=<id>`; the server serves a row only if it matches the block's own
  filters, so no other row or path can be read. With `download` the viewer shows a
  Download button and `?download=1` answers with `Content-Disposition: attachment` and
  a plain file name.

- Access is the author's choice: `internal` (signed-in members of the workspace),
  `restricted` (members, and the holders of the app's personal links) or `public`
  (anyone).
- A **personal link** (`domain.AppLink`, table `app_links`) is made per person in the
  app's settings and can be taken back on its own. It is `/apps/<id>#key=<token>`: the
  key travels after the `#`, so it is in no request line, log or `Referer`. The app
  page trades it (`POST /apps/{app}/enter`) for an HttpOnly cookie `capi_app_<id>` on
  the address it was opened at and removes it from the address bar; `openApp` then
  lets the cookie's holder in as a visitor (never as a member, whoever they are signed
  in as). Only the key's hash is stored, and the key of one app opens no other. A
  restricted app without a link answers `403 app_link`, which the page shows as
  "opens with a personal link" instead of the sign-in form. On a route's own address
  the same link works with that address in place of the panel's.
- The page reads data through `/api/v1/apps/{app}/blocks/{block}/data`. The server
  answers from the block's saved settings only, so a block shows just the table and
  columns its author chose (`api/app_handlers.go`).
- A form (`…/submit`) keeps only the fields it declares, writes them as a row (the
  table and columns are created when missing) and/or runs its workflow. A button
  (`…/press`) runs its workflow. Both call `Engine.CallFromApp`, which runs the
  published version from its `trigger.called` step; a `message` field in the
  output is shown to the visitor.
- Forms and buttons are limited to 20 requests a minute per app and address.

## Frontend

The SvelteKit SPA lives in `internal/ui/web` and is built with adapter-static.
`internal/ui` embeds it into the binary. See [frontend.md](frontend.md).

## HTTP surface

| Path | What |
|---|---|
| `/api/v1/...` | REST API (session cookie or `Authorization: Bearer <api key>`) |
| `/api/v1/workspaces/{ws}/workflows/{id}/events` | SSE stream for the editor |
| `/webhook/*`, `/webhook-test/*` | workflow webhooks |
| `/webhook-resume/{execution}/{token}` | resumes a run's "Wait until its address is called" steps |
| `/hooks/m/{workflow}`, `/hooks/m/{workflow}/{step}` | a module trigger's address: the service's handshake (GET) and signed deliveries, one run per event ([modules.md](modules.md#triggers-triggers)) |
| `/api/v1/forms/*`, `/api/v1/approvals/{execution}/{token}` | public: hosted forms and approval pages (SPA pages `/form/*`, `/form-test/*`, `/approval/*`) |
| `/api/mcp/agent` | MCP JSON-RPC for external agents; per-turn bearer token, bound to one agent run |
| `/mcp` | MCP for agent harnesses: API keys of the `mcp` scope ([mcp.md](mcp.md)) |
| `/.well-known/oauth-protected-resource`, `/.well-known/oauth-authorization-server`, `/oauth/register`, `/oauth/authorize`, `/oauth/token` | MCP sign-in (OAuth 2.1, `internal/api/mcp_oauth.go`); the consent page is the SPA's `/oauth-consent` |
| everything else | the SPA |

Cookie-authenticated mutating requests must send `X-Requested-With` (CSRF guard), and a
JSON body sent without an `Authorization` header must say `Content-Type: application/json`
(415 otherwise; this stops login CSRF through cross-site form posts).
