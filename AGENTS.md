# AGENTS.md

## Project overview

`devantler-tech/bookkeeper` sends supplier invoices and prepares Stripe fee drafts in
[Numina](https://numina.app), a registered Danish bookkeeping system. The Helm
chart runs `collect-vouchers` as a daily Kubernetes CronJob. `sync-stripe-fees`
and `plan-stripe-payouts` use separate credentials. Every decision is a fixed rule: no AI, no model
tokens. The module path is `github.com/devantler-tech/bookkeeper`, and the Go
version is whatever `go.mod` declares.

The design is deliberately small. Before adding a part — a dependency, a
service, a second command, a config option — name the concrete gain it brings
the owner. Booking, reconciliation and VAT stay in Numina.

## Repository structure

- `main.go` — the CLI: flags, secret files, the HTTP client (no redirects), exit codes.
- `internal/mail` — a JMAP client limited to reading mail and setting one keyword per call. It refuses any other method and never creates or destroys mail.
- `internal/numina` — uploads vouchers with OCR, creates explicitly enabled Stripe fee drafts and reads bank lines.
- `internal/stripefees` — reads Stripe balance transactions and payouts and validates the DKK evidence.
- `internal/vouchers` — the run: find invoice mail, upload its PDF/PNG/JPEG attachments, mark the mail.
- `charts/bookkeeper` — the Helm chart (CronJob, ServiceAccount, values schema).
- `CLAUDE.md` and `GEMINI.md` import this file below a project instructions heading.
  Keep all project guidance here.
- `.claude/skills/maintain/SKILL.md` — the maintenance skill card; it defers to *Maintenance* below.
- `.github/workflows/` includes `ci.yaml` for required checks and `cd.yaml` for GoReleaser binaries
  on `v*` tags. `publish.yaml` publishes the keylessly signed ko image and Helm chart to GHCR on
  `vX.Y.Z` release tags. The chart pins the image digest, and `.ko.yaml` sets the base image.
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

Tests use `httptest` servers for JMAP, Stripe and Numina. Provider accounts are only
needed for sandbox acceptance.

## Rules

- **No private data in the repository, issues, PRs or logs.** No supplier
  names, amounts, mail subjects, file names or credentials. The program logs
  counts only; keep it that way.
- **Keep command access separate.** Voucher collection reads mail, sets one of two
  keywords and uploads vouchers. Stripe fee sync reads balances with a restricted key.
  Its Numina access is limited to identifying the company, reading draft references and
  explicitly enabled fee drafts. Payout matching reads Stripe payouts and uses read-only
  access to one Numina bank account. Booking and tax review belong in Numina.
- **Stdlib only.** `.golangci.yml`'s `depguard` allows the standard library and
  this module; adding a dependency needs a stated reason.

## Maintenance

The roadmap of record is GitHub Issues. Shared conventions (draft PRs,
Conventional-Commit titles, trust gate, signed commits) come from the
devantler-tech monorepo `AGENTS.md`. Never run an external contributor's
branch locally.

Task menu (≤1 high-value item per run): triage new issues and PRs; keep
dependencies, the Go toolchain and pinned actions current; keep CI green;
maintain your own PRs.
