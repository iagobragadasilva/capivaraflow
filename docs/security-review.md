# Security review

capivaraflow runs other people's automations, keys and data on one server, so one mistake
can expose everything on it. Every change is reviewed for security **before its pull
request is opened**, by whoever wrote it (a person or an AI agent), and again by CI. This page
is the checklist. [security.md](security.md) describes what the product guarantees; this page
says how a change keeps those guarantees.

## When

| Moment | What |
|---|---|
| Every pull request | The checklist below, by the author, written down in the pull request (the template asks for it). CI's **Security** workflow must pass. |
| Every push to `main` | The Security workflow runs again on the pushed commits. |
| A new large part (a new layer, a new kind of access, a new public route, a new integration family) | A full review like the one of 2026-12-17: separate passes for authentication and sessions, authorization between workspaces, input handling, and outbound connections; each finding checked in the code, fixed with a regression test, and the notes kept out of git. |
| Before a release that changes authentication, permissions, the public surface or updates | A second look at the whole release diff, not only the last commit. |

## The checklist

**What could leak.** These are reviewed in the diff *and* in commit messages, pull request
text, code comments, docs, test data, logs and error messages:

- [ ] No secrets: keys, tokens, passwords, master keys, cookies, connection strings with credentials. Not even "test" ones that work somewhere.
- [ ] No personal data: names, e-mail addresses (use `user@example.com`), phone numbers, chat ids, home folders (`/home/user`), the owner's machines.
- [ ] No details of real servers: public IPs (use `203.0.113.10`), SSH ports, host names of private machines, paths on the production server, what runs there.
- [ ] Error messages and logs say what went wrong without echoing secrets, tokens or other people's data, and API errors do not reveal whether something of another workspace exists (404, not 403).
- [ ] Comments and docs do not explain how to exploit a weakness that is not fixed yet. Security notes in progress stay in git-ignored files.

**What the code does.**

- [ ] **Authorization:** every new route has its `reference.go` entry with the right access, and every `{id}` it reads is loaded *scoped to the workspace* (`load*` helpers), never with the bare URL parameter. Read-only keys cannot change anything. MCP gets only what it should.
- [ ] **Input:** request bodies are size-limited; paths go through `os.Root` or the volume helpers; SQL identifiers are checked and values bound; YAML/JSON from users is validated before use; nothing user-given reaches a shell.
- [ ] **Outbound:** any connection to an address a user, a workflow, a module or the assistant can choose goes through `internal/netguard`.
- [ ] **Output:** user content is never served as HTML on the main origin (attachments, `nosniff`, the CSP sandbox for workflow answers); headers set by workflows are filtered.
- [ ] **Accounts:** password checks and hashing stay rate-limited and bounded; no new way to sign in that skips the audit log.
- [ ] **Dependencies:** a new one has a permissive license (see AGENTS.md), is maintained, and is pinned; downloads in CI and installers are checked by checksum.
- [ ] **Audit:** every change of state through the API is audited.
- [ ] **Tests:** a security fix comes with a test that fails without it.

## What CI checks

The **Security** workflow (`.github/workflows/security.yml`) runs on every pull request and
push, documentation included:

- **gitleaks** (MIT, pinned and checked by sha256) looks for secrets in the new commits.
- **`scripts/check-private.sh BASE HEAD`** looks in the added lines and the commit messages
  for e-mail addresses (other than noreply and example ones), home folders, public IPv4
  addresses (private and documentation ranges and the well-known public resolvers are fine)
  and private key blocks. Run it locally before pushing:

  ```bash
  scripts/check-private.sh origin/main HEAD
  ```

  A line that must stay as it is can end with a comment containing `private-check: ignore`;
  say why in the pull request.

CI cannot judge the rest of the checklist; the author's review is what covers it.

## If something leaked

1. Treat the secret as known: revoke or rotate it first (API keys in Settings > API keys,
   connections in Connections, the master key with `capi local rotate-master-key`).
2. Then remove it from the code. A public repository's history is already copied; rewriting
   it does not undo the leak, only the rotation does.
3. Note what happened and what changed in the pull request that fixes it.
