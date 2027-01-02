# bookkeeper

`bookkeeper` sends supplier invoices from your mailbox to [Numina](https://numina.app), a registered
Danish bookkeeping system, so the books get their vouchers without anyone forwarding mail. It reads
the mailbox your suppliers already send to and uses no AI: every decision is a fixed rule. Numina's
own AI then matches each voucher to its bank line. An optional posting pass can instead match
vouchers to existing Numina transactions under supplier rules you approve. It can also draft the
entries for payments you take through Stripe, see [Book Stripe payments](#book-stripe-payments).

## Where your records go

```mermaid
flowchart TD
    accTitle: How Bookkeeper sends records to Numina
    accDescr: Supplier invoice attachments go to the Numina inbox. Eligible Stripe movements become draft journal entries that you review and book in Numina.
    Mail["Supplier invoice email"] --> Upload["Bookkeeper uploads the attachment"]
    Upload --> Inbox["Voucher in the Numina inbox"]
    Inbox ~~~ Stripe
    Stripe["Stripe balance movement"] --> Check["Bookkeeper checks eligibility"]
    Check --> Journal["Draft journal entry in Numina"]
```

Review uploaded vouchers in Numina's inbox. Review and book Stripe drafts in
Numina as described in [Book Stripe payments](#book-stripe-payments). To book
eligible supplier vouchers automatically under your own rules, configure the
separate [voucher posting pass](#attach-and-post-ready-vouchers).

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

To check the chart and image signatures before installing, follow
[Verify and install a release](#verify-and-install-a-release).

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
[Devantler Tech’s integration services](https://devantler.tech/integrations/#numina-title).

### Verify and install a release

Create the Secret shown above, then run this block in Bash with Cosign 3.0.2, Helm 4.3.3, `jq`, and
`yq` v4. It checks that the `v1.5.5` publishing workflow signed both the chart and the image it pins,
then installs the chart package downloaded by its verified digest.

```bash
(
  set -euo pipefail
  version=1.5.5
  chart=ghcr.io/devantler-tech/charts/bookkeeper
  identity="https://github.com/devantler-tech/bookkeeper/.github/workflows/publish.yaml@refs/tags/v${version}"
  issuer=https://token.actions.githubusercontent.com

  chart_digest=$(cosign verify --certificate-identity "$identity" \
    --certificate-oidc-issuer "$issuer" --output json "$chart:$version" |
    jq -er 'map(.critical.image["docker-manifest-digest"]) | unique |
      (select(length == 1) | .[0] | strings | select(test("^sha256:[0-9a-f]{64}$"))) //
      error("Expected one verified chart digest")')

  workdir=$(mktemp -d)
  helm pull "oci://$chart@$chart_digest" --destination "$workdir"
  packages=("$workdir"/*.tgz)
  if [[ ${#packages[@]} -ne 1 || ! -f "${packages[0]}" ]]; then
    echo "Expected exactly one downloaded Helm package." >&2
    exit 1
  fi
  package=${packages[0]}

  image=$(helm show values "$package" | yq -er '.image | .repository + "@" + .digest')
  if [[ ! "$image" =~ ^ghcr\.io/devantler-tech/bookkeeper@sha256:[0-9a-f]{64}$ ]]; then
    echo "Expected a digest-pinned Bookkeeper image in the chart." >&2
    exit 1
  fi
  cosign verify --certificate-identity "$identity" --certificate-oidc-issuer "$issuer" "$image" >/dev/null

  printf 'Verified chart package: %s\n' "$package"
  helm install bookkeeper "$package" \
    --set mail.url=https://mail.example.com \
    --set mail.user=you@example.com \
    --set since=2026-01-01 \
    --set existingSecret.name=bookkeeper
)
```

## Inputs

| Value                  | Meaning                                                                                                    | Default                           |
|------------------------|------------------------------------------------------------------------------------------------------------|-----------------------------------|
| `mail.url`             | Base URL of a [JMAP](https://jmap.io) server, HTTPS only                                                   | required                          |
| `mail.user`            | The mailbox your suppliers send invoices to                                                                | required                          |
| `mail.folder`          | Folder to read; empty means the inbox                                                                      | `""`                              |
| `existingSecret.name`  | Secret holding the keys `mail-password` and `numina-api-key`                                               | required                          |
| `schedule`, `timeZone` | When it runs                                                                                               | `15 6 * * *`, `Europe/Copenhagen` |
| `since`                | Earliest eligible mail receipt date in UTC (`YYYY-MM-DD`). Set it to the first day of the books in Numina. | required                          |
| `limit`                | The most mails one run reads, 1–500                                                                        | `100`                             |
| `image.digest`         | Pin the exact image                                                                                        | `""`                              |

### Run without Kubernetes

#### Install with Homebrew

Use the [Bookkeeper Cask](https://github.com/devantler-tech/homebrew-tap/blob/main/Casks/bookkeeper.rb)
on macOS or Linux with Homebrew. Review the Cask before trusting it.

```bash
brew tap devantler-tech/tap
brew trust --cask devantler-tech/tap/bookkeeper
brew install --cask devantler-tech/tap/bookkeeper
bookkeeper --help
```

The help command lists the available commands before you configure any accounts.

#### Use a release archive

Download the archive for your operating system and processor from
[Bookkeeper releases](https://github.com/devantler-tech/bookkeeper/releases),
along with the checksum file from the same release. The asset name uses
`darwin` for macOS, `amd64` for 64-bit x86 and `arm64` for 64-bit ARM.

For example, put the two v1.5.6 downloads for Linux amd64 in an empty
directory, then verify the archive before extracting the executable.

```bash
archive=bookkeeper_1.5.6_linux_amd64.tar.gz
awk -v file="$archive" '$2 == file' bookkeeper_1.5.6_checksums.txt | sha256sum --check &&
  tar -xzf "$archive" bookkeeper
```

On macOS, choose the matching `darwin` archive and use `shasum -a 256 -c`
in place of `sha256sum --check`. On Windows, compare the SHA-256 from
`Get-FileHash` with the matching line in the checksum list before unpacking
the archive.

Run `./bookkeeper --help` or `.\bookkeeper.exe --help` on Windows to see
the available commands before configuring any accounts.

#### Collect supplier invoices

With the executable on your `PATH`, collect vouchers as follows.

```bash
bookkeeper collect-vouchers --mail-url https://mail.example.com --mail-user you@example.com \
  --mail-password-file ./mail-password --numina-token-file ./numina-api-key --since 2026-01-01
```

For mounted settings, use `--mail-user-file` for the mailbox name and
`--since-file` for the first collection day in `YYYY-MM-DD` format.
Each file holds a single line. Choose one input form for each setting.

To read the result without the log, add `--summary-file <path>`. The run replaces that file with its
counts as one line of JSON, and leaves it empty when it stops before reading mail. In Kubernetes, `--summary-file=/dev/termination-log` shows them in the
finished pod's status. The option does not work together with the posting pass.

Set `numina.companyId` in Helm or pass `--numina-company-id` to bind a run to the approved company
UUID. For a sandbox run, use the test company's UUID. Before reading mail, the regular collector
checks the exact `documents:write` profile even when no company ID is configured. If the identity
check fails, the mailbox stays untouched.

### Rehearse both jobs in one Numina sandbox

The two commands can share one test key. The regular jobs and Helm defaults keep their separate
profiles. Use the shared profile only in an isolated rehearsal with a synthetic mailbox and Stripe
test data. Leave posting and the regular schedules off.

- Confirm the test company in Numina. Mount its previously verified UUID as a read-only, single-line
  file in the test jobs only. The identity API reports a company UUID but no sandbox marker.
  Never populate this file from the key under test or from the command's company argument.
- In Numina's custom permissions, select write for attachments and journal entries, read for
  contacts and bank data, and no access elsewhere. Check that the selected write groups include
  read access. Keep the existing key available during the trial.
- Give both commands the same test key file and `--numina-company-id`. Add
  `--shared-sandbox-company-file /run/test/company-id` to each command. Keep the file separate
  from the key. Its UUID, the command's expected UUID and Numina's answer must agree.
  The commands reject extra or missing permissions, live Stripe mode and posting options.
- Run the following check in a protected job with only the test key and the approved company
  file mounted. It reads the Numina identity endpoint and exits before either daily job runs.
  A nonzero exit stops the rehearsal. A successful check confirms the company and permissions
  only. Neither mail nor Stripe access is required.

  ```sh
  bookkeeper verify-sandbox --numina-token-file /run/test/key \
    --numina-company-id "$EXPECTED_TEST_COMPANY_ID" \
    --shared-sandbox-company-file /run/test/company-id
  ```

- Verify one synthetic receipt upload and replay, then the expected Stripe drafts and replay.
  Switch the test jobs only after both pass. To roll back, remove the shared option and restore
  the original key assignments before running either job again.

## Book Stripe payments

`sync-stripe` drafts the journal entries for card payments taken through Stripe. Each movement on
the Stripe balance becomes one draft in Numina, which you book there yourself:

| Stripe            | Draft in Numina                                                                                                 |
|-------------------|-----------------------------------------------------------------------------------------------------------------|
| Payment           | The sale with its VAT, the fee, and the rest on the Stripe balance account. Stripe's invoice PDF is attached.   |
| Refund            | The same sale reversed. Add the credit note yourself.                                                           |
| Payout            | A transfer from the Stripe balance account to the bank, tied to its bank line. It waits until that line exists. |
| Stripe's own fees | A fee with the VAT code you set in `stripe.vatCodes.serviceFees`.                                               |

If several deposits match a payout, Bookkeeper uses the oldest one when all matches are on the
same bank account. If the accounts differ, it counts the payout under `review` and leaves it undrafted.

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

## Attach and post ready vouchers

Start with an isolated Numina sandbox and a JMAP folder for supplier receipts. Share only this
folder with the collector account, grant read access without write access, and use a JMAP
credential limited to session authentication, mailbox and message reads, message queries and blob
downloads. Set `sourceAccountId` to the owner's account ID as shown in the collector's JMAP session.
Keep the folder and policy private.

Set `posting.mode=preview` and `posting.existingSecretName` to an existing Secret with
`posting-policy.json` and `numina-ledger-key`. Both modes upload recognized vouchers into Numina's
voucher inbox for matching. Preview reports eligibility. Posting also links vouchers and books
ready drafts. Both modes require that the owner's shared account be read-only and expose just the
receipt folder. Use `posting.mode=disabled` for the regular upload-only collector. Keep the upload
key limited to `documents:write`. Bookkeeper verifies its company through the key's identity
endpoint. The separate ledger key reads the company, transactions, journal, attachments and
accounting years. For a preview, give it read access to bank data,
attachments, journal entries and company setup, and no write or booking right. Bookkeeper checks this and
the company before it opens the mailbox. It reads the company's VAT codes, treatment and rates to verify the amounts
Numina booked. Bookkeeper books only VAT it can verify: Danish purchases in DKK, reverse charge,
EU acquisitions and zero-rate codes. A draft with any other or missing VAT treatment is not booked
and stays available for review. Use draft-update and booking rights only for `posting.mode=post`.

The policy identifies the Numina company, the verified mail folder, the first day eligible for
posting, and the known supplier's accounting treatment. This synthetic example shows the shape.

```json
{
  "companyId": "00000000-0000-4000-8000-000000000001",
  "sourceAccountId": "shared-mail-owner-id",
  "trustedFolder": "Verified supplier vouchers",
  "startsOn": "2026-03-01",
  "suppliers": [
    {
      "sender": "billing@supplier.example",
      "counterparty": "Test supplier",
      "contactId": "00000000-0000-4000-8000-000000000002",
      "expenseAccount": "00000000-0000-4000-8000-000000000003",
      "vatCode": "",
      "bankAccountId": "00000000-0000-4000-8000-000000000004",
      "maxAmountMinor": 10000,
      "allowCardMatch": false,
      "receipt": {
        "issuer": "(?m)^Test Supplier$",
        "recipient": "(?m)^Bill to: Test Company$",
        "reference": "(?m)^Reference: ([A-Z0-9-]+)$",
        "issuedDate": "(?m)^Issued: ([0-9-]+)$",
        "grossAmount": "(?m)^Total paid: (-?[0-9.]+) [A-Z]{3}$",
        "currency": "(?m)^Total paid: -?[0-9.]+ ([A-Z]{3})$",
        "dateLayout": "2006-01-02"
      }
    }
  ]
}
```

For a supplier that charges Danish VAT, add `vatAmount` to `receipt`, for example
`"(?m)^VAT 25%: ([0-9.]+)$"`. Bookkeeper books Danish VAT only when the receipt prints that amount
and it matches the approved rate. A layout can also read the VAT line of a reverse-charge or zero-rate
supplier. A draft whose receipt then shows charged VAT stays available for review.

A document that mentions a refund or has a negative total stays in the receipt folder for review.
It also holds the same supplier's receipt with the same purchase reference, even if both are in one
email. To recognize a negative total, `grossAmount` must capture the leading `-` and `currency` must
match the line when the sign is present. If an identified credit note has incomplete purchase facts,
the mail counts as unread and any unambiguous purchase reference still holds the matching receipt.

If a supplier prints refund terms on every receipt, name that exact text in `refundSmallPrint`, for
example `"Payments cannot be refunded."`. It is plain text, and line breaks count as spaces. With
`allowCardMatch`, a held document with a positive total can also hold nearby receipts that could match
the same bank line.

A run with a posting policy reads only the receipt folder. Install the chart a second time with
`posting.mode=disabled` to keep collecting invoices from your other suppliers.

The posting pass checks the exact PDF, supplier, purchase reference, bank line, existing draft,
approved account and VAT code, and open accounting period. Before uploading, Bookkeeper verifies
the original message with DKIM. The signature must align with the configured sender's domain and
cover the sender, MIME headers and complete body. The PDF downloaded through JMAP must match the
decoded Base64 PDF in that signed message. Mail that fails these checks stays in the receipt folder.
Mail with oversized header metadata also stays in the receipt folder for review.
A temporary signing-key lookup failure stops the run and leaves matching for the next run.

Set `allowCardMatch` only for an approved card merchant whose bank line omits the receipt reference.
The shorter date window and
the complete mail and bank scans must still yield one match. Foreign payments require Numina's
draft to carry the original amount, currency and rate that reconcile to the bank debit in DKK.
The rate must be plausible for the currency. EUR, USD, GBP, SEK and NOK are supported, and other
currencies stay available for review. So does a foreign reverse-charge draft when rounding the VAT
in the original currency and in DKK gives different amounts, since Bookkeeper could not verify it
after booking. This is common, so expect to book some of these yourself.

Automatic posting requires both the receipt date and the email arrival time to
be on or after `--since` and the posting policy's start. The posting pass also
reads older mail within its bounded scan window to detect conflicting receipts.
Receipt validation includes visible text printed by PDF form annotations.
PDF extraction runs in a separate process with a four-second deadline. Linux caps the worker's
writable data mappings at 80 MiB, including the Go runtime's reserved space. Receipts that
exceed either limit stay in the receipt folder for review.
The Helm chart runs that worker in a container with its own 96 MiB memory limit when
posting is enabled in preview or apply mode. The collector sends only the PDF over a local
Unix socket. The worker container mounts the socket directory, and the collector holds the
mail and Numina credentials.

Bookkeeper verifies the link in Numina. It can attach a receipt to an unambiguous draft while the
supplier, account or VAT coding awaits review. Booking requires the approved coding and a fresh
read of the attached draft. Bookkeeper verifies the booked voucher afterward and rechecks recent
receipts for up to 35 days, giving drafts time to become ready. It also checks older overlapping
receipts for conflicts. Ambiguous matches remain available for review. Conflicting documents,
scanned PDFs and unsupported layouts remain in the receipt folder.

On the last eligible UTC day, preview and apply runs exit unsuccessfully if a voucher still
awaits reconciliation, has an ambiguous match, or cannot be read. The summary counts each of
these separately without revealing receipt details. For a readable voucher, either the receipt
date or the email arrival date can put it on the last eligible day.

A receipt that cannot be read, or whose signature cannot be verified, may belong to the same card
payment as one that can. With
`allowCardMatch`, Bookkeeper then holds the supplier's receipts from the days around it, and
`mailsWithUnreadReceipts` in the summary counts such mails. Book the unread receipt by hand and move
its mail out of the folder to release the others. An invoice sent in the same mail as a readable
receipt does not hold anything. If the PDF worker is unavailable, the run fails.

Automatic attachment and posting use the strong revision returned by the draft read. Verify in
the Numina sandbox that both write endpoints reject a stale revision with HTTP 412 before
enabling production posting. A changed draft is deferred until the next scan. When a draft
lacks a strong revision, Bookkeeper holds it, processes the other vouchers, then reports the
missing revision.
