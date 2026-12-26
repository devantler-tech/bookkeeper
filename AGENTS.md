# AGENTS.md

## Project overview

`devantler-tech/bookkeeper` sends supplier invoices from a mailbox to
[Numina](https://numina.app), a registered Danish bookkeeping system, and drafts
the journal entries for Stripe payments there. Its Helm chart runs `collect-vouchers`
and `sync-stripe` as daily Kubernetes CronJobs. The separate `verify-sandbox` command
checks the shared test key on demand without running either job.
Every decision is a fixed rule: no AI, no model
tokens. The module path is `github.com/devantler-tech/bookkeeper`, and the Go
version is whatever `go.mod` declares.

The design is deliberately small. Before adding a part — a dependency, a
service, a command, a config option — name the concrete gain it brings
the owner. Numina remains the system of record. `sync-stripe` only drafts. The
optional posting pass books existing drafts under an explicit supplier policy,
and verifies the result in Numina.

## Repository structure

- `main.go` — the CLI: flags, secret files, the HTTP client (no redirects), exit codes.
- `internal/mail` — a JMAP client limited to reading mail and setting one keyword per call. It refuses any other method and never creates or destroys mail.
- `internal/numina` — uploads a file to Numina's inbox (`POST /v1/attachments`) with OCR, and writes
  draft journal entries. `ledger.go` is the only path that books, and only the posting pass uses it.
- `internal/vouchers` — the run: find invoice mail, upload its PDF/PNG/JPEG attachments, mark the mail.
- `internal/posting` — reads purchase facts from approved receipt layouts and confirms Numina's draft, attachment and posted status.
- `internal/stripe` — reads the Stripe balance and the invoices behind it. GET requests only.
- `internal/stripesync` — the rules that turn a Stripe movement into a draft, or leave it for review.
- `posting_config.go` — the posting pass's settings and policy checks.
- `stripe_sync.go` — the `sync-stripe` flags and key checks.
- `sandbox_check.go` — a read-only identity check with a fixed destination and no job credentials beyond the test key.
- `charts/bookkeeper` — the Helm chart (two CronJobs, ServiceAccount, values schema).
- `CLAUDE.md` and `GEMINI.md` import this file below a project instructions heading.
  Keep all project guidance here.
- `.claude/skills/maintain/SKILL.md` — the maintenance skill card; it defers to *Maintenance* below.
- `.github/workflows/` includes `ci.yaml` for required checks and `cd.yaml` for GoReleaser binaries
  on `v*` tags. `publish.yaml` publishes the keylessly signed ko image and Helm chart to GHCR on
  `v*` tags. The chart pins the image digest, and `.ko.yaml` sets the base image.
  `template-sync.yaml` syncs weekly from `devantler-tech/application-template` using
  `.templatesyncignore`. The other workflows are `release.yaml`, `todos.yaml`, and `stale-issues.yaml`.

## Validation

Run before opening a PR:

```bash
sh scripts/validate-agent-shims.test.sh
go build ./... && go test -race ./...
golangci-lint run
helm lint charts/bookkeeper --values charts/bookkeeper/ci/test-values.yaml
helm template t charts/bookkeeper --values charts/bookkeeper/ci/test-values.yaml > /dev/null
```

Tests use `httptest` servers for JMAP and Numina; they need no network,
mailbox or Numina account.

## Rules

- **No private data in the repository, issues, PRs or logs.** No supplier
  names, amounts, mail subjects, file names or credentials. The program logs
  counts only; keep it that way.
- **Never widen what the program can do to mail or the books.** It writes one of two hidden mail
  keywords (`$bk-sent-to-numina`, `$bk-not-an-invoice`) and uploads to Numina's inbox.
  `sync-stripe` reads Stripe and writes drafts; it refuses a Numina key that can book. The posting
  pass is off by default, reads from a trusted supplier folder and uses its own Numina credential.
  It links the verified voucher and books the existing draft only under the configured supplier
  policy, and only while the draft is still the version it checked.
- **Never guess a sale's VAT.** The Stripe invoice decides it. What the rules cannot place goes to
  review, never into a draft.
- **Keep dependencies minimal.** The pure Go PDF reader extracts purchase facts
  locally with bounded parsing while keeping the static container. Other
  dependencies need a stated reason and review.

## Maintenance

The roadmap of record is GitHub Issues. Shared conventions (draft PRs,
Conventional-Commit titles, trust gate, signed commits) come from the
devantler-tech monorepo `AGENTS.md`. Never run an external contributor's
branch locally.

Task menu (≤1 high-value item per run): triage new issues and PRs; keep
dependencies, the Go toolchain and pinned actions current; keep CI green;
maintain your own PRs.
