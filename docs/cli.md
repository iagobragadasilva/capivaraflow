# Command line

The `capivaraflow` binary, on the PATH as `capi`, is both the server and the client that
controls servers. **Every command says what it acts on**:

- most commands act on **the server of the current context** (a saved login, below), through
  its REST API, from any machine;
- `capi self-update`, `capi local install` and `capi local ...` act on **this machine**, and never
  through a context.

`capi --help` shows the commands under these headings:

| Heading | Commands | Acts on |
|---|---|---|
| Servers and updates | `login`, `logout`, `use`, `status`, `update` (the current context's server), `self-update` (this machine's capi) | contexts; a server's REST API; this machine's capi file |
| Automations | `workflows`, `executions`, `assistant` | the current context's server, with its API key |
| Data and apps | `tables`, `apps`, `media` | the current context's server |
| Integrations | `connections`, `providers`, `modules` | the current context's server |
| Infrastructure | one group per kind: `pod`, `deployment`, `service`, `route`, `job`, `volume`, `secret`, `config`, `network`, `image`, `build`; `infra` (events, top, containers) | the current context's server |
| Account and workspace | `workspace` (members, keys, projects, folders, audit), `admin` (users, invites, backups, https, manifests) | the current context's server |
| Files and reference | `apply`, `diff`, `export`, `explain`, `api` | the current context's server |
| Advanced: this machine | `install` (make this machine a server), `server` (start, config, migrate, users, keygen, rotate-master-key, update, restore, service) | this machine: its config file and database |

Every group uses the same verbs: the group alone lists (also `list`, `ls`), and its
subcommands are `show` (also `get`), `create`, `edit`, `rename`, `delete` (also `rm`) and
the group's own actions. `-o table|json|yaml` chooses the output, `-f FILE` reads a file
(`-` for standard input) and `--yes` skips the question before a deletion or an update.

Only `capi local ...` and `capi local install` read the server's config file and take its flags
(`--config`, `--db-driver`, `--db-dsn`, and `--port`, `--address`... on `local run`);
every other command is a thin client of `/api/v1`, with the same permissions as the panel
(the API key acts as the user who created it).

Older forms keep working, hidden from the help, so services and scripts written for them
do not break; each prints once what replaced it (set `CAPIVARAFLOW_NO_NOTICE=1` to silence it):

| Older form | Now |
|---|---|
| `capi workflows`, `capi executions`, `capi assistant` | `capi workflow`, `capi workflow execution`, `capi workflow assistant` |
| `capi tables` | `capi data table` |
| `capi apps`, `capi media` | `capi app`, `capi app media` |
| `capi rooms` | `capi room` |
| `capi connections`, `capi providers`, `capi modules` | `capi settings connection`, `capi settings provider`, `capi settings module` |
| `capi pod`, `capi deployment`, … (every kind) | `capi infra pod`, `capi infra deployment`, … |
| `capi update` | `capi admin update` (`--install` is the older `--yes`) |
| `capi server …` (`server start`, `server update`, `server service install`) | `capi local …` (`local run`, `local recover`, `local install`) |
| `capi install` | `capi local install` |
| older still: `capi auth`, `capi serve`, `capi user`, `capi ctl`, and `capi update --install|--request` (the updater of this machine's binary, which `capivaraflow-update` units of 0.1.17 and before run) | the commands above |

## Contexts: which server a command acts on

Like `kubectl` with clusters, `capi` keeps one **context** per server you log in to: a name,
the server's address, an API key and the workspace in use. One of them is the **current
context**, and every command acts on it.

```bash
capi login https://capivaraflow.tech --name prod  # opens the browser; prod becomes current
capi login https://staging.example.com            # named "staging.example.com" (host[:port])
capi status                                       # every context, * on the current one
capi use prod                                     # switch
capi workflow --context staging.example.com       # one command elsewhere, without switching
capi logout staging.example.com                   # forget one (without a name: the current one)
```

`capi status` lists every context: `*` on the current one, its name, address, account, the
version its server runs and "update available" when that server reports a newer release
(only administrators are told). A server that does not answer shows "unreachable"; the
others are still listed. The last line is this capi's own version:

```
    NAME     SERVER                       ACCOUNT            VERSION  UPDATE
*   prod     https://capivaraflow.tech    ana@example.com    v0.1.28  v0.1.29 available
    local    http://127.0.0.1:7731        admin@example.com  v0.1.28
    staging  https://staging.example.com  -                  unreachable

capi v0.1.28 (this machine)
```

**The target is always visible.** Every command that changes something on a server first
prints one line on standard error, `→ NAME (address)`, before any question:

```
$ capi workflow delete "Daily report"
→ prod (https://capivaraflow.tech)
This deletes workflow "Daily report" for good. Type its name to go on:
```

Reading prints nothing extra, and with `-o json` or `-o yaml` nothing but the data is printed.

**Version warning.** A server tells signed-in callers its version (the
`X-Capivaraflow-Version` header on authenticated `/api/v1` answers; anonymous callers never
get it). When this capi is older than the server, a command prints, once:
`Warning: your capi is vX and the server is vY. Run: capi self-update` (never with
`-o json`/`yaml`). `capi version` prints this capi's version on the first line and, when there
is a context, its server's version on the second.

### Logging in

`capi login URL` signs in through the browser, like `gh auth login`: it prints a code and
opens the panel's "Sign in a terminal" page; check the code and press Authorize. The
terminal then gets its own API key ("Terminal: <machine>", revocable in Settings > API
keys) for the workspace chosen there. With no browser on that machine, open the printed
address on any device. The request lasts 10 minutes, and only the terminal that started it
can collect the key (it holds a secret the page never sees). The new context is named
`--name`, or after the server's host[:port] (logging in again to a saved server keeps its
name and replaces its key), and becomes the current one.

For scripts, pipe a key made in Settings > API keys:

```bash
echo "$KEY" | capi login https://capivaraflow.example.com --name ci --workspace Marketing
```

The contexts are saved in `~/.config/capivaraflow/ctl.yaml` (`0600`; `$CAPIVARAFLOW_CTL_CONFIG`
names another file, for scripts; it is never required):

```yaml
current: prod
contexts:
  - name: prod
    server: https://capivaraflow.tech
    token: lf_...
    workspace: 0b6c...
```

A file in the older single-server form (`server`, `token`, `workspace` at the top) is read as
one context named after its host, and written in the new form at the next change (`login`,
`logout`, `use`), keeping its key. In CI, `CAPIVARAFLOW_SERVER`, `CAPIVARAFLOW_TOKEN` and
optionally `CAPIVARAFLOW_WORKSPACE` still work and win over the file. `--insecure` skips
certificate checks for self-signed test servers, and `login` warns about plain `http://` to
a remote host. The client never follows a redirect to another host with the token.

### On the server itself: the context `local`

On the machine where a server runs, nothing is needed, like `kubectl` on a k3s node: the
server writes `data_dir/ctl.yaml` (`0600`, setting `ctl_file`), with its address and an API
key of its first administrator, and `capi` offers it as the context **`local`**, without any
login. It is used when there is no current context (root on the server, with no
`~/.config` file), and `capi use local` or `--context local` pick it like any other. It is
looked for in `$CAPIVARAFLOW_DATA_DIR`, `~/.capivaraflow/data`, `./data` (older releases) and
`/opt/capivaraflow/data` (there, run as
root or as the service's user: `sudo capi ...`). The key is listed in Settings > API keys
as "This server's ctl.yaml"; a revoked one is replaced at the next start, unless
`ctl_file: false`.

## Updates: `capi admin update` (a server) and `capi self-update` (this machine)

The client and the server are the same release, so they stay compatible; the CLI only
warns when it is older than the server.

**`capi admin update`, `capi admin update VERSION`, `capi admin update list [--all]`** act on the **server of the current
context** (or `--context NAME`), through the API. `update list` shows the releases the server
can install, newest first, marking the one it runs and the newer ones. `update` names the
target and asks first:

`capi admin update --auto` makes the server install new releases on its own, with the same backup and rollback, on a schedule of the server's clock:

| Form | Means |
|---|---|
| `capi admin update --auto 04:00` | every day at 04:00 |
| `capi admin update --auto 04:00 --days mon-fri` | weekdays at 04:00 (`--days` also takes `mon,wed,fri`, `sat`, `weekends`, and ranges such as `fri-mon`) |
| `capi admin update --auto "0 4 * * 1"` | a cron line of 5 fields: minute hour day month weekday (here every Monday at 04:00) |
| `capi admin update --auto show` | the schedule in plain words and the next run, for example `every Monday at 04:00 (next: Mon 21 Dec 04:00, server time)` |
| `capi admin update --auto off` | back to only telling you (the schedule is kept for next time) |

The panel has the same choice in Settings > Updates.

```
$ capi admin update
→ prod (https://capivaraflow.tech)
Server: v0.1.28 → v0.1.29. Back up, install and restart? [y/N] y
Backing up and asking for v0.1.29...
backup: capivaraflow-2026-12-17T10-00-00-update.tar.gz
Installing and restarting; waiting for v0.1.29 to answer...
The server runs v0.1.29.
This machine's capi is v0.1.28, older than the server now: capi self-update
```

`--yes` skips the question; without a terminal and without `--yes` it refuses. The server
backs up, installs the release (SHA-256 checked) and restarts, and the command waits until
the new version answers (`--timeout`, 5 minutes by default, plus however long the server
lets running work finish); if it does not come up, the
server puts the previous binary back and the command says so. Only newer published releases
are accepted. It needs an instance administrator's API key that is not read-only, and a
server installed as a service. Afterwards, when this machine's capi is older and this
machine is not a server, it suggests `capi self-update`.

Before it restarts, the server lets running executions and assistant answers finish (up
to `exec.drain_timeout`, 10 minutes; one waiting for a person's answer is not waited
for). The command prints what it waits for (`Note: the server is restarting; it lets 1
assistant answer finish first (until 22:25 at the latest)`) and waits as long. **`capi
update --now`** restarts at once and cuts them; on a server that is already restarting
(an update asked for in the panel) it only stops that wait (`POST /restart/now`). On the
server's machine the same is `sudo capi local restart --now`.

**`capi self-update`, `capi self-update VERSION`, `capi self-update list`** act on **only this
machine's capi file**, and talk to no server: they download the release from GitHub
releases, check its SHA-256 and that it runs, and replace the running executable (symlinks
resolved), keeping the old one as `.previous`. When the file is not writable by you, it
says so (`sudo capi self-update`, or reinstall with `deploy/install.sh`); it never asks for
more rights by itself.

On **a machine that runs a server** self-update refuses with "This machine is a server: use
capi admin update (backs up and restarts safely)." The machine counts as a server when the running
binary is the service's (`/opt/capivaraflow/bin/capi`), a `capivaraflow.service`
unit is installed (`/etc/systemd/system`, `/lib/systemd/system`, `/usr/lib/systemd/system`),
or a server's database (`capivaraflow.db`) is in `/opt/capivaraflow/data`, in
`$CAPIVARAFLOW_DATA_DIR` or in the `data` folder beside the binary's `bin` folder.

## This machine: `capi local install` and `capi local`

`sudo capi local install` turns this machine into a server: the same as
`capi local install` (a systemd service under `/opt/capivaraflow`). `capi local
...` (start, config, migrate, users, keygen, restore, update, service) acts on this machine,
for the service and for emergencies: `sudo capi local restart [--now]` restarts it
(`--now`: without waiting for running work, also when a restart is already waiting);
`capi local recover` is the recovery path, installing a
release over this machine's binary while the server is down (`sudo capi local recover
--install v0.1.29`).

## Commands

Workflows are found by name (any project, case-insensitive) or id; when two share a
name, the command lists their ids. Every command has `--help` with examples.

### Servers and updates

| Command | Does | REST |
|---|---|---|
| `login URL` | sign in through the browser and save a context (`--name`, `--workspace`, `--with-token`, `--insecure`); it becomes the current one | `POST /cli-auth`, `GET /auth/me` |
| `logout [NAME]` | forget a context (default: the current one); the key itself is revoked in the panel | none |
| `use NAME` | switch the current context (`local`: this machine's server) | none |
| `status` | every context: current, name, address, account, server version, update available; unreachable ones too; then this capi's version; `-o json\|yaml` | `GET /auth/me`, `GET /update` (administrators) |
| `update [VERSION]` | update the current context's server to the latest or a newer release, after a question naming the target (`--yes`, `--timeout`) | `GET /update`, `GET /update/releases`, `POST /update` |
| `update list` | the releases that server can install, newest first (installed and newer marked): the newer ones, the installed one and the 3 before it; `--all` lists every one; `-o json\|yaml` always lists every one | `GET /update/releases` |
| `self-update [VERSION]`, `self-update list [--all]` | replace only this machine's capi with a release from GitHub (SHA-256 checked, `.previous` kept); refused on a server machine | none (GitHub releases) |
| `version` | this capi's version, and the current context's server's | `GET /auth/me` |
| `--context NAME` | global flag: one command against another context, without switching | |

### Automations

| Command | Does | REST |
|---|---|---|
| `workflows` | list (`--project`) | `GET /workflows` |
| `workflows show NAME` | steps, versions and state; `-o json\|yaml` | `GET /workflows/{id}` |
| `workflows run NAME` | runs the draft, prints each step as it finishes and the last result; exits 1 when it fails. `--data '{...}'`, `--data-file`, `--no-wait`, `--timeout`; `--check` changes nothing and prints what the run would change (the plan) | `POST /workflows/{id}/run` |
| `workflows export NAME` | the workflow as a YAML file (`-o file`) | `GET /workflows/{id}/export` |
| `workflows create NAME` | an empty workflow; `--project`, `--folder`, `--description` | `POST /workflows` |
| `workflows edit NAME`, `workflows rename NAME NEW` | name, description, `--error-workflow NAME` (`""` clears) | `PATCH /workflows/{id}` |
| `workflows move NAME` | `--project`, `--folder` (id, name or path `A/B`), `--root` | `PATCH /workflows/{id}` |
| `workflows publish NAME` | a new version, and turn the triggers on (`--no-activate`); `-m` | `POST /workflows/{id}/publish` |
| `workflows plan NAME` | what publishing would create, update or delete in the infrastructure its steps declare, changing nothing | `POST /workflows/{id}/infra/plan` |
| `workflows activate\|deactivate NAME` | triggers on or off | `POST /workflows/{id}/activate` |
| `workflows versions NAME`, `workflows restore NAME VERSION` | published versions; put one back as the draft | `GET /versions`, `POST /versions/{v}/restore` |
| `workflows resources NAME` | the tables and infrastructure its steps name, the apps that call it and what its assistant created; MISSING when a step names something that does not exist (`-o json`) | `GET /workflows/{id}/resources` |
| `workflows delete NAME` | asks to type the name, or `--yes`; a workflow that owns infrastructure also asks keep or delete (`--resources keep\|delete`; volumes and secrets are always kept) | `DELETE /workflows/{id}?resources=` |
| `executions`, `executions stop ID` | list (`--workflow`, `--failed`, `--limit`); stop a running one | `GET /executions`, `POST /executions/{id}/stop` |
| `executions show ID` | what each step did | `GET /executions/{id}` |
| `executions logs ID` | each step; `--step NAME` for its full input and output, `-f` to follow | `GET /executions/{id}` |
| `executions waits` | paused runs: approvals, waits for a call or a date (`--execution`) | `GET /waits` |
| `executions waits approve\|reject ID`, `executions waits resume ID` | answer an approval (`-m` written answer); resume a wait (`--data KEY=VALUE`) or end a timed one now | `POST /waits/{id}` |
| `assistant WORKFLOW` | the conversation (`--last`); every `assistant` command takes `-` instead of a workflow for your workspace assistant conversation (the one the panel opens from any other screen; `/assistant/conversation…`) | `GET /workflows/{id}/conversation` |
| `assistant ask WORKFLOW TEXT` | send and print the answer as it comes, with any request it waits on; `--mode plan\|ask\|auto`, `--provider`, `--model`, `--effort off\|low\|medium\|high\|max`, `--no-wait`, `--timeout`, `--replace-last` (in the place of your last message) | `POST /conversation/messages` |
| `assistant stop\|clear WORKFLOW` | stop the answer; forget the conversation | `POST /conversation/stop\|clear` |
| `assistant compact WORKFLOW` | summarise the older messages for the model now; `--focus` what to keep in detail, `--provider`, `--model` | `POST /conversation/compact` |
| `assistant interactions WORKFLOW` | what the assistant waits for (approval, risky run, questions, a connection) | `GET /workflows/{id}/conversation` (`pending`) |
| `rooms` | list (`--project`, `--workflow` for a workflow's own room) with agents and whether one is answering | `GET /rooms` |
| `rooms show ROOM` | agents, decisions, tasks and the providers that receive the content | `GET /rooms/{id}` |
| `rooms create NAME` | a room; `--agent Name=PROVIDER[:model]` (repeat), `--project`, `--without-at everyone\|nobody`; `--workflow NAME` opens that workflow's room, whose agents work on it when asked | `POST /rooms` |
| `rooms say ROOM TEXT` | post and print the answers as they come; `--reply-to ID`, `--accept-providers` (agree to send the room's content to its providers), `--no-wait`, `--timeout` | `POST /rooms/{id}/messages` |
| `rooms log ROOM` | the messages (`--last N`) | `GET /rooms/{id}/messages` |
| `assistant interactions approve\|reject\|answer ID` | answer it; `-m`, `--answer ID=VALUE` (repeat for several choices), `--connection NAME` | `POST /interactions/{id}` |

### Data and apps

| Command | Does | REST |
|---|---|---|
| `tables`, `tables show NAME` | list with each table's project and folder (`--project NAME`, `--project none` for those in no project); columns of one | `GET /tables[?project=]`, `GET /tables/{t}` |
| `tables create NAME` | `--column NAME[:TYPE]` (repeat), `--project`, `--folder` (name or path); no project by default | `POST /tables` |
| `tables move NAME` | `--project`, `--folder`, `--root`, `--no-project`; the name, columns and rows stay, so steps and apps keep finding it | `PATCH /tables/{t}` (`projectId`, `folderId`) |
| `tables alter NAME` | `--add NAME[:TYPE]`, `--rename OLD=NEW`, `--drop COL` | `PATCH /tables/{t}` |
| `tables delete NAME` | drop the table and its rows | `DELETE /tables/{t}` |
| `tables rows TABLE` | `--where JSON`, `--sort col,-col`, `--limit`, `--offset` | `GET /tables/{t}/rows` |
| `tables rows insert TABLE` | `--set COL=VALUE` (JSON values), or an object or list with `--data`/`-f FILE` (`-` stdin) | `POST /tables/{t}/rows` |
| `tables rows update TABLE ID`, `tables rows delete TABLE ID...` | change columns of a row; delete rows | `PATCH`/`DELETE /tables/{t}/rows/{id}` |
| `tables import TABLE FILE.csv` | add CSV rows (header names the columns; missing ones added as text); `--create`; `-` stdin | `POST /tables/{t}/import` |
| `tables export TABLE` | every row as CSV; `-o FILE` | `GET /tables/{t}/export.csv` |
| `apps`, `apps show SLUG`, `apps access SLUG internal\|restricted\|public`, `apps delete SLUG` | low-code apps: list with each app's project (`--project NAME`, `--project none`); the `app:` file; who can open it; delete | `GET /apps[?project=]`, `GET`/`PUT`/`DELETE /apps/{id}` |
| `apps move SLUG` | `--project NAME` or `--no-project`; the slug, address and links stay | `POST /apps/{id}/move` (`projectId`) |
| `apps links APP`, `apps links create APP --for NAME`, `apps links delete APP ID` | personal links to a restricted app: list; make one (printed once); take one back | `GET`/`POST /apps/{id}/links`, `DELETE /apps/{id}/links/{link}` |
| `media`, `media upload FILE`, `media delete ID` | the pictures the workspace's apps use | `GET`/`POST /media`, `DELETE /media/{id}` |

### Integrations

| Command | Does | REST |
|---|---|---|
| `connections`, `connections types [TYPE]` | list; connection types and their fields (`*` secret, `!` required) | `GET /credentials`, `GET /credential-types` |
| `connections show NAME` | type and non-secret fields; secrets show only as set | `GET /credentials/{id}` |
| `connections create TYPE`, `connections edit NAME` | `--name`, `--set F=V`, `--from-file FILE` (`-` stdin), `--stdin-field F`, `--ask F`; required fields left out are asked on a terminal (secrets without echo) | `POST`/`PATCH /credentials` |
| `connections delete NAME` | delete | `DELETE /credentials/{id}` |
| `connections connect NAME`, `connections disconnect NAME` | for connections that sign in to an account: prints the callback address and the address to open in a browser, then waits (`--wait 10m`, `0` only prints); `disconnect` forgets the account | `POST /credentials/{id}/oauth/start`, `DELETE /credentials/{id}/oauth` |
| `providers`, `providers kinds` | AI providers; the kinds and what each needs | `GET /providers`, `GET /provider-kinds` |
| `providers create KIND`, `providers edit NAME` | `--name`, `--base-url`, `--model`, `--api-key-file FILE` (`-` stdin) or `--ask-key`; a required key is asked for | `POST`/`PATCH /providers` |
| `providers models NAME`, `providers delete NAME` | the models it offers; remove | `GET /providers/{id}/models`, `DELETE` |
| `modules` | node modules: the included ones and those installed | `GET /modules` |

### Account and workspace

| Command | Does | REST |
|---|---|---|
| `workspace`, `workspace create NAME` | yours (`*` in use); create one | `GET`/`POST /workspaces` |
| `workspace quota [--cpus N] [--memory MB] [--replicas N] [--clear]` | the workspace's quota and what is in use; instance administrators set it, in any workspace, with a key that is not read-only (0 removes a cap) | `GET`/`PUT /workspaces/{ws}/quota` |
| `workspace members`, `workspace members add EMAIL --role R`, `workspace members set-role MEMBER ROLE`, `workspace members delete MEMBER` | members and roles (admin, editor, viewer) | `/members` |
| `workspace keys` | your API keys (start, scopes, last use) | `GET /api-keys` |
| `workspace projects`, `workspace projects show NAME` | list with how many workflows, tables, apps and infrastructure resources each holds; a project's folders and workflows | `GET /projects`, `GET /projects/{id}` (`counts`) |
| `workspace projects create NAME`, `workspace projects edit\|rename`, `workspace projects delete NAME` | `--description`; a workspace keeps at least one project; one that holds workflows, tables, apps or infrastructure is not deleted (move them first) | `POST`/`PATCH`/`DELETE /projects` |
| `workspace folders` (`--project`) | folders by path, with workflow counts | `GET /projects/{id}` |
| `workspace folders create NAME`, `workspace folders rename FOLDER NEW`, `workspace folders move FOLDER`, `workspace folders delete FOLDER` | `--parent`, `--root`; only empty folders (no subfolders, workflows or tables) are deleted | `POST`/`PATCH`/`DELETE /projects/{id}/folders` |
| `workspace audit` | activity log; `--project`, `--workflow`, `--action PREFIX`, `--actor`, `--limit`, `-o csv` | `GET /audit` |
| `admin users` | the server's accounts, with who is an administrator, who is disabled and the last sign-in (instance administrators) | `GET /users` |
| `admin users show EMAIL`, `admin users edit EMAIL [--name N] [--email E]` | an account and its workspaces; change its name or e-mail | `GET`/`PATCH /users/{id}` |
| `admin users disable\|enable EMAIL`, `admin users signout EMAIL` | switch an account off (no sign-in; its sessions and API keys stop; nothing is deleted) and back on; end every session and revoke its API keys | `PATCH /users/{id}`, `POST /users/{id}/signout` |
| `admin invites`, `admin invites delete ID` | invites to create an account: list, cancel | `GET`/`DELETE /invites` |
| `admin backups`, `admin backups create\|download NAME\|delete NAME`, `admin backups settings [--schedule CRON\|--off] [--keep N] [--keep-days D]` | the server's backups (administrators), when they are made and how long they are kept; `create` waits until it is done (`--no-wait`). Restoring runs on the server with capivaraflow stopped: `capi local restore FILE` | `/backups` |
| `admin https`, `admin https set --provider duckdns\|desec --domain NAME [--ip A] [--token-file F]`, `admin https renew`, `admin https off` | HTTPS on a private network (administrators): a name at a DNS service pointed at the server, with a certificate proved through DNS. The token is asked without echo or read from a file, never passed as an argument | `/https` |
| `admin manifests` | the server's manifests folder and what each file did (administrators); files there are applied like `apply --publish` when they change | `GET /manifests` |

### Files

| Command | Does |
|---|---|
| `apply -f FILE` | create or update workflows, apps (`app:`), tables (`table:`) and infrastructure (documents with `kind:`) from YAML; `--dry-run`, `--publish`, `--strict` (warnings are errors); several `-f`, or `-f -` |
| `diff -f FILE` | what `apply` would change in the infrastructure, field by field, changing nothing |
| `export WORKFLOW`, `export --app SLUG`, `export --kind table\|KIND [NAME]`, `export --kind infra` | the workflow, app, table or infrastructure resources as a YAML file (`-o file`); secrets without values |
| `explain workflow\|app\|table\|infrastructure\|types\|TYPE` | the file format, the step types, one type's settings with an example |
| `api [FILTER]` | the REST API reference: every route, who may call it and what it does (`--json`) |

Secrets: the client never prints a secret value back (connections, provider keys). Give
them in a file, on standard input or at the prompt; `--set` with a secret field works
but warns that flags can stay in the shell history and the process list.

### What only a person signed in to the panel can do

Some actions are refused to every API key on purpose (`signedIn` in
`internal/api/api.go`), so a leaked key cannot widen its own access. The client, which only
uses API keys, therefore has no command for them:

| Action | Where instead |
|---|---|
| create or revoke an API key (`POST /api-keys`, `DELETE /api-keys/{id}`) | panel: Settings > API keys |
| install or remove a node module (`POST /modules`, `DELETE /modules/{m}`) | panel: Settings > Modules |
| create an account (`POST /users`) or an invite (`POST /invites`) | panel, or `capi local user create` / `capi local user invite` on the server |
| change your own name or password, or see the tour again (`PATCH /auth/me`, `welcomed`) | panel, or `capi local user` on the server |
| install an update (`POST /update`) | panel, `capi admin update` from anywhere (an administrator's key that is not read-only), or `capi local recover` on the server |

Invites follow the same rule: making one needs a person (Settings in the panel, or
`capi local user invite --for NAME --days 7` on the server, which prints the link's path);
`capi admin invite` lists them and `capi admin invite delete ID` cancels one.

`GET /api/v1/routes` lists the routes of every workspace, capivaraflow's own (the
system workspace, which holds the panel's route) included; instance administrators only.

## Parity: panel action, REST endpoint, command

Every action of the panel, by the endpoint it calls (`internal/ui/web/src`), and the
command that does the same. Infrastructure is in the table under
[Infrastructure from the terminal](#infrastructure-from-the-terminal): every kind has the
same verbs over `/infra/{kind}`.

| Panel action | REST | Command |
|---|---|---|
| sign in, sign out, first setup | `POST /auth/login`, `/auth/logout`, `/setup` | `capi login`/`logout` (API key); `capi local user` |
| profile, password | `GET`/`PATCH /auth/me` | `capi status`; change: panel only (see above) |
| API keys | `GET`/`POST /api-keys`, `DELETE /api-keys/{id}` | `ctl keys`; create/revoke: panel only |
| users | `GET`/`POST /users`, `GET`/`PATCH /users/{id}`, `POST /users/{id}/password`, `/signout` | `ctl users` (list, show, edit, disable, enable, signout); create, new password and the administrator role: panel, or `capi local user` on the server |
| restart now (a restart waiting for running work) | `POST /restart/now`, `GET /health` | `capi admin update --now`, `sudo capi local restart --now` on the server |
| updates | `GET`/`POST /update`, `GET /update/releases` | `capi admin update [VERSION]`, `capi admin update list`, `capi admin update --auto HH:MM [--days mon-fri]|"CRON"|off|show` (the current context's server; `GET`/`PUT /update/auto`), `capi self-update` (this machine's capi), `capi local recover` (recovery on the server's machine) |
| modules | `GET`/`POST /modules`, `DELETE /modules/{m}` | `ctl modules`; install/remove: panel only |
| workspaces | `GET`/`POST /workspaces` | `ctl workspaces [create]` |
| members | `GET`/`POST /members`, `PATCH`/`DELETE /members/{u}` | `ctl members [add\|set-role\|rm]` |
| AI providers | `GET`/`POST /providers`, `PATCH`/`DELETE /providers/{id}`, `GET /provider-kinds`, `/providers/{id}/models` | `ctl providers [kinds\|create\|edit\|models\|rm]` |
| connections | `GET`/`POST /credentials`, `GET`/`PATCH`/`DELETE /credentials/{id}`, `GET /credential-types` | `ctl connections [types\|get\|create\|edit\|rm]` |
| projects | `GET`/`POST /projects`, `GET`/`PATCH`/`DELETE /projects/{id}` | `ctl projects [get\|create\|edit\|rename\|rm]` |
| folders | `POST /projects/{id}/folders`, `PATCH`/`DELETE /folders/{f}` | `ctl folders [create\|rename\|move\|rm]` |
| workflows: list, create, duplicate | `GET`/`POST /workflows` | `ctl workflows [create]`; duplicate: `ctl export` + edit + `ctl apply` |
| workflow: rename, move | `PATCH /workflows/{id}` | `ctl workflows edit\|rename\|move` |
| workflow settings: description, error workflow | `PATCH /workflows/{id}` (`errorWorkflowId`) | `ctl workflows edit --error-workflow`, `ctl apply` (`settings:`) |
| approval page, resume address (public) | `GET`/`POST /approvals/{execution}/{token}`, `/webhook-resume/{execution}/{token}` | `ctl waits [approve\|reject\|resume]` |
| workflow: delete | `DELETE /workflows/{id}` | `ctl workflows rm`, `ctl delete workflow` |
| editor: save the canvas, patch | `PUT /graph`, `POST /patch` | `ctl apply -f` (the YAML file) |
| editor: publish, activate | `POST /publish`, `/activate` | `ctl workflows publish\|activate\|deactivate` |
| editor: versions, restore | `GET /versions`, `POST /versions/{v}/restore` | `ctl workflows versions\|restore` |
| editor: Resources | `GET /resources` | `ctl workflows resources` |
| editor: run | `POST /workflows/{id}/run` | `ctl run` |
| editor: executions, stop | `GET /executions[/{id}]`, `POST /executions/{id}/stop` | `ctl executions [stop]`, `ctl show execution`, `ctl logs` |
| editor: assistant | `GET /conversation`, `POST /conversation/messages\|stop\|clear` | `ctl assistant [ask\|stop\|clear]` |
| editor: approve, answer the assistant | `POST /interactions/{id}` | `ctl interactions [approve\|reject\|answer]` |
| rooms: list, create, open, post | `GET`/`POST /rooms`, `GET /rooms/{id}`, `GET`/`POST /rooms/{id}/messages` | `ctl rooms [show\|create\|say\|log]` |
| rooms: agents, settings, delete, comment, stop, retry, decisions, tasks | `PATCH`/`DELETE /rooms/{id}`, `POST`/`PATCH`/`DELETE /rooms/{id}/participants[/{p}]`, `POST /rooms/{id}/comment\|stop`, `POST /messages/{m}/retry\|decision`, `GET`/`POST /rooms/{id}/tasks`, `POST /tasks/{t}/approve` | REST (`capi api`); panel |
| data tables | `GET`/`POST /tables`, `GET`/`PATCH`/`DELETE /tables/{t}` | `ctl tables [get\|create\|move\|alter\|rm]`, `ctl apply` (`table:`), `ctl export --kind table` |
| table rows | `GET`/`POST /tables/{t}/rows`, `PATCH`/`DELETE /rows/{id}` | `ctl tables rows [ls\|insert\|update\|rm]` |
| CSV import, export | `POST /tables/{t}/import`, `GET /export.csv` | `ctl tables import\|export` |
| apps: list, open the editor, save | `GET`/`POST /apps`, `GET`/`PUT /apps/{id}` | `ctl apps [get]`, `ctl apply` (`app:`) |
| apps: delete | `DELETE /apps/{id}` | `ctl apps rm` |
| apps and infrastructure: "Move to…" (another project) | `POST /apps/{id}/move`, `PATCH /infra/{kind}/{name}` (`project`) | `apps move`, `capi infra <kind> edit NAME --project NAME`, `project:` in a file |
| the project selector (what the panel shows) | `?projectId=ID` on `GET /workflows`; `?project=ID\|NAME\|none` on `GET /tables`, `/apps`, `/infra/{kind}` | `--project` on the matching list command |
| apps: personal links (restricted access) | `GET`/`POST /apps/{id}/links`, `DELETE /apps/{id}/links/{link}` | `ctl apps links [create\|rm]` |
| apps: pictures (media library) | `GET`/`POST /media`, `DELETE /media/{id}` | `ctl media [upload\|rm]` |
| apps: change rows in an editable table | `POST /apps/{id}/blocks/{b}/rows`, `PATCH`/`DELETE …/rows/{row}` | `ctl tables rows insert\|update\|rm` (the table itself) |
| activity log, CSV | `GET /audit[?format=csv]` | `ctl audit [-o csv]` |
| live editor events | `GET /workflows/{id}/events` (SSE) | `ctl logs -f`, `ctl assistant ask` (polling) |

## App and table files

A file that starts with `app:` describes an app; applying it replaces the app with
the same slug. One that starts with `table:` creates the table or adds the columns it
lacks, never removing anything; its optional `project:` (by name) and `folder:` (a path
in that project) place a new table and move an existing one there, while a file without
them leaves the table where it is. An `app:` file's `project:` works the same way for
the app. `capi export --kind table NAME` writes one back. `capi explain app` and `explain table` print
the formats and every block (`internal/manifest/resources.go`).

## Infrastructure files

Infrastructure is described in documents that start with `kind:` (pod, deployment,
service, route, domain, job, volume, secret, config, network, image, build): flat objects with
`kind`, `name`, optional `project` and `labels`, then the kind's fields. The full model,
a complete example and the merge rules are in [infrastructure.md](infrastructure.md);
`capi explain infrastructure` prints every kind's fields and actions. `capi apply -f`
sends them to `POST /infra/apply` (through `internal/infra.Manager`, the same path the
page, MCP and the assistant take): each resource is created or has the file's fields
merged in, fields the file leaves out keep their value, and applying the same file again
changes nothing. `capi diff -f` shows what would change. `project:` (a project's name)
puts a new resource in that project and moves an existing one there; a file without it
leaves an existing one where it is. A route with a host takes `tls: auto | manual | off`
(default `auto`); `capi infra route show NAME` shows its certificate state (`status.details.tls`).

### Health checks, stopping and logs

Pods and deployments take health checks; pods, deployments and jobs take stop and log
settings (all optional; empty means the defaults):

```yaml
kind: deployment
name: api
image: ghcr.io/me/api:2
ports: [8080]
health:
  startup:                        # the other checks wait until it passes once;
    command: [cat, /tmp/started]  # after failureThreshold failures the pod restarts
    periodSec: 2
    failureThreshold: 30
  readiness:      # failing pods get no traffic
    path: /ready  # http (path, port) | tcp (port) | exec (command)
    port: 8080
  liveness:                   # a failing pod is restarted
    type: tcp
    port: 8080
    initialDelaySec: 10  # defaults: 0, period 5, timeout 3, failures 3
stopSignal: SIGQUIT      # default: the image's STOPSIGNAL, else SIGTERM
stopTimeoutSec: 30       # grace period before the kill (default 10)
logMaxSizeMb: 20         # log rotation (default 10 MB x 3 files)
logMaxFiles: 5
progressDeadlineSec: 600  # an update fails when no new pod gets ready for this long
autoRollback: false       # default true: a failed update goes back to the last
                              # revision that completed
```

Without a readiness check the first port must accept connections. For a job, the stop
signal and grace period apply when a run hits `timeoutSec` or is stopped.

### Job retries, overlapping runs and history

```yaml
kind: job
name: nightly-report
image: ghcr.io/me/report:1
schedule: "0 3 * * *"
timeoutSec: 900
retries: 3          # a failed run is tried again up to 3 times (default 0)
concurrency: queue  # a scheduled run while one runs: skip (default) | queue | replace
historyLimit: 100   # runs kept (default 50)
```

- `retries`: a run that fails (non-zero exit, time limit, image or start error) is
  tried again after 10s, 20s, 40s… (doubling, at most 5 minutes). A run stopped by hand
  is not. Each attempt is its own run (`capi infra job runs NAME`, the Runs window). Stopping a
  run that waits for its next attempt cancels the retry.
- `concurrency` applies to scheduled runs only: `skip` drops the new run, `queue`
  starts it when the current one ends (at most one waits), `replace` stops the runs in
  progress and starts the new one. Runs by hand or from a workflow always start.

### Secrets and configs

Secrets and configs are resources of their own (`kind: secret`, `kind: config`, each
with `data: {KEY: value}`), given to pods, deployments and jobs as variables or files:

```yaml
kind: deployment
name: api
image: ghcr.io/me/api:1
env:
  MODE: production                          # a plain value
  DB_PASSWORD: {secret: db, key: password}  # a key of the secret "db"
  LOG_LEVEL: {config: api, key: level}      # a key of the config "api"
files:
  - path: /etc/api/config.yaml                # text kept in the definition
    content: |
      level: info
    mode: "0644"       # optional, octal; default 0644
  - path: db-password  # a bare name: /run/secrets/db-password
    secret: db
    key: password                             # default mode 0400
```

- The values are read when a container starts; the definition, `export`, the API and
  the audit log hold only names. A secret's values are write-only: `show` and `export`
  list its keys, never its values.
- Changing a secret or config, or the env and files, replaces a deployment's pods one by
  one (jobs use the new value on their next run).
- Only owners and admins (who manage secrets) can make a workload read a secret it did
  not read; editors can change one that keeps its references. A secret, config, volume or
  network in use cannot be deleted. The secret or config must exist first.
- At most 64 files and 1 MB of text together; use a volume for more.

### Private images

An image from a private registry needs only a *Container registry* connection
(`dockerRegistry`: server, username, password or token) in the workspace. Pods,
deployments, jobs and builds then pull from that registry with its login by themselves.
The connection's server is matched to the image's registry host: an empty server,
`docker.io`, `index.docker.io` and `registry-1.docker.io` all mean the default public
registry, a port is part of the host (`localhost:5000`), and a scheme or path is ignored.
`registry: NAME` picks the connection when two are for the same registry; it must be a
connection for the image's registry, since a login is never sent to another one.

## Infrastructure from the terminal

Every kind has its own group with the same verbs, made from the catalog
(`internal/ctl/resources.go`); `capi infra <kind> --help` lists a kind's fields and actions.
See [infrastructure.md](infrastructure.md) for the full picture.

| Command | Does |
|---|---|
| `capi infra <kind> list` | the kind's resources with their state and summary; `--project NAME\|none`, `-o yaml\|json` |
| `capi infra <kind> show NAME` | its state, reason and details, then its file; `-o yaml` is the file alone |
| `capi infra <kind> create NAME` | from flags (one per field: `--image`, `--replicas`, `--memory-mb`…), `--set PATH=VALUE`, `--label K=V`, `--project`, or `-f FILE`; `--dry-run` |
| `capi infra <kind> edit NAME` | change only the fields given (the others keep their value); with none, opens `$EDITOR`; `--dry-run` shows the changes |
| `capi infra <kind> delete NAME` | delete it (refused while in use); `-y`, `--dry-run` |
| `capi infra pod\|deployment logs NAME` | every pod's output, marked with its name; `-f`, `--tail`, `--pod` |
| `capi infra pod\|deployment exec NAME -- CMD...` | run a command in a pod and exit with its code; `-it`, `-e`, `-u`, `-w`, `--pod` |
| `capi infra pod\|deployment shell NAME` | a terminal in a pod (audited, closed after 30 minutes idle) |
| `capi infra pod\|deployment cp SRC DST` | copy files in or out of a pod (`NAME:PATH`) |
| `capi infra pod\|deployment\|service port-forward NAME [LOCAL:]PORT` | a local port that reaches it through the server |
| `capi infra pod\|deployment\|service request NAME` | an HTTP request from inside (`--path`, `--method`, `--body`, `--port`) |
| `capi infra pod\|deployment restart\|stop\|start NAME` | replace its pods; stop and start set `stopped` |
| `capi infra pod\|deployment pause\|resume NAME` | freeze its pods where they are, and let them go on (`--pod`) |
| `capi infra pod\|deployment signal NAME --signal HUP` | send a signal to its program (`--pod`) |
| `capi infra deployment revisions\|rollback NAME` | its versions; go back to one (`--revision N`, default the one before) |
| `capi infra route check NAME` | a request through the route as a visitor would (`--path`); for a tcp route, a connection to its service |
| `capi infra route create db --protocol tcp --listen-port 30432 --set to.service=postgres --set to.port=5432` | a port of the server that leads to a service (within `routes.tcp_ports`) |
| `capi infra route logs NAME` | the requests that came in through it, newest first (`--since 1h`, `--status 5xx`, `--path /api`, `--limit`) |
| `capi infra route usage` | requests, errors, bytes and time of each route (`--since`, default 24h) |
| `capi KIND attach NAME --workflow WF`, `capi KIND detach NAME` | hand a resource to a workflow (a step in its draft) or take it back; pod, deployment, service, route, job, volume, secret, config, network |
| `capi infra orphans` | what workflows let go (kept with no owner) |
| `capi infra domain create\|list\|delete NAME` | claim a domain for the workspace; its routes; give it up when no route uses it |
| `capi infra job run\|runs\|stop\|logs NAME` | start a run; its runs; stop runs (`--run`); a run's output |
| `capi infra volume files\|read\|write\|remove NAME` | list a folder, show, write or remove a file (`--path`) |
| `capi infra volume cp SRC DST` | copy files into a volume or out of it (`VOLUME:PATH`); up to `containers.volume_upload_max_mb` |
| `capi infra image tag NAME --as NEW`, `capi infra image prune` | another name for an image; remove images nothing uses (`--all`) |
| `capi infra image build -t NAME [FOLDER]` | build `local/NAME` from a folder of this machine (`Dockerfile`, `-f`, `--recipe`, `--build-arg`, `--no-cache`); up to `containers.build_context_max_mb` |
| `capi infra build run\|stop\|logs NAME` | build a `build` resource now, stop it, its last output |
| `capi infra <kind> events NAME`, `capi infra events` | what happened to one resource; the workspace's events (`-w` keeps watching) |
| `capi infra`, `capi infra status` | the overview: each kind counted by state, the containers, and what does not work and why (`GET /infra/summary`; `-o json`) |
| `capi infra top` | CPU and memory of each running container (`GET /infra/usage`) |
| `capi infra containers` | every container, workflow steps' included; `logs`, `exec`, `stop`, `start`, `delete`, `top` |

## Workflow files

`internal/manifest` converts between a workflow and a short YAML file. The format is
explained in full by `capi explain workflow` (the text is `manifest.Reference`).

```yaml
workflow: Daily dollar rate
project: General
settings:
  error_workflow: Alert on failures   # optional; by name or id
steps:
  - name: Every morning
    type: trigger.schedule
    with: { cron: "0 8 * * 1-5" }
  - name: Get the rate
    type: http.request
    with: { url: https://api.example.com/usd }
  - name: Big change?
    type: core.if
    with: { condition: "{{ $json.change > 1 }}" }
    next:
      true: Tell the team
      false: end
  - name: Tell the team
    type: telegram.sendMessage
    connection: Team Telegram
    with: { text: "Dollar: {{ $json.bid }}" }
```

Rules:
- Steps run in the order written: a step without `next:` passes its result to the step
  below. `next:` is only for branches (one entry per output), jumps, fan-out (a list)
  and `next: end`. A step with several inputs takes `{ step: Merge, input: input2 }`.
- Positions are laid out automatically; on update, steps keep their position, id and
  test data by name, and unchanged links keep their ids, so applying the same file again
  changes nothing (no new revision).
- Connections are referred to by name. A secret setting (a webhook's `secret`, for
  example) is exported as `••••••••` when it is set, never as its value. On apply, that
  mark (or the setting left out) keeps the saved value, a new value replaces it and `""`
  clears it; the mark on a step that has no saved secret is an error. Settings left at
  their default are not exported.
- Pairs settings (`keyvalue` in `capi explain <type>`: a table step's `values`, `core.set`'s
  `fields`, headers, environment variables) take a map, `values: { day: "{{ $json.day }}" }`,
  or the list of `{name, value}` they are stored as. A map is stored as that list, ordered
  by name, so export writes the list.
- `notes:` adds canvas notes; `around:` frames steps.
- `settings:` holds the workflow's options. `error_workflow` names the workflow (in any
  project of the workspace; a name must be unique, else use the id) that runs when a
  published run fails, starting at its `trigger.error` step. Leaving it out clears it.
- A loop's body hangs from its `batch` output:
  `next: { batch: Enrich, done: Report }`; the body's last step ends with `next: end`
  (never back to the loop: graphs have no cycles).
- Errors carry the line: unknown fields, unknown types and missing steps get a
  suggestion ("did you mean http.request?"). Unknown settings are warnings, and
  `--strict` makes them errors (for CI, where a typo should stop the deploy).
- Settings a step cannot use are errors, since the step would otherwise report success
  without doing what was asked: pairs (`fields`, `values`, headers) in a shape other than
  a map or a list of `{name, value}` (`key` is read as `name`), and JavaScript in a Code
  step that does not parse. Publishing checks the same, however the draft was saved.

Export orders the steps so the file reads top to bottom: after a step comes its only
successor when possible, otherwise the canvas order (left to right, then top to bottom).

API: `GET /api/v1/workspaces/{ws}/workflows/{id}/export` returns the YAML;
`POST /api/v1/workspaces/{ws}/workflows/apply` takes it as the body
(`?dry_run=1`, `?publish=1`, `?strict=1`) and answers `{workflow, created, changed, published,
problems}`, with status 422 when the file has errors. The workflow is matched by name
inside its project (`project:`, default the first project). Applying is recorded in
the audit log as `workflow.apply`.
