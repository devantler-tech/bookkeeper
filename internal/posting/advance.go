package posting

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/devantler-tech/bookkeeper/internal/numina"
)

var errBookingUnconfirmed = errors.New("posting and voucher confirmation is missing")

// Outcome reports what Numina confirmed on this pass.
type Outcome uint8

const (
	// Deferred leaves the entry available for a later run or manual review.
	Deferred Outcome = iota
	// AlreadyPosted means the exact voucher was already on the booked entry.
	AlreadyPosted
	// Posted means this pass confirmed its posting in Numina.
	Posted
	// Attached confirms the exact voucher link while leaving the draft for review.
	Attached
)

// Ledger provides a fresh view of the matching bank line, draft, voucher and accounting period.
// Current must search for conflicting matches as well as for the one that might be ready.
type Ledger interface {
	Current(ctx context.Context, voucher Voucher, policy SupplierPolicy) (Candidate, error)
	Attach(ctx context.Context, entry numina.JournalEntry, attachmentID string) error
	Book(ctx context.Context, entry numina.JournalEntry) error
}

// Advance moves one verified voucher as far as the current evidence allows. A lost write
// response is resolved by reading the same entry before the next operation.
func Advance(
	ctx context.Context,
	ledger Ledger,
	voucher Voucher,
	policy SupplierPolicy,
) (Outcome, error) {
	current, err := ledger.Current(ctx, voucher, policy)
	if err != nil {
		return Deferred, fmt.Errorf("read Numina records: %w", err)
	}

	action := NextAction(current)

	switch {
	case BookingConfirmed(current):
		return AlreadyPosted, nil
	case action == Attach:
		return attachThenBook(ctx, ledger, current)
	case action == Book:
		return bookAndConfirm(ctx, ledger, current)
	default:
		return Deferred, nil
	}
}

// BookingConfirmed reports whether the booked payment already holds the exact voucher.
func BookingConfirmed(current Candidate) bool {
	_, _, confirmed := confirmedBookedPayment(current)

	return confirmed
}

func attachThenBook(ctx context.Context, ledger Ledger, before Candidate) (Outcome, error) {
	writeErr := ledger.Attach(ctx, before.Entry, before.Attachment.ID)
	if errors.Is(writeErr, numina.ErrDraftChanged) {
		return Deferred, nil
	}

	after, readErr := ledger.Current(ctx, before.Voucher, before.Policy)
	if readErr != nil {
		return Deferred, fmt.Errorf("confirm Numina attachment: %w", readErr)
	}

	if sameRecords(before, after) && matchAttachment(after.Attachment, before.Voucher) &&
		attachmentAction(after.Entry, after.Attachment) == Book {
		if NextAction(after) == Book {
			return bookAndConfirm(ctx, ledger, after)
		}

		return Attached, nil
	}

	if writeErr != nil {
		return Deferred, fmt.Errorf("link Numina attachment: %w", writeErr)
	}

	return Deferred, nil
}

func bookAndConfirm(ctx context.Context, ledger Ledger, before Candidate) (Outcome, error) {
	writeErr := ledger.Book(ctx, before.Entry)

	after, readErr := ledger.Current(ctx, before.Voucher, before.Policy)
	switch {
	case errors.Is(writeErr, numina.ErrDraftChanged):
		return Deferred, nil
	case readErr != nil:
		return Deferred, fmt.Errorf("confirm Numina posting: %w", readErr)
	case sameRecords(before, after) && matchesBookedJournal(before, after):
		return Posted, nil
	case writeErr != nil:
		return Deferred, fmt.Errorf("book Numina draft: %w", writeErr)
	default:
		return Deferred, errBookingUnconfirmed
	}
}

func matchesBookedJournal(before, after Candidate) bool {
	if after.Entry.Date != before.Entry.Date ||
		after.Entry.ContactID != before.Entry.ContactID ||
		after.Entry.InvoiceID != before.Entry.InvoiceID ||
		after.Bank.Date != before.Bank.Date ||
		after.Bank.LedgerAccountNumber != before.Bank.LedgerAccountNumber {
		return false
	}

	bookedExpense, bookedCredit, ok := confirmedBookedPayment(after)
	expense, credit := paymentLines(before.Entry, before.Bank.LedgerAccountNumber)
	bankAmount, amountOK := minorUnits(before.Bank.Amount)

	return ok && amountOK && bookedExpense.AccountNumber == expense.AccountNumber &&
		bookedCredit.AccountID == credit.AccountID && lineMatches(bookedCredit, bankAmount, localCurrency, "")
}

func bookedPaymentLines(current Candidate) (numina.JournalLine, numina.JournalLine, bool) {
	lines := current.Entry.Lines
	expense, expenseOK := uniqueBookedLine(lines, func(line numina.JournalLine) bool {
		return line.AccountID == current.Policy.ExpenseAccount
	})
	credit, creditOK := uniqueBookedLine(lines, func(line numina.JournalLine) bool {
		return line.AccountNumber == current.Bank.LedgerAccountNumber
	})
	bankAmount, amountOK := minorUnits(current.Bank.Amount)
	valid := expenseOK && creditOK && amountOK && expense.AccountID != credit.AccountID &&
		lineMatches(credit, bankAmount, localCurrency, "") &&
		bookedExpenseMatches(expense, current.Voucher) &&
		bookedVATMatches(current, expense, credit, -bankAmount) && balancedBookedLines(lines)

	return expense, credit, valid
}

func uniqueBookedLine(
	lines []numina.JournalLine, matches func(numina.JournalLine) bool,
) (numina.JournalLine, bool) {
	var match numina.JournalLine

	for _, line := range lines {
		if !matches(line) {
			continue
		}

		if match.AccountID != "" || line.AccountID == "" {
			return match, false
		}

		match = line
	}

	return match, match.AccountID != ""
}

// Numina reports the posted DKK value for each ledger line, including VAT splits.
func balancedBookedLines(lines []numina.JournalLine) bool {
	var balance big.Int

	for _, line := range lines {
		dkk, valid := bookedLineDKK(line)
		if !valid {
			return false
		}

		balance.Add(&balance, big.NewInt(dkk))
	}

	return balance.Sign() == 0
}

func bookedLineDKK(line numina.JournalLine) (int64, bool) {
	dkk, dkkOK := minorUnits(line.AmountDKK)

	original, amountOK := minorUnits(line.Amount)
	if !dkkOK || !amountOK || line.AccountID == "" || line.AccountNumber <= 0 {
		return 0, false
	}

	converted, rateOK := convertedAmount(original, line.Rate, line.Currency)

	return dkk, knownVoucherCurrency(line.Currency) && rateOK && dkk == converted
}

func bookedExpenseMatches(line numina.JournalLine, voucher Voucher) bool {
	dkk, dkkOK := minorUnits(line.AmountDKK)
	amount, ok := minorUnits(line.Amount)

	return dkkOK && dkk > 0 && ok && line.Currency == voucher.Currency && amount > 0 &&
		amount <= voucher.AmountMinor
}

func bookedVATMatches(current Candidate, expense, credit numina.JournalLine, grossDKK int64) bool {
	code := current.Policy.ExpenseVAT
	if code == "" {
		return unsplitBookedExpenseMatches(current, expense)
	}

	rate, rateOK := decimal(current.VAT.Rate)
	if !rateOK || !supportedVAT(current) {
		return false
	}

	if rate.Sign() == 0 {
		return unsplitBookedExpenseMatches(current, expense)
	}

	amounts, amountsOK := expectedVATAmounts(current, expense, rate, grossDKK)
	if !amountsOK || (!vatMatches(expense, "") && !vatMatches(expense, code)) {
		return false
	}

	if len(amounts) == 0 {
		return unsplitBookedExpenseMatches(current, expense)
	}

	return bookedVATSplitsMatch(current, expense.AccountID, credit.AccountNumber, amounts)
}

func unsplitBookedExpenseMatches(current Candidate, expense numina.JournalLine) bool {
	amount, ok := minorUnits(expense.Amount)

	return len(current.Entry.Lines) == draftPaymentLines && ok &&
		amount == current.Voucher.AmountMinor && vatMatches(expense, current.Policy.ExpenseVAT)
}

func expectedVATAmounts(
	current Candidate, expense numina.JournalLine, rate *big.Rat, grossDKK int64,
) ([]int64, bool) {
	const percentScale = 100

	gross, valid := convertedAmount(current.Voucher.AmountMinor, expense.Rate, expense.Currency)
	if !valid || gross != grossDKK || !bookedVATBaseMatches(current, expense) {
		return nil, false
	}

	reverseCharge := buyerAccountsForVAT(current.VAT)

	// Numina splits domestic VAT from the gross purchase. Reverse charge uses the net amount.
	denominator := big.NewRat(percentScale, 1)
	if !reverseCharge {
		denominator.Add(denominator, rate)
	}

	tax := new(big.Rat).Mul(big.NewRat(grossDKK, 1), rate)

	rounded, fits := roundedMinorUnits(tax.Quo(tax, denominator))
	if !fits || rounded == 0 {
		return nil, fits
	}

	if reverseCharge {
		return []int64{rounded, -rounded}, true
	}

	return []int64{rounded}, true
}

func bookedVATBaseMatches(current Candidate, expense numina.JournalLine) bool {
	if !buyerAccountsForVAT(current.VAT) {
		return expense.Currency == localCurrency
	}

	amount, ok := minorUnits(expense.Amount)

	return ok && amount == current.Voucher.AmountMinor
}

// supportedVAT reports whether the posting made with the approved code can be verified afterwards.
// Booking is final, so an unsupported treatment has to hold the draft before it is booked.
func supportedVAT(current Candidate) bool {
	if current.Policy.ExpenseVAT == "" {
		return true
	}

	vat := current.VAT

	rate, ok := decimal(vat.Rate)
	if vat.Code != current.Policy.ExpenseVAT || vat.Direction != "purchase" || !ok ||
		rate.Sign() < 0 {
		return false
	}

	// A zero rate adds no VAT lines, whatever the treatment.
	if rate.Sign() == 0 {
		return true
	}

	if buyerAccountsForVAT(vat) {
		return vat.AmountBasis == "net"
	}

	// Danish VAT is split from the gross amount and is only verified in the local currency.
	return vat.Treatment == "standard" && vat.AmountBasis == "gross" &&
		current.Voucher.Currency == localCurrency
}

// receiptVATMatches compares the VAT printed on the receipt with the approved code. Danish VAT is
// deducted only when the receipt shows it. A reverse-charge or zero-rate code must not hide VAT that
// the supplier charged. Without a code, the full amount is an expense and no VAT is deducted.
func receiptVATMatches(current Candidate) bool {
	if current.Policy.ExpenseVAT == "" {
		return true
	}

	rate, ok := decimal(current.VAT.Rate)
	if !ok {
		return false
	}

	if rate.Sign() == 0 || buyerAccountsForVAT(current.VAT) {
		return !current.Voucher.VATStated || current.Voucher.VATMinor == 0
	}

	return current.Voucher.VATStated && danishVATFits(current.Voucher, rate)
}

// danishVATFits compares the printed VAT with the share of the total that the rate gives.
func danishVATFits(voucher Voucher, rate *big.Rat) bool {
	const percentScale = 100

	tax := new(big.Rat).Mul(big.NewRat(voucher.AmountMinor, 1), rate)
	expected, fits := roundedMinorUnits(
		tax.Quo(tax, new(big.Rat).Add(rate, big.NewRat(percentScale, 1))),
	)
	difference := voucher.VATMinor - expected

	// A supplier that rounds each receipt line can differ by one minor unit.
	if !fits || (voucher.VATMinor == 0 && expected != 0) {
		return false
	}

	return difference >= -1 && difference <= 1
}

// confirmableVAT holds a foreign reverse-charge draft when the VAT depends on whether the original
// amount or the DKK amount is rounded. Booking is final, and the readback could then not be verified.
func confirmableVAT(current Candidate, expense numina.JournalLine) bool {
	const percentScale = 100

	if current.Policy.ExpenseVAT == "" || !buyerAccountsForVAT(current.VAT) ||
		expense.Currency == localCurrency {
		return true
	}

	rate, rateOK := decimal(current.VAT.Rate)
	gross, grossOK := convertedAmount(current.Voucher.AmountMinor, expense.Rate, expense.Currency)

	if !rateOK || !grossOK {
		return false
	}

	share := rate.Quo(rate, big.NewRat(percentScale, 1))

	original, fits := roundedMinorUnits(
		new(big.Rat).Mul(share, big.NewRat(current.Voucher.AmountMinor, 1)),
	)

	fromOriginal, originalOK := convertedAmount(
		original, expense.Rate, expense.Currency,
	)
	fromDKK, dkkOK := roundedMinorUnits(new(big.Rat).Mul(share, big.NewRat(gross, 1)))

	return fits && originalOK && dkkOK && fromOriginal == fromDKK
}

func buyerAccountsForVAT(vat numina.VATCode) bool {
	return vat.Treatment == "reverse_charge" || vat.Treatment == "eu_acquisition"
}

func bookedVATSplitsMatch(
	current Candidate,
	expenseID string,
	bankNumber int,
	expected []int64,
) bool {
	for _, line := range current.Entry.Lines {
		if line.AccountID == expenseID || line.AccountNumber == bankNumber {
			continue
		}

		dkk, ok := minorUnits(line.AmountDKK)
		index := slices.Index(expected, dkk)

		if !ok || index < 0 || !vatMatches(line, current.Policy.ExpenseVAT) {
			return false
		}

		expected = slices.Delete(expected, index, index+1)
	}

	return len(expected) == 0
}

func sameRecords(before, after Candidate) bool {
	return before.Bank.ID == after.Bank.ID &&
		before.Entry.ID == after.Entry.ID && before.Attachment.ID == after.Attachment.ID
}

func confirmedBookedPayment(current Candidate) (numina.JournalLine, numina.JournalLine, bool) {
	var unconfirmed numina.JournalLine

	entry, bank, attachment := current.Entry, current.Bank, current.Attachment
	if !current.UniqueMatch || !bookedEntryMatches(current) ||
		bank.State != "reconciled" || !postedBankLink(current) {
		return unconfirmed, unconfirmed, false
	}

	verifiedVoucher := attachment.ID == current.Voucher.AttachmentID &&
		attachment.ContentSHA256 == current.Voucher.SHA256

	if attachmentAction(entry, attachment) != Book || !verifiedVoucher ||
		attachment.BookedAccountingYear == "" {
		return unconfirmed, unconfirmed, false
	}

	return bookedPaymentLines(current)
}

func bookedEntryMatches(current Candidate) bool {
	entry := current.Entry

	return entry.ID != "" && entry.State == bookedState && entry.Date == current.Bank.Date &&
		entry.ContactID != "" && entry.ContactID == current.Policy.ContactID && entry.InvoiceID == ""
}

func postedBankLink(current Candidate) bool {
	bank := current.Bank
	if bank.AccountID != current.Policy.BankAccountID || len(bank.JournalEntries) != 1 ||
		!matchPayment(bank, current.Voucher, current.Policy) {
		return false
	}

	return bank.JournalEntries[0].ID == current.Entry.ID &&
		bank.JournalEntries[0].State == bookedState
}
