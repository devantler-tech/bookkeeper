# bookkeeper

`bookkeeper` sends supplier invoices from your mailbox to [Numina](https://numina.app), a registered
Danish bookkeeping system, so the books get their vouchers without anyone forwarding mail. It reads
the mailbox your suppliers already send to and uses no AI: every decision is a fixed rule. Numina's
own AI then matches each voucher to its bank line. It can also draft the entries for payments you
take through Stripe, see [Book Stripe payments](#book-stripe-payments).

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

For help automating another workflow between systems, see
[Devantler Tech’s integration services](https://devantler.tech/#services).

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

Set `numina.companyId` in Helm or pass `--numina-company-id` to bind a run to the approved company
UUID. For a sandbox run, use the test company's UUID. Bookkeeper checks the company and the exact
`documents:write` scope of the API key before reading mail.

## Book Stripe payments

`sync-stripe` drafts the journal entries for card payments taken through Stripe. Each movement on
the Stripe balance becomes one draft in Numina, which you book there yourself:

| Stripe               | Draft in Numina                                                                                                 |
|----------------------|-----------------------------------------------------------------------------------------------------------------|
| Payment              | The sale with its VAT, the fee, and the rest on the Stripe balance account. Stripe's invoice PDF is attached.   |
| Refund               | The same sale reversed. Add the credit note yourself.                                                           |
| Payout               | A transfer from the Stripe balance account to the bank, tied to its bank line. It waits until that line exists. |
| Stripe's own fees    | A fee with the VAT code you set in `stripe.vatCodes.serviceFees`.                                               |

**VAT is read from the Stripe invoice, never guessed.** The tax rate you name in `salesTaxRate` is a
Danish sale. No VAT is an EU sale only when the invoice says reverse charge, has a VAT number from
another EU country, and a Numina contact has that number. A payment is counted under `review` and
never drafted when it fits neither, is not in DKK, does not match its invoice, or has an invoice from
another month. So are disputes and anything else the rules do not know. Book those yourself in Numina.

A run looks 35 days back and drafts each movement once. **Correct a draft instead of deleting it:**
Numina forgets a deleted draft, so the next run drafts it again.

A run fails when something failed, and for 7 days when a movement needs review, so your cluster's
alerting shows it. The days count from the movement, or for a payout that never reaches the bank from
the end of its 7-day wait. The run cannot see that you booked the item yourself, so it keeps failing
until the days are over. After that it only logs a warning. Its logs carry counts only.

It is off by default. Turn it on with its own Secret and your account numbers:

```yaml
numina:
  companyId: 00000000-0000-0000-0000-000000000000
stripe:
  enabled: true
  live: true
  since: "2027-01-01"
  accounts: { balance: 5800, fees: 3000, sales: 1010, euSales: 1026 }
  salesTaxRate: txr_danish
  existingSecret:
    name: bookkeeper-stripe
```

The Secret holds two keys, both as narrow as they can be:

- `stripe-key`: a restricted Stripe key that can only read balance transactions, charges and
  refunds, payouts, and invoices.
- `numina-api-key`: a Numina API key with exactly `bank:read`, `contacts:read`, `journal:read` and
  `journal:write`. A key with any other permission, such as booking, is refused.

Let only one program book a Stripe account. Turn off Numina's own Stripe integration first if you
use it, or every sale is booked twice.

## What it needs

- The mailbox's JMAP address and password.
- A Numina API key with upload rights (`documents:write`). It cannot book, change or delete anything
  in the books.
- Egress to the mail server and to `api.numina.app` on port 443.
