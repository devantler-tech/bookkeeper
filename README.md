# bookkeeper

`bookkeeper` sends supplier invoices from your mailbox to [Numina](https://numina.app), a registered
Danish bookkeeping system, so the books get their vouchers without anyone forwarding mail. It reads
the mailbox your suppliers already send to and uses no AI: every decision is a fixed rule. Numina's
own AI then matches each voucher to its bank line.

Bookkeeper can also read Stripe balance activity and prepare Numina drafts for supported fees.

## Install with Helm

The chart runs it as a daily Kubernetes CronJob. Give it a Secret with the mailbox password and a
Numina API key, then install:

```bash
kubectl create secret generic bookkeeper \
  --from-file=mail-password=./mail-password \
  --from-file=numina-api-key=./numina-api-key
helm install bookkeeper oci://ghcr.io/devantler-tech/charts/bookkeeper \
  --set mail.url=https://mail.example.com \
  --set mail.user=you@example.com \
  --set since=2026-01-01 \
  --set existingSecret.name=bookkeeper
```

Each run looks at mail in the inbox, received on or after `since`, that has attachments and that it
has not handled before:

- **An invoice** — "invoice", "faktura", "receipt", "kvittering", "regning" or "bilag" in the
  subject or a file name. Its PDF, PNG or JPEG attachments go to Numina's inbox with OCR, and the
  mail gets a hidden `$bk-sent-to-numina` keyword so the next run skips it. An attachment sent as
  the generic `application/octet-stream` counts by its file name's extension, and its bytes must
  still match.
- **Anything else** — mail that is not an invoice, or has no PDF, PNG or JPEG voucher — gets a
  hidden `$bk-not-an-invoice` keyword so later runs skip it and reach newer mail.
- **If a download, upload or marking fails,** the mail stays unmarked and the next run tries again.
  Numina drops files it already has.

It never moves or deletes mail, and changes nothing on it but those two hidden keywords. The run
exits non-zero when a mail failed, so a failed Job shows up in your cluster's alerting. Its logs
carry counts only, never senders, subjects, file names or mail IDs. An invoice it misses is still
caught by Numina's own missing-voucher reminder.

## Inputs

| Value                  | Meaning                                                                                                                                                    | Default                           |
|------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------|-----------------------------------|
| `mail.url`             | Base URL of a [JMAP](https://jmap.io) server, HTTPS only                                                                                                   | required                          |
| `mail.user`            | The mailbox your suppliers send invoices to                                                                                                                | required                          |
| `mail.folder`          | Folder to read; empty means the inbox                                                                                                                      | `""`                              |
| `existingSecret.name`  | Secret holding the keys `mail-password` and `numina-api-key`                                                                                               | required                          |
| `schedule`, `timeZone` | When it runs                                                                                                                                               | `15 6 * * *`, `Europe/Copenhagen` |
| `since`                | Only mail received on or after midnight UTC on this day (`YYYY-MM-DD`) is read, not midnight in `timeZone`; set it to the first day of the books in Numina | required                          |
| `limit`                | The most mails one run reads, 1–500                                                                                                                        | `100`                             |
| `image.digest`         | Pin the exact image                                                                                                                                        | `""`                              |

Without Kubernetes:

```bash
bookkeeper collect-vouchers --mail-url https://mail.example.com --mail-user you@example.com \
  --mail-password-file ./mail-password --numina-token-file ./numina-api-key --since 2026-01-01
```

For mounted settings, use `--mail-user-file` for the mailbox name and
`--since-file` for the first collection day in `YYYY-MM-DD` format.
Each file holds a single line. Choose one input form for each setting.

## What it needs

- The mailbox's JMAP address and password.
- A Numina API key with upload rights (`documents:write`). It cannot book, change or delete anything
  in the books.
- Egress to the mail server and to `api.numina.app` on port 443.

## Stripe fee drafts

`sync-stripe-fees` reads Stripe’s balance transactions in a UTC window. Start with a
restricted Stripe sandbox key with balance-transaction read access. Credentials belong in
secret files. The command displays counts and defaults to a dry run.

```bash
bookkeeper sync-stripe-fees --stripe-key-file ./stripe-read-key \
  --since 2026-02-01 --until 2026-03-01
```

`--until` is exclusive. For a scheduled command, use `--lookback-days` (1–31, including
the current UTC day) in place of both dates. An overlapping window catches fees that
become available after a prior run. Use explicit dates for backfills or longer outages.
The current Helm job runs voucher collection. Schedule Stripe separately with its own
credentials.

Add `--write-drafts` to send eligible fees to Numina. Set `--numina-token-file` to the
access token of a registered Numina integration with `journal:read` and `journal:write`,
`--numina-company-id` to the intended company, and `--stripe-balance-account` and
`--stripe-fee-account` to its reviewed chart-of-accounts numbers. The credential provider
must keep the OAuth token file current. Use the sandbox company ID for sandbox Stripe
data. `--live` explicitly selects live Stripe and requires a live restricted key.

Each draft debits expenses and credits Stripe clearing for the fee recorded on a
settled DKK charge. Stable references make overlapping runs and retries safe. Booked
and canceled entries keep their references. Review drafts in Numina before booking.
Payouts, sales, refunds, mixed fees and foreign-currency activity are counted as deferred.
When importing sales later, account for fees already drafted by this command.

[Stripe balance transactions](https://docs.stripe.com/api/balance_transactions/list) ·
[Numina journal entries](https://developers.numina.app/api/journal-entries.md)

## Stripe payout matching

`plan-stripe-payouts` compares paid automatic DKK payouts with unreconciled
Stripe deposits in one Numina bank account. Use a separate restricted Stripe
key with payout read access and a Numina OAuth token with only `bank:read`.
Select the Stripe bank destination and its corresponding Numina bank account.
Choose the sandbox company and bank account for test data.

```bash
bookkeeper plan-stripe-payouts --stripe-key-file ./stripe-payout-read-key \
  --stripe-payout-destination <stripe-bank-account-id> \
  --numina-token-file ./numina-bank-read-token \
  --numina-company-id <company-id> --numina-bank-account-id <bank-account-id> \
  --since 2026-02-01 --until 2026-03-01
```

The UTC window covers expected arrival dates and excludes `--until`. The
command checks for the same amount during the five days after arrival or on
the arrival day. It prefers a unique same-day line and keeps a line open if
it can match more than one payout, including nearby payouts outside the report.
It reports counts for matches, ambiguous matches, unmatched payouts and
payouts it could not assess. Use `--live` with
an explicitly selected live bank account and restricted live Stripe key.

This command only reads. Review matches and reconcile transfers against
Stripe clearing in Numina.

[Stripe payouts](https://docs.stripe.com/api/payouts/list) ·
[Numina OpenAPI reference](https://developers.numina.app/openapi.json)
