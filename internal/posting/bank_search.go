package posting

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/devantler-tech/bookkeeper/internal/numina"
)

var errVoucherDate = errors.New("invalid voucher issue date")

// NuminaLedger finds the exact bank transaction and reads all the records needed by Advance.
type NuminaLedger struct {
	*numina.Ledger
}

// Current finds a unique bank transaction before reading its sole draft and the voucher.
// The search includes already booked transactions, since a second match of any state is ambiguous.
func (service NuminaLedger) Current(
	ctx context.Context,
	voucher Voucher,
	policy SupplierPolicy,
) (Candidate, error) {
	var current Candidate

	start, err := time.Parse(dayLayout, voucher.Date)
	if err != nil {
		return current, errVoucherDate
	}

	end := start.Add(policy.paymentDelay()).Format(dayLayout)

	bankLines, err := service.BankTransactions(ctx, policy.BankAccountID, voucher.Date, end)
	if err != nil {
		return current, fmt.Errorf("search Numina bank transactions: %w", err)
	}

	match, found := uniqueBank(bankLines, voucher, policy)
	if !found || len(match.JournalEntries) != 1 {
		return current, nil
	}

	current.Voucher, current.Policy = voucher, policy

	err = service.readCandidate(ctx, &current, match)
	if err != nil {
		return Candidate{}, err
	}

	current.UniqueMatch = current.Bank.AccountID == policy.BankAccountID &&
		matchPayment(
			current.Bank,
			voucher,
			policy,
		)

	return current, nil
}

func uniqueBank(
	bankLines []numina.BankTransaction,
	voucher Voucher,
	policy SupplierPolicy,
) (numina.BankTransaction, bool) {
	var match numina.BankTransaction

	for _, line := range bankLines {
		if !matchPayment(line, voucher, policy) {
			continue
		}

		if match.ID != "" {
			return match, false
		}

		match = line
	}

	return match, match.ID != ""
}

func (service NuminaLedger) readCandidate(
	ctx context.Context,
	current *Candidate,
	match numina.BankTransaction,
) error {
	var err error

	current.Attachment, err = service.Attachment(ctx, current.Voucher.AttachmentID)
	if err != nil {
		return fmt.Errorf("read Numina voucher: %w", err)
	}

	current.Years, err = service.AccountingYears(ctx)
	if err != nil {
		return fmt.Errorf("read Numina accounting periods: %w", err)
	}

	current.Entry, err = service.JournalEntry(ctx, match.JournalEntries[0].ID)
	if err != nil {
		return fmt.Errorf("read Numina journal entry: %w", err)
	}

	current.Bank, err = service.BankTransaction(ctx, match.ID)
	if err != nil {
		return fmt.Errorf("read Numina bank transaction: %w", err)
	}

	if current.Entry.State == bookedState && current.Policy.ExpenseVAT != "" {
		current.VATRate, err = service.VATRate(ctx, current.Policy.ExpenseVAT)
		if err != nil {
			return fmt.Errorf("read Numina VAT rate: %w", err)
		}
	}

	return nil
}
