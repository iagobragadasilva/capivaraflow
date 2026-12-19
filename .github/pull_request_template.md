## What and why

<!-- What changes for the people using capivaraflow, and why. -->

## How it was tested

<!-- Tests added: unit, end-to-end (API) and browser (e2e/) where the change is seen. A fix names the test that fails without it. Coverage of the changed code (CI: covercheck, 80% minimum). And what was tried on a development server (never production). -->

<!-- Screens changed: list each one, checked on desktop (1280 px+) and phone (390 px), dark and light, and used there (see docs/frontend.md "Checking a screen on desktop and phone"). Or "no screen changed". -->

## Docs

<!-- README.md (three languages), AGENTS.md, docs/ and deploy/config.example.yaml updated where this change alters what people see or do; or why none had to. -->

## Security review

See [docs/security-review.md](https://github.com/iagobragadasilva/capivaraflow/blob/main/docs/security-review.md). Say what applies and what you checked; "n/a" needs a reason.

- [ ] No secrets, personal data or details of real servers in the diff, commit messages, comments, docs, test data or error messages
- [ ] New routes: `reference.go` entry, workspace-scoped loads, read-only keys and MCP limited
- [ ] Input bounded and validated; paths through `os.Root`; nothing user-given reaches a shell
- [ ] Outbound connections to user-chosen addresses go through `internal/netguard`
- [ ] Writes audited; security fixes have a test that fails without them
- [ ] New dependencies: permissive license, pinned, checked by checksum

Notes:
