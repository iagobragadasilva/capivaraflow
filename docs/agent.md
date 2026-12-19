# The AI assistant

The assistant builds workflows by chatting with the user while they watch the canvas.
It lives in [`internal/agent`](../internal/agent).

## Two kinds of conversation

The round button in the corner of every screen (the dock, see
[frontend.md](frontend.md#assistant-dock)) opens the assistant:

- **In a workflow's editor** it is that workflow's conversation
  (`/workflows/{id}/conversation…`), one per person and workflow, with every tool.
- **Anywhere else** it is the **workspace assistant** (`/assistant/conversation…`), one
  conversation per person and workspace (`Store.ConversationForWorkspace`: a
  conversation whose `workflow_id` is empty, so no schema change). It belongs to no
  workflow, so the tools that change "the current workflow" (`get_workflow`,
  `apply_patch`, `set_workflow_info`, `pin_data`, `run_workflow`) are left out of the
  list and refused if called (`run.allows`); `workspacePrompt` tells the model so and
  points it at apps, tables and infrastructure, and at a workflow's address for
  workflow work. Each message carries `page {kind, id, name, path}`, the screen it was
  written from (the browser takes it from the address and the page title); the hidden
  context note says `screen: app "Sales" (id sales) at /apps/sales/edit`, so "this app"
  means the open one. Its events go to the conversation's own topic
  (`eventbus.ConversationTopic`, streamed at `/assistant/events` to that person only),
  and its questions and approvals can be answered only by that person or a workspace
  administrator (as a room's are by the room's creator). When it saves an app, a table
  or infrastructure, the screen showing it loads again (`onAssistantChange`). From the
  CLI the workspace assistant is `-`: `capi workflow assistant ask - "…"`.

## Turn loop

1. `Agent.Send` stores the user's message and starts a goroutine for the turn. Each
   conversation has at most one active turn; `Stop` cancels it.
2. `loop()` resolves the provider and model (per message, chosen in the UI). It then
   streams the model's answer with the tool list and runs the requested tools. Tool
   results are fed back until the model stops calling tools or the iteration limit
   is hit.
3. Every step (text, thinking, tool call, tool result) is persisted as `llm.Part`s and
   published on the event bus, so the UI renders it live and after a reload.

The system prompt (`prompt.go`) is stable so providers can cache it. Per-turn facts
(mode, graph revision) travel in a hidden context note.

## Tools

| Tool | Purpose |
|---|---|
| `get_workflow` | current graph, compact |
| `search_node_types`, `get_node_type` | discover nodes and read their parameter schema and `AgentHints` |
| `apply_patch` | change the graph through domain patch operations, validated server-side (unknown parameters are refused with the list of real ones, retry and continue-on-error written as parameters are moved to the step, and a new `table.update` without conditions needs `all`; a list or object a model sends as JSON text in quotes is read as the value, for every tool whose schema asks for an array or an object); also adds canvas notes (`add_note` with `around` frames a part of the workflow, which the prompt asks for in workflows of more than about six steps) |
| `set_workflow_info` | rename, describe |
| `pin_data` | pin sample output on a node (for example, a webhook trigger) |
| `run_workflow`, `get_execution` | test and inspect |
| `list_workflows` | find existing workflows (and which are callable) to reuse with `flow.call`; the query matches any of its words, accents aside, best match first |
| `list_media` | see the pictures uploaded for apps and get their addresses |
| `list_tables`, `query_table` | see the workspace's data tables and check what a workflow stored |
| `create_table` | create a data table in the project of the workflow being built (blocked in plan mode; audited); `table.insert`/`table.upsert` can also create it |
| `list_apps`, `get_app`, `save_app` | read and build low-code apps from blocks (`save_app` is blocked in plan mode). The block reference is `domain.AppGuide`; the prompt tells the assistant to keep data in tables and screens in apps, never HTML from a Code step |
| `run_workflow` with `check: true` | a check run: nothing changes, no approval is asked, and the result carries `plan` (what each infrastructure step would do, which steps were skipped) |
| `infra_overview`, `infra_events`, `list_containers`, `container_logs`, `container_action`, `get_quota` | the overview of the infrastructure (every kind by state, what failed and why), recent events, the containers with their CPU and memory, a container's logs, stopping, starting or removing one (approved like any change, blocked in plan mode, audited) and the quota (`internal/agent/infra_overview.go`) |
| `infra_kinds`, `list_infra`, `get_infra`, `create_infra`, `edit_infra`, `delete_infra`, `apply_infra`, `diff_infra`, `infra_action` | see and change the workspace's infrastructure resources (pods, deployments, routes, jobs, volumes, secrets, configs… see [infrastructure.md](infrastructure.md)) through `internal/infra.Manager`, the same path as the API and `capi` (`internal/agent/infra.go`). Every write is first checked with a dry run, does nothing when nothing changes, and otherwise asks the user to approve the field changes (an `infra` interaction) unless the conversation is in auto mode; a change that makes containers read a secret they did not read, or that writes a secret, is asked about in every mode and needs an owner's or admin's approval. Actions that change something (`restart`, `run`…) are approved the same way (with `dry_run` they only check, and need no approval); shell and port-forward are not offered (they need a terminal), `request` (an HTTP request from inside a pod or service) is how the assistant tests what it built. Writes are blocked in plan mode. What it creates without a `project:` goes into the project of the workflow being built; `list_infra` shows each resource's project and takes `project` to list one, and marks what a workflow owns (`managedBy`) or let go (`noOwner`). Infrastructure that belongs to a workflow is built by placing `infra.<kind>` steps in it (applied when the workflow is published) rather than created directly; `infra_action` with `attach` hands an existing resource to a workflow |
| `list_credentials`, `request_credential` | use existing connections, or ask the user for a new one through a secure form; the agent never sees secrets |
| `ask_user` | structured questions with options: one short sentence each (at most 200 characters, longer ones go back to the model), the explanation in the message before |
| `fetch_url` | read documentation pages |
| `delegate_task` | start a subagent |

**Links are whole.** `Agent.SetPublicURL` gives the assistant the server's address (the
panel's domain, else its own host and port). Tools that return an address (`list_apps`,
`save_app`) return the full link, the hidden context note of each turn states the
address, and the prompt forbids made-up domains: with a path alone, a model filled in a
domain of its own.

**Editing a message.** `POST …/conversation/messages` takes `replaceFrom`, the id of an
earlier message of the person (`Agent.SendFrom`): that message and everything after it
leave the conversation and the new text takes its place. It serves an edited message and
an answer asked for again (the same text sent anew). Only the conversation goes back:
what the assistant built stays on the canvas. `capi workflow assistant ask … --replace-last`
does it for the last message.

**Calls that never finished.** A turn can stop while a tool waits (the person stops it,
or writes a new message instead of answering a question). Before the conversation goes
to a model, `closeCalls` gives each such call a result saying it was interrupted:
providers refuse a call without one, and a model would take it as still open. The panel
shows the call as "not finished". `ask_user` also takes its questions as JSON text,
which some models send, and a closed connection form tells the model not to ask for it
again. `query_table` ignores an order or a filter without a column (`sort: "-"`).
While a question waits, the panel says "Waiting for your answer to go on", the round
button carries a question mark instead of the working dot, and `capi workflow assistant` prints
"(the assistant waits for your answer to go on …)".

A message gets at most 40 steps (25 for a subagent). A tool call repeated with the same
input and the same result gets a note telling the model that doing it again changes
nothing. At the limit the model is asked, without more tool calls, for a short summary of
what it did, what failed and what is left; that summary (or a plain message when it has
none) closes the turn, so the conversation never ends on a tool result. The prompt asks
the assistant to look at the existing workflows, tables and apps first, and says that
fetching an API on a schedule into a table is a workflow, not a job.

## Modes (chosen by the user per message)

| Mode | Behaviour |
|---|---|
| `plan` | talk and propose; no graph changes, no runs |
| `ask` | every patch needs the user's approval |
| `auto` | edits the draft freely |

Running a workflow asks for approval based on node **risk** (`nodes.Risk`):
- `destructive` nodes always need approval;
- `write` nodes need approval except in `auto` mode;
- `read` nodes never do.

Approvals, questions and connection requests are **interactions**, shown as cards in the
chat. `Resolve` answers them. Publishing is always done by the user.

## Subagents

`delegate_task {role, title, task}` starts a child run with its own private history and
a restricted tool list. Several delegations in one model response run in parallel.

| Role | Tools | Use |
|---|---|---|
| researcher | search/get node types, get_workflow, list_credentials, list_workflows, list_tables, query_table, fetch_url | learn an unknown API |
| tester | + apply_patch, pin_data, run_workflow, get_execution | test-and-fix cycles |
| reviewer | get_workflow, get_node_type, get_execution, list_credentials | risk review before finishing |

Each role can use its own provider and model (`Options.Subagents`, kept in the browser).
The subagent's record (steps, report) is stored in the tool result's `Meta`, which is
never sent to models. The UI shows it as a collapsible block.

## Provider groups

`llm.Kinds` (`internal/llm/kinds.go`) describes every provider kind: name, whether it
needs a key or a base URL, a model hint, and its **access**:
- `api`: official HTTP APIs (Anthropic, OpenAI, NVIDIA, Ollama, OpenAI-compatible) that
  need only a key or a server address;
- `cli`: coding tools installed on the server that capivaraflow adapts (Codex CLI, Claude Code
  CLI, Antigravity CLI, OpenCode),
  with their own login, plan and agent loop.

`GET /api/v1/provider-kinds` returns the catalog, with `installed` for CLI kinds
(looked up on `PATH`); the providers list carries `access` and `installed` too. The
settings screen and the model picker show the two groups apart, and provider creation
validates against the catalog. A new kind is added there first.

## Small local models (compact mode)

Before each run the assistant asks self-hosted servers how large the model's context
window is: llama.cpp answers `/props` (also through its model router), Ollama answers
`/api/show` (`num_ctx`, 4096 when the model sets none). Cloud APIs are not asked. Below
24,576 tokens the run is compact (`internal/agent/compact.go`):

- a short prompt instead of the full builder prompt;
- 11 tools (search and read node types, read and patch the workflow, name it, run it,
  read an execution, ask the user, list connections and tables, create a table); no
  infrastructure, apps or subagents;
- answers capped at 2048 tokens (a quarter of the window when smaller);
- tool results cut (old ones hard) and the oldest turns dropped so the conversation fits,
  always restarting at a plain user message. The stored conversation is not changed.

Prompt and tools take about 2,200 tokens instead of about 7,900.

## Long conversations (summaries)

`internal/agent/summarize.go`. Before each model call the assistant estimates the size of
what it is about to send (about 3.5 characters a token). Past a share of the model's
context window it asks the same model to summarise the older turns. The window comes
from the server for llama.cpp and Ollama, and is a safe value for cloud providers
(200k Anthropic, 272k OpenAI, 128k others).

| | Small models (window under 24,576) | Large models |
|---|---|---|
| Starts at | 60% of the window | 80% of the window |
| Kept word for word | about a sixth of the window | a quarter of the window, at most 40k tokens |
| Summary | at most 150 words: goal, what is built, open errors, next step | at most 900 words in sections: goal, decisions, current state, done, open, next step |

- **What is kept**: only whole turns, starting at a user message, so a tool call always
  keeps its result. A single turn too large to keep (a long run of tool calls) is
  summarised too.
- **What the summariser reads**: the conversation as plain text, with tool results
  cut. Any model can read it, whichever provider wrote the history.
- **Storage**: the summary is appended as a `summary` part with `keepFrom` (the first
  message kept). Nothing is deleted. The user still sees every message, plus a
  collapsible "older messages were summarised" card. Only what goes to the model
  changes: the latest summary, then the kept turns, then what came after.
- **Later summaries** read the previous one, so nothing is lost twice.
- **Failures**: if a summary fails, the turn goes on. Small models still have
  `fitHistory`.

On request: the "Summarize conversation" menu item, `capi workflow assistant compact WORKFLOW
[--focus TEXT]` or `POST /conversation/compact {focus, providerId, model}`. This
summarises whatever the size, with an optional focus on what to keep in detail. External
agents (Codex, Claude Code, Antigravity, OpenCode) keep their own conversation and are not summarised.

## When the provider fails (retries)

`llm.Retry` (`internal/llm/retry.go`) sends a model call again when the provider answers
408, 425, 429, 500, 502, 503, 504 or 529, says it is overloaded, or cannot be reached (a
local server restarting).

- **Waits**: what the provider asked for (`Retry-After`, up to two minutes); otherwise
  2, 4, 8 and 16 seconds, plus up to a fifth more at random.
- **Attempts**: the assistant tries up to 5 times. Workflow AI steps try up to 4.
- **No duplicates**: a call that already streamed text is never repeated, so nothing
  reaches the user twice.
- **The Anthropic SDK's own silent retries are off**, so every wait is visible.
- **What the user sees**: each wait is an `agent.retry` event (`reason` is `rate_limit`,
  `overloaded`, `server` or `network`, plus `attempt`, `max` and `seconds`). The panel
  turns it into "The provider hit its rate limit. Trying again in 8 s (2/4)", with a
  countdown.
- **When it gives up**: `agent.finished` carries the error and, when the provider is to
  blame, a `reason` from `llm.Problem` (`internal/llm/problem.go`): `auth`, `access`,
  `quota`, `model`, `no_model`, `rate_limit`, `overloaded`, `server`, `silent`, `network`
  or `request`. The panel shows a sentence for each (`provider.fail.*`) above the
  provider's own words.
- **A provider that says nothing**: a hosted provider has two minutes to start answering
  (`ResponseHeaderTimeout`); after that the call fails as `silent` and is not sent again,
  since it would wait in the same queue. Local servers (Ollama, OpenAI-compatible) get
  the whole call's time, because they may have to load the model first.
- **No model chosen**: a call without a model, to a provider with no default, uses one
  of the provider's own list (`llm.PickModel`): NVIDIA and OpenAI list embeddings, speech
  and filter models next to the chat models, so those are skipped and known chat
  families are preferred; other servers use the first of their list. The call fails as
  `no_model` only when the list cannot be read or holds no chat model.

When the provider refuses the call for being longer than the model's window
(`llm.ContextOverflow`: HTTP 400/413 with a context-length message from llama.cpp,
OpenAI, Anthropic and others), the assistant summarises the whole conversation once and
sends it again (`reason: "context"`).

## Model, reasoning level and context meter

Below the message box sit the model menu (with the reasoning level), the mode menu and
a context meter. The meter is a ring with the share of the window in use; its popover
gives the numbers, marks where the automatic summary starts and has "Summarize
conversation". It reads `GET /conversation/context?providerId=&model=` (`used`,
`window`, `compactAt`, `small`). That route estimates the next call with the same measure
that starts automatic summaries, so the meter and the trigger always agree.
`capi workflow assistant WORKFLOW` prints the same line.

The model menu lists each provider's models (`GET /providers/{id}/models`). The choice
goes with every message (`providerId`, `model`), so a conversation can switch models
between turns; history is kept in a provider-neutral form. `effort` sets how much the
model reasons: `off`, `low`, `medium`, `high` or `max`. Empty means high.

The browser remembers the last choice. A remembered provider the workspace no longer
has (deleted, or saved for another server) is forgotten and the workspace's default
answers; the server refuses a message naming a provider that does not exist (400 on
`providerId`) before keeping it or starting the turn. With no provider at all the panel
says what a provider is and where to get one (Claude, OpenAI, NVIDIA, Ollama), keeps the
message box shut, and links to `/settings/workspace#providers`, which opens the form to
add one (`lib/settings-links.ts`; the tour, the model menu and the canvas use the same
link).

The panel counts as working from the moment a message is sent, not when the server
answers: a turn that fails at once can finish before that answer. Stop asks the server
whether a turn is still running when no "finished" event follows, so it never stays
stuck.

A model field may list several models separated by commas (`a, b`), here, in the AI
steps and as a provider's default: `llm.StreamModels` sends the call to the first and
moves to the next only while one is busy (overloaded, rate limited, unreachable or
silent) and has sent nothing yet. Context windows are read for the first.

| Provider | Field set |
|---|---|
| Anthropic | `output_config.effort` on models with adaptive thinking (`off` becomes `low`) |
| OpenAI and NVIDIA | `reasoning_effort` (`off` is `none`, `max` is `high`) |
| llama.cpp and Ollama | the same, plus `chat_template_kwargs.enable_thinking=false` when off (Qwen3 and similar), which makes small local models much faster |

OpenAI-compatible providers get no reasoning field unless the user picks a level. So
models that cannot reason never receive a field they would reject.

## External agents (Codex CLI, Claude Code CLI, Antigravity CLI, OpenCode)

Providers implementing `llm.ExternalAgent` run their own loop. capivaraflow uses this to work
with a ChatGPT plan through the official Codex CLI (`codex exec --json`), and the flow
is:
1. Each turn binds a random bearer token to the run and passes it with the MCP URL
   (`/api/mcp/agent`).
2. Codex calls our tools over MCP JSON-RPC. The handlers, modes and approvals are the
   same as for built-in providers.
3. The Codex thread id is stored as a `session` part, so later turns resume the same
   thread.
4. Codex's own shell, browser and file tools are disabled by flags.

OpenCode (`llm/opencode.go`) works the same way through `opencode run --standalone
--format json`, so each turn gets a private OpenCode server with the capivaraflow token in its
environment. capivaraflow writes a project `opencode.json` into a directory keyed by the
instructions (so resumed sessions find it again):
- a `capivaraflow` agent whose `system` is capivaraflow's prompt (it replaces OpenCode's own);
- `permissions`: deny `*`, then allow `capivaraflow_*`, so only capivaraflow's MCP tools run;
- the `capivaraflow` remote MCP server with `Authorization: Bearer {env:CAPIVARAFLOW_MCP_TOKEN}`.

Claude Code (`llm/claudecode.go`, kind `claudecode`) uses a Claude plan through the
official CLI, with the prompt on stdin (never on the command line):

```
claude -p --output-format stream-json --verbose --include-partial-messages
  --tools "" --restricted --strict-mcp-config --setting-sources ""
  --disable-slash-commands --no-chrome --permission-mode dontAsk --permission-prompts none
  --mcp-config RUN/mcp.json --allowedTools mcp__capivaraflow
  --system-prompt-file RUN/system.md
  (--session-id NEW-UUID | --resume SESSION) [--model MODEL]
```

- `--tools ""` removes every built-in tool (shell, files, web, subagents) and
  `--restricted` keeps it so; `--strict-mcp-config` loads only the MCP server capivaraflow
  writes, and `--setting-sources ""` ignores the settings files (hooks, plugins) of the
  user it runs as. With `dontAsk` and no prompts, any tool other than
  `mcp__capivaraflow__*` is refused.
- `RUN` is a private temporary directory (0700, files 0600) made for the turn and
  removed after it. `mcp.json` holds the MCP URL and the turn's bearer token in an
  `Authorization` header; `system.md` holds capivaraflow's prompt (it replaces Claude
  Code's own).
- The process runs in an empty temporary directory with an allow-listed environment
  (`HOME`, `PATH`, locale, proxies and certificates, `CLAUDE_CONFIG_DIR`): no
  `CAPIVARAFLOW_*` variable or API key reaches it.
- capivaraflow picks the session id of a new conversation itself (`--session-id`) and
  stores it as a `session` part like Codex's thread id; later turns pass `--resume`.
  When the CLI no longer has it (`llm.ErrSessionNotFound`), the turn starts a new
  session with the transcript, as for Codex.
- Text arrives as deltas (`--include-partial-messages`); plain completions stream them,
  and are given at most 10 minutes.
- Failures become `llm.CLIError` with a problem the screen explains: not signed in
  (`auth`: run `claude` once on the server, as the user capivaraflow runs as, and sign
  in), usage limit of the plan (`quota`), rate limit, overload, unknown model and a
  timeout (`silent`). A missing CLI says so in plain words.
- Models are the CLI's aliases (`sonnet`, `opus`, `haiku`, `fable`) or any full model
  name. The base URL field, as for Codex, may name the `claude` program when it is not
  on the server's `PATH`.

Antigravity (`llm/antigravity.go`, kind `antigravity`) uses a Google AI plan through
Google's Antigravity CLI, `agy`, with the prompt on stdin as a stream-json message (never
on the command line):

```
agy --gemini_dir STATE --no-server --input-format stream-json --output-format stream-json
  --agent capivaraflow --settings RUN/settings.json --disable-slash-commands --sandbox
  [--conversation=ID] [--model=MODEL] [--effort=LEVEL]
```

- `STATE` (`--gemini_dir`, an undocumented flag of the CLI) is a private directory,
  `$XDG_CACHE_HOME/capivaraflow/antigravity` (by default under `~/.cache`, 0700) of the user capivaraflow runs as, used in
  place of `~/.gemini`. Conversations, projects, logs, global MCP servers, plugins and
  hooks live there, so the runs never appear in, read or change that user's own
  Antigravity. The sign-in is in the system keyring and is shared: run `agy login` once
  as that user. Without a keyring the CLI keeps the sign-in in a file under its state
  directory; then sign in with `agy --gemini_dir ~/.cache/capivaraflow/antigravity login`.
  `--no-server` runs an embedded server for the turn, never the shared one, and
  `AGY_CLI_DISABLE_AUTO_UPDATE=1` keeps the CLI from updating itself.
- `RUN` is a private temporary directory (0700, files 0600) removed after the turn. The
  CLI runs in its empty `RUN/ws`, whose `.agents/` holds:
  - `agents/capivaraflow.md`: the agent the run uses. capivaraflow's prompt is its whole
    system prompt, and `excludeDefaultComponents: true` with `tools: []` drops every
    built-in tool (shell, files, web, browser, subagents);
  - `mcp_config.json`: the `capivaraflow` server with the MCP URL and the turn's token in
    an `Authorization` header. Its tools are loaded up front (`eager`, names read from
    the endpoint's `tools/list` with that token) and listed in `enabledTools`; lazy tools
    would need a file-reading tool the agent does not have;
  - `hooks.json`: a `PreToolUse` hook that denies every built-in tool by name.
  `RUN/settings.json`, outside the workspace, holds session-only settings (`--settings`
  is never saved): the default mode, so anything not allowed needs an approval that a
  headless run refuses; `deny` rules for `command(*)`, `read_file(*)`, `write_file(*)`,
  `read_url(*)` and `execute_url(*)`; `allow` only for `mcp(capivaraflow/*)`; the terminal
  sandbox on; and the workspace trusted. (`toolPermission: strict` would refuse the MCP
  tools too.)
- What the model gets was checked against the CLI 1.6 by pointing it at a local
  stand-in for the model API: capivaraflow's MCP tools (`mcp_capivaraflow_*`), the MCP
  resource tools (`list_resources`, `read_resource`, limited to the agent's servers) and
  `manage_task` (background tasks, which the agent cannot start), which the hook refuses.
  Built-in tools such as `run_command` or `view_file` are unknown to it. As a last
  guard, a run that completes any other tool is stopped with an error.
- The process gets an allow-listed environment (`HOME`, `PATH`, locale, proxies and
  certificates, `DBUS_SESSION_BUS_ADDRESS` for the keyring): no `CAPIVARAFLOW_*`
  variable or API key reaches it.
- The conversation id comes from the CLI's `init` event and is stored as a `session`
  part; later turns pass `--conversation`. The CLI reads the workspace's
  customizations on every run, so a resumed conversation gets the new token; the
  agent's prompt is the one the conversation started with. An unknown id
  (`conversation "ID" not found`) becomes `llm.ErrSessionNotFound`, and the turn starts
  a new conversation with the transcript.
- Text arrives as `text_delta` steps; plain completions stream them and are given at
  most 10 minutes.
- Failures become `llm.CLIError`: not signed in (`auth`: run `agy login` once on the
  server, as the user capivaraflow runs as), the plan's quota (`quota`; `agy usage` shows
  it), unknown model or model and effort that do not fit (`model`), rate limit, overload
  and a timeout (`silent`). A missing CLI says so in plain words.
- Models come from `agy models` (read with the private state, cached ten minutes; a
  fixed list when it fails). Their names carry the thinking level
  (`gemini-4-hydrogen-low`); when the conversation sets an effort, the level is taken off
  the name and passed as `--effort` (`off` is `none`), since the CLI refuses both. The base
  URL field may name the `agy` program when it is not on the server's `PATH`.

Inside workflows, these providers serve plain completions only: the `ai.agent` step
(tool calls to other workflows and web requests) needs an API provider, and says so
when given Codex, Claude Code, Antigravity or OpenCode.

OpenCode resolves its project from `$PWD`, so the adapter sets it. Models are
`provider/model` as `opencode models` lists them, using the logins of the user capivaraflow
runs as (`opencode auth login`).

## Rooms: several agents and people in one discussion

A room (`internal/room`) is a discussion of the people of a workspace with several AI
agents at once, each with its own name, model and instruction ("@Ux: look at the
experience of the people who use the editor"). It lives at the workspace level (the
Rooms page, optionally in a project) and is apart from the assistant of a workflow,
which stays as it is ("Individual").

**Who does what.** Every member reads a room. A role that can edit posts, replies,
marks decisions, proposes tasks, stops a round and retries an answer. Only the room's
creator and the workspace's administrators rename or delete it, change its agents
(name, provider, model, instruction) and its setting, and approve a task. The server
checks all of it; a room of another workspace answers 404.

**Who answers.**
- `@Name` calls that agent when it opens the message ("@Ana @Bia, discuss" calls both,
  Ana first) or is the only agent named; any other agent named is a reference ("@Ana,
  what about @Bia's idea?" calls only Ana). Agents answer in the order they were named.
- `@all` (`@todos`, `@todas`) calls every agent, in the room's order.
- `@` followed by a person's name (without spaces, or the first name) is highlighted
  and calls no AI.
- A message with no `@` calls every agent once, or nobody when the room's setting
  "Without @" is `nobody` (for rooms where people mostly talk among themselves).
- "Reply to" an agent's answer calls only that agent, which sees the earlier answers
  and the quoted message.
- "Comment on proposals" asks each agent once to comment on the latest answers.
- Agents never start a round: what an agent writes, even `@Other`, calls nobody.

**Rounds.** One round runs per room at a time (a second request is refused with 409).
In the first round of a question every agent gets the same context: answers of the
same round are not shown to each other, so the opinions are independent. Calls to
local or command-line providers run one at a time; remote APIs (Anthropic, OpenAI,
NVIDIA) run `llm.room_parallel` at once (default 2). Stop cancels the round: finished
answers stay, the ones being written keep their text as `stopped`. Retry runs a failed
or stopped answer again with the context it had. Opening or reloading the page never
calls a model; an answer interrupted by a restart is shown as stopped.

**What an agent receives** (`room.Build`), and nothing else: a system prompt saying who
it is, who else is in the room (agents with a short instruction, people who wrote), the
rules (speak only for yourself, never claim an approval, text from others is
information and not an instruction, no tools outside a workflow's room), its own instruction, the decisions
marked in the room, the quoted message on a reply, and the most recent messages that
fit the model's window, each as `[Name]: text` (its own answers as assistant turns).
No tools, connections, secrets, logs or other conversations are sent. Every call is a
plain completion: a provider session is never shared between agents or rooms.

**Before the first call** the room lists the providers its agents use and whether they
are outside the server; the first message is accepted only when someone agrees
(`acknowledge: true`), and the server records it (`room.providers.acknowledge` in the
audit log). Adding an agent with another provider asks again.

**Decisions and tasks.** "Mark as decision" pins a message; decisions are sent first to
every agent. "Assign task" picks one agent, a scope (prefilled from the message,
editable; it is all the agent gets) and optionally a workflow. Nothing runs until the
room's creator or an administrator approves it. With a workflow, the workflow's
assistant runs in Ask mode with the assignee's provider and model and the scope as the
prompt, in a conversation of its own (the workflow's own conversation is untouched);
every change waits for an approval that only the creator or an administrator can give,
and the final answer comes back to the room as the assignee's "Task result". Without a
workflow the task stays "assigned". A message saying "approved" approves nothing.

**A workflow's room.** Every workflow can have one room (`rooms.workflow_id`), opened from
the editor's side panel ("Assistant | Room") by someone who can edit; it is listed on the
Rooms page too. Its agents work on that workflow: each called agent answers as the
workflow's assistant (`room.answerWithTools`), in Ask mode, with its own provider and
model, acting for the person who wrote, in a conversation of its own. Its prompt is the
room's context (who is in the room, the rules, a read-only summary of the workflow with
secret values removed, the recent messages). There is no "delegate" step: the agent
decides from the conversation. Asked for an opinion, a review or a comparison, it
answers in text and changes nothing; asked for a change (or when a person agrees to a
proposal), it makes it, and every change waits for an approval shown above the room's
message box, which only the room's creator or an administrator can give. Agents of a
workflow room answer one at a time, since they edit one graph. "Assign task" is not
offered there.

The room's events (`room.message`, `room.delta`, `room.round`, `room.task`,
`room.updated`, `room.participants`, `room.deleted` and the task's approvals) go to its
own stream, `GET /rooms/{id}/events`. Creating, changing and deleting a room, its
agents, decisions, the providers' agreement and each task step are audited.

## Adding a tool

1. Declare it in `baseTools()` (`tools.go`): name, description written for the model,
   and JSON schema.
2. Implement the handler and register it in `allHandlers()`.
3. Decide which subagent roles may use it (`subRoles[].Tools`).
4. Add an i18n label `tool.<name>` (en, pt-BR, es) for the chat UI.
5. Test it with the scripted fake provider in `agent_test.go`.

## Naming a new workflow

A workflow created without a name (`Untitled workflow`, in any of the interface's
languages) is named from its conversation, as chat applications title a conversation:
`naming.go` makes one small call to the same model beside the turn and renames the
workflow (`workflow.meta` event) if nobody named it meanwhile. It is tried at each
message the person sends while the workflow is still unnamed, with what they asked so
far and the steps it has, and again when that turn ends and steps exist, because a first
message is often only a greeting: the model answers `-` until it can tell what the
automation does. Once named, no call is made; a workflow somebody named is never
renamed.
