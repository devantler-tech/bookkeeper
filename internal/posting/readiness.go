// Package posting checks whether a supplier voucher is ready to attach to a bank draft or book.
package posting

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"strings"
	"time"

	"github.com/devantler-tech/bookkeeper/internal/numina"
)

const (
	bookedState       = "booked"
	dayLayout         = "2006-01-02"
	localCurrency     = "DKK"
	minReferenceBytes = 6
	dayLength         = 24 * time.Hour
	maxCardDelay      = 4 * dayLength
	minorUnitsPerDKK  = 100
	halfDenominator   = 2
	draftPaymentLines = 2
)

// MaxPaymentDelay is the longest allowed receipt-to-bank delay. It also bounds
// the age difference between receipts that can match the same bank line.
const MaxPaymentDelay = 14 * 24 * time.Hour

// Action is the next operation supported by the current evidence.
type Action uint8

const (
	// Hold keeps the entry available for manual review.
	Hold Action = iota
	// Attach links the verified voucher to the draft.
	Attach
	// Book approves and posts the draft that already holds the verified voucher.
	Book
)

// Voucher is purchase evidence from the original mail attachment, including the returned document
// ID and the hash of the exact uploaded bytes.
type Voucher struct {
	AttachmentID string
	SHA256       string
	PaymentRef   string
	AmountMinor  int64
	Currency     string
	Date         string
	// VATMinor is the VAT printed on the receipt. It counts only when VATStated is set.
	VATMinor  int64
	VATStated bool
	// Held marks a document with a negative total, refund wording or unreadable VAT. It stays
	// available for review and can conflict with other documents about the same purchase.
	Held bool
}

// SupplierPolicy is the business owner's allowed account and VAT treatment for one supplier.
type SupplierPolicy struct {
	ContactID      string
	Counterparty   string
	ExpenseAccount string
	ExpenseVAT     string
	BankAccountID  string
	MaxAmountMinor int64
	AllowCardMatch bool
}

func (policy SupplierPolicy) paymentDelay() time.Duration {
	if policy.AllowCardMatch {
		return maxCardDelay
	}

	return MaxPaymentDelay
}

// Candidate combines a unique voucher match with current Numina readbacks and the supplier policy.
type Candidate struct {
	UniqueMatch bool
	Voucher     Voucher
	Policy      SupplierPolicy
	Bank        numina.BankTransaction
	Entry       numina.JournalEntry
	Attachment  numina.Attachment
	Years       []numina.AccountingYear
	VAT         numina.VATCode
}

// NextAction links a voucher when the draft's transaction is confirmed. Booking also requires
// the approved supplier and ledger coding. Each write requires its own readback.
func NextAction(candidate Candidate) Action {
	if candidate.Voucher.Held || !candidate.UniqueMatch ||
		!matchBank(candidate.Bank, candidate.Voucher, candidate.Policy) {
		return Hold
	}

	if !matchDraftPayment(candidate.Entry, candidate.Bank, candidate.Voucher, candidate.Policy) ||
		!openPeriod(candidate.Entry.Date, candidate.Years) ||
		!matchAttachment(candidate.Attachment, candidate.Voucher) {
		return Hold
	}

	action := attachmentAction(candidate.Entry, candidate.Attachment)
	if action == Book && !approvedCoding(candidate) {
		return Hold
	}

	return action
}

// ReadyToPost reports whether the draft can be booked once the exact voucher is linked.
func ReadyToPost(candidate Candidate) bool {
	if !candidate.Entry.HasWriteRevision() {
		return false
	}

	action := NextAction(candidate)

	return action == Book ||
		(action == Attach && approvedCoding(candidate))
}

func attachmentAction(entry numina.JournalEntry, attachment numina.Attachment) Action {
	if entry.Attachment == nil && len(attachment.JournalEntryIDs) == 0 {
		return Attach
	}

	if entry.Attachment != nil && entry.Attachment.ID == attachment.ID &&
		len(attachment.JournalEntryIDs) == 1 && attachment.JournalEntryIDs[0] == entry.ID {
		return Book
	}

	return Hold
}

func matchBank(bank numina.BankTransaction, voucher Voucher, policy SupplierPolicy) bool {
	return draftBankLine(bank, policy.BankAccountID) &&
		matchPayment(bank, voucher, policy) &&
		withinPostingLimit(bank, policy.MaxAmountMinor)
}

func draftBankLine(bank numina.BankTransaction, bankAccountID string) bool {
	if bank.ID == "" || bank.AccountID == "" || bank.AccountID != bankAccountID ||
		bank.LedgerAccountNumber <= 0 || bank.AgentProcessing == nil || *bank.AgentProcessing {
		return false
	}

	return (bank.State == "unreconciled" || bank.State == "reconciled") &&
		len(bank.JournalEntries) == 1
}

func matchPayment(bank numina.BankTransaction, voucher Voucher, policy SupplierPolicy) bool {
	if bank.Currency != localCurrency || !knownVoucherCurrency(voucher.Currency) ||
		voucher.AmountMinor <= 0 || !payeeAndDate(bank, voucher, policy) {
		return false
	}

	minor, ok := minorUnits(bank.Amount)

	if !ok || minor >= 0 {
		return false
	}

	return voucher.Currency != localCurrency || minor == -voucher.AmountMinor
}

func withinPostingLimit(bank numina.BankTransaction, maximum int64) bool {
	minor, ok := minorUnits(bank.Amount)

	return ok && maximum > 0 && minor >= -maximum
}

func knownVoucherCurrency(currency string) bool {
	switch currency {
	case localCurrency, "USD", "EUR", "GBP", "SEK", "NOK":
		return true
	default:
		return false
	}
}

func payeeAndDate(bank numina.BankTransaction, voucher Voucher, policy SupplierPolicy) bool {
	if policy.Counterparty == "" || bank.Counterparty != policy.Counterparty ||
		!nearInvoiceDate(bank.Date, voucher.Date, policy.paymentDelay()) {
		return false
	}

	return (policy.AllowCardMatch && bank.PaymentReference == "") ||
		matchReference(bank.PaymentReference, voucher.PaymentRef)
}

func matchReference(bankReference, voucherReference string) bool {
	return len(voucherReference) >= minReferenceBytes &&
		strings.TrimSpace(voucherReference) == voucherReference && bankReference == voucherReference
}

func nearInvoiceDate(transactionDate, invoiceDate string, paymentDelay time.Duration) bool {
	invoiceDay, invoiceErr := time.Parse(dayLayout, invoiceDate)
	bankDay, bankErr := time.Parse(dayLayout, transactionDate)

	return invoiceErr == nil && bankErr == nil && !bankDay.Before(invoiceDay) &&
		bankDay.Sub(invoiceDay) <= paymentDelay
}

// CouldHideBankLine reports whether an unread receipt could belong to the same card payment as
// a known voucher. Its amount and issue date are unknown, so the day its mail arrived stands in
// for the date, with one more day for time zones.
func CouldHideBankLine(
	received time.Time,
	unread SupplierPolicy,
	voucher Voucher,
	known SupplierPolicy,
) bool {
	if (!unread.AllowCardMatch && !known.AllowCardMatch) ||
		unread.BankAccountID != known.BankAccountID || unread.Counterparty != known.Counterparty {
		return false
	}

	issued, err := time.Parse(dayLayout, voucher.Date)
	if err != nil {
		return true
	}

	apart := received.UTC().Truncate(dayLength).Sub(issued).Abs()

	return apart <= max(unread.paymentDelay(), known.paymentDelay())+dayLength
}

// CouldShareBankLine detects overlapping card receipt windows for positive totals. A
// foreign-currency amount only becomes comparable after Numina confirms the draft's rate.
func CouldShareBankLine(
	first Voucher,
	left SupplierPolicy,
	second Voucher,
	right SupplierPolicy,
) bool {
	if min(first.AmountMinor, second.AmountMinor) <= 0 ||
		(!left.AllowCardMatch && !right.AllowCardMatch) ||
		left.BankAccountID != right.BankAccountID || left.Counterparty != right.Counterparty {
		return false
	}

	if first.Currency == localCurrency && second.Currency == localCurrency &&
		first.AmountMinor != second.AmountMinor {
		return false
	}

	return nearInvoiceDate(second.Date, first.Date, left.paymentDelay()) ||
		nearInvoiceDate(first.Date, second.Date, right.paymentDelay())
}

func matchDraftPayment(
	entry numina.JournalEntry,
	bank numina.BankTransaction,
	voucher Voucher,
	policy SupplierPolicy,
) bool {
	if !openBankDraft(entry, bank.JournalEntries[0], bank.Date) ||
		(entry.ContactID != "" && entry.ContactID != policy.ContactID) {
		return false
	}

	// An uncoded local draft can use the amount on its sole matching bank line.
	// Foreign receipts still need the original amount and currency rate from the draft.
	if len(entry.Lines) == 0 {
		return voucher.Currency == localCurrency
	}

	if len(entry.Lines) != draftPaymentLines {
		return false
	}

	expense, credit := paymentLines(entry, bank.LedgerAccountNumber)

	return plausibleRate(expense.Rate, voucher.Currency) &&
		matchLedgerPayment(expense, credit, bank, voucher)
}

func openBankDraft(entry numina.JournalEntry, link numina.JournalLink, bankDate string) bool {
	linked := entry.ID != "" && link.ID == entry.ID && link.State == "draft"

	return linked && entry.State == "draft" && entry.Status == "open" && entry.Date == bankDate &&
		entry.InvoiceID == ""
}

func approvedCoding(candidate Candidate) bool {
	entry, policy := candidate.Entry, candidate.Policy
	if entry.ContactID == "" || entry.ContactID != policy.ContactID ||
		len(entry.Lines) != draftPaymentLines {
		return false
	}

	expense, _ := paymentLines(entry, candidate.Bank.LedgerAccountNumber)

	return expense.AccountID != "" && expense.AccountNumber > 0 &&
		expense.AccountID == policy.ExpenseAccount && vatMatches(expense, policy.ExpenseVAT) &&
		supportedVAT(candidate) && receiptVATMatches(candidate) &&
		confirmableVAT(candidate, expense)
}

func paymentLines(
	entry numina.JournalEntry,
	bankAccountNumber int,
) (numina.JournalLine, numina.JournalLine) {
	first, second := entry.Lines[0], entry.Lines[1]
	if first.AccountNumber == bankAccountNumber {
		return second, first
	}

	return first, second
}

func matchLedgerPayment(
	expense, credit numina.JournalLine,
	bank numina.BankTransaction,
	voucher Voucher,
) bool {
	if expense.AccountNumber == bank.LedgerAccountNumber ||
		credit.AccountNumber != bank.LedgerAccountNumber {
		return false
	}

	expenseAmount, amountOK := minorUnits(expense.Amount)
	if !amountOK || expenseAmount != voucher.AmountMinor || expense.Currency != voucher.Currency {
		return false
	}

	converted, ok := convertedAmount(voucher.AmountMinor, expense.Rate, voucher.Currency)
	bankAmount, bankOK := minorUnits(bank.Amount)

	return ok && bankOK && bankAmount == -converted &&
		lineMatches(credit, bankAmount, localCurrency, "") &&
		localRate(credit.Rate)
}

func lineMatches(line numina.JournalLine, amount int64, currency, vatCode string) bool {
	gotAmount, amountOK := minorUnits(line.Amount)

	return line.AccountID != "" && line.AccountNumber > 0 && line.Currency == currency &&
		amountOK && gotAmount == amount && vatMatches(line, vatCode)
}

func vatMatches(line numina.JournalLine, vatCode string) bool {
	if line.VATCode == nil {
		return vatCode == ""
	}

	return *line.VATCode == vatCode
}

func localRate(number json.Number) bool {
	value, ok := minorUnits(number)

	return ok && value == minorUnitsPerDKK
}

func convertedAmount(minor int64, number json.Number, currency string) (int64, bool) {
	if currency == localCurrency {
		return minor, localRate(number)
	}

	rate, ok := decimal(number)
	if !ok || rate.Sign() <= 0 {
		return 0, false
	}

	converted := rate.Mul(rate, new(big.Rat).SetInt64(minor))

	return roundedMinorUnits(converted)
}

// plausibleRate refuses a rate that no real payment in this currency would have. Without it, some
// rate always makes a foreign receipt fit an unrelated bank line. The ranges are DKK for one unit
// and leave room for card fees. If the market leaves a range, the drafts are held for review. Entries
// that are already booked are confirmed at any rate.
func plausibleRate(number json.Number, currency string) bool {
	if currency == localCurrency {
		return true
	}

	limits, known := map[string][2]json.Number{
		"EUR": {"7.20", "7.80"},
		"USD": {"5.20", "7.80"},
		"GBP": {"7.40", "10.00"},
		"SEK": {"0.50", "0.85"},
		"NOK": {"0.50", "0.85"},
	}[currency]
	if !known {
		return false
	}

	rate, rateOK := decimal(number)
	low, lowOK := decimal(limits[0])
	high, highOK := decimal(limits[1])

	return rateOK && lowOK && highOK && rate.Cmp(low) >= 0 && rate.Cmp(high) <= 0
}

// Round to the nearest minor unit, with half units rounded away from zero.
func roundedMinorUnits(amount *big.Rat) (int64, bool) {
	half := big.NewRat(1, halfDenominator)
	if amount.Sign() < 0 {
		half.Neg(half)
	}

	shifted := new(big.Rat).Add(amount, half)
	rounded := new(big.Int).Quo(shifted.Num(), shifted.Denom())

	return rounded.Int64(), rounded.IsInt64()
}

func minorUnits(number json.Number) (int64, bool) {
	amount, ok := decimal(number)
	if !ok {
		return 0, false
	}

	amount.Mul(amount, big.NewRat(minorUnitsPerDKK, 1))

	if !amount.IsInt() || !amount.Num().IsInt64() {
		return 0, false
	}

	return amount.Num().Int64(), true
}

func decimal(number json.Number) (*big.Rat, bool) {
	// A Numina response gives JSON numbers. Cap the length before parsing an untrusted answer.
	const maxNumberBytes = 32
	if len(number) == 0 || len(number) > maxNumberBytes ||
		strings.ContainsAny(string(number), "eE/") {
		return nil, false
	}

	return new(big.Rat).SetString(string(number))
}

func openPeriod(date string, years []numina.AccountingYear) bool {
	matches := 0

	for _, year := range years {
		_, startErr := time.Parse(dayLayout, year.Start)
		_, endErr := time.Parse(dayLayout, year.End)

		if startErr != nil || endErr != nil || year.End < year.Start {
			return false
		}

		if date < year.Start || date > year.End {
			continue
		}

		if year.Closed == nil || *year.Closed {
			return false
		}

		matches++
	}

	return matches == 1
}

func matchAttachment(attachment numina.Attachment, voucher Voucher) bool {
	digest, err := hex.DecodeString(voucher.SHA256)

	return err == nil && len(digest) == sha256.Size && attachment.ID != "" &&
		attachment.ID == voucher.AttachmentID && attachment.ContentSHA256 == voucher.SHA256 &&
		processedUnbooked(attachment)
}

func processedUnbooked(attachment numina.Attachment) bool {
	return attachment.Status == "processed" && attachment.Empty != nil && !*attachment.Empty &&
		attachment.FileCount == 1 && attachment.JournalEntryIDs != nil && attachment.BookedAccountingYear == ""
}
