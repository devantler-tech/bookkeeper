package posting

import (
	"context"
	"errors"
	"fmt"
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
	case posted(current):
		return AlreadyPosted, nil
	case action == Attach:
		return attachThenBook(ctx, ledger, current)
	case action == Book:
		return bookAndConfirm(ctx, ledger, current)
	default:
		return Deferred, nil
	}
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
	case sameRecords(before, after) && posted(after) && matchesBookedJournal(before, after):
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

	return matchesBookedLines(before, after)
}

// Booking splits VAT into separate ledger lines. The expense and bank accounts
// remain identifiable, and the bank credit still has the full payment amount.
func matchesBookedLines(before, after Candidate) bool {
	bankCredit, beforeOK := minorUnits(before.Bank.Amount)
	confirmedCredit, afterOK := minorUnits(after.Bank.Amount)

	if !beforeOK || !afterOK || confirmedCredit != bankCredit {
		return false
	}

	expense, credit := paymentLines(before.Entry, before.Bank.LedgerAccountNumber)
	matchesExpense := slices.ContainsFunc(after.Entry.Lines, func(line numina.JournalLine) bool {
		return line.AccountID == expense.AccountID && line.AccountNumber == expense.AccountNumber &&
			line.Currency == expense.Currency
	})
	matchesCredit := slices.ContainsFunc(after.Entry.Lines, func(line numina.JournalLine) bool {
		return line.AccountID == credit.AccountID && line.AccountNumber == credit.AccountNumber &&
			lineMatches(line, bankCredit, localCurrency, "") && localRate(line.Rate)
	})

	return matchesExpense && matchesCredit
}

func sameRecords(before, after Candidate) bool {
	return before.Bank.ID == after.Bank.ID &&
		before.Entry.ID == after.Entry.ID && before.Attachment.ID == after.Attachment.ID
}

func posted(current Candidate) bool {
	entry, bank, attachment := current.Entry, current.Bank, current.Attachment
	if !current.UniqueMatch || entry.ID == "" || entry.State != "booked" ||
		bank.State != "reconciled" || !postedBankLink(current) {
		return false
	}

	verifiedVoucher := attachment.ID == current.Voucher.AttachmentID &&
		attachment.ContentSHA256 == current.Voucher.SHA256

	return attachmentAction(entry, attachment) == Book && verifiedVoucher &&
		attachment.BookedAccountingYear != ""
}

func postedBankLink(current Candidate) bool {
	bank := current.Bank
	if bank.AccountID != current.Policy.BankAccountID || len(bank.JournalEntries) != 1 ||
		!matchPayment(bank, current.Voucher, current.Policy) {
		return false
	}

	return bank.JournalEntries[0].ID == current.Entry.ID && bank.JournalEntries[0].State == "booked"
}
