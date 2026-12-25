package posting_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/devantler-tech/bookkeeper/internal/numina"
	"github.com/devantler-tech/bookkeeper/internal/posting"
)

const oneOre = "0.01"

var errLostResponse = errors.New("synthetic transport failure")

func TestAdvanceAttachesBeforeTheDraftIsReadyToBook(t *testing.T) {
	t.Parallel()

	ledger := fakeLedger{
		current: untaxedCandidate(), lookups: 0, links: 0, books: 0,
		afterLink: nil, afterBook: nil, bookError: nil,
	}
	ledger.current.Entry.Lines[0].AccountID = ""

	advanceAndCheck(t, &ledger, posting.Attached, 0)
	advanceAndCheck(t, &ledger, posting.Deferred, 0)

	ledger.current.Entry.Lines[0].AccountID = ledger.current.Policy.ExpenseAccount

	advanceAndCheck(t, &ledger, posting.Posted, 1)
}

func advanceAndCheck(t *testing.T, ledger *fakeLedger, want posting.Outcome, books int) {
	t.Helper()

	result, err := posting.Advance(
		t.Context(),
		ledger,
		ledger.current.Voucher,
		ledger.current.Policy,
	)
	if err != nil || result != want || ledger.links != 1 || ledger.books != books {
		t.Fatalf(
			"outcome %v, links %d, posts %d, error %v; want outcome %v, one link, and %d posts",
			result, ledger.links, ledger.books, err, want, books,
		)
	}
}

func TestAdvanceVerifiesAttachmentAndPosting(t *testing.T) {
	t.Parallel()

	ledger := fakeLedger{
		current:   untaxedCandidate(),
		lookups:   0,
		links:     0,
		books:     0,
		afterLink: nil,
		afterBook: nil,
		bookError: nil,
	}

	got, err := posting.Advance(t.Context(), &ledger, ledger.current.Voucher, ledger.current.Policy)
	if err != nil || got != posting.Posted {
		t.Fatalf("Advance() = %v, %v; want Posted", got, err)
	}

	if ledger.lookups != 3 || ledger.links != 1 || ledger.books != 1 {
		t.Fatalf(
			"lookups, links, books = %d, %d, %d; want 3, 1, 1",
			ledger.lookups,
			ledger.links,
			ledger.books,
		)
	}

	got, err = posting.Advance(t.Context(), &ledger, ledger.current.Voucher, ledger.current.Policy)
	if err != nil || got != posting.AlreadyPosted || ledger.links != 1 || ledger.books != 1 {
		t.Fatalf(
			"repeat Advance() = %v, %v, links %d, books %d",
			got,
			err,
			ledger.links,
			ledger.books,
		)
	}
}

func TestAdvanceDoesNotBookWhenLedgerChangedAfterLink(t *testing.T) {
	t.Parallel()

	ledger := fakeLedger{
		current: candidate(), lookups: 0, links: 0, books: 0, afterBook: nil, bookError: nil,
		afterLink: func(current *posting.Candidate) { current.Years[0].Closed = new(true) },
	}

	got, err := posting.Advance(t.Context(), &ledger, ledger.current.Voucher, ledger.current.Policy)
	if err != nil || got != posting.Attached || ledger.links != 1 || ledger.books != 0 {
		t.Fatalf("Advance() = %v, %v, links %d, books %d", got, err, ledger.links, ledger.books)
	}
}

func TestAdvanceRecoversLostPostingResponseByReadback(t *testing.T) {
	t.Parallel()

	ledger := fakeLedger{
		current:   untaxedCandidate(),
		lookups:   0,
		links:     0,
		books:     0,
		afterLink: nil,
		afterBook: nil,
		bookError: errLostResponse,
	}

	got, err := posting.Advance(t.Context(), &ledger, ledger.current.Voucher, ledger.current.Policy)
	if err != nil || got != posting.Posted || ledger.books != 1 {
		t.Fatalf("Advance() = %v, %v, books %d", got, err, ledger.books)
	}
}

func TestAdvanceConfirmsBookingAfterVATSplit(t *testing.T) {
	t.Parallel()

	checkSuccessfulBooking(t, candidate(), addDomesticVATSplit)
}

func addDomesticVATSplit(current *posting.Candidate) {
	expense := &current.Entry.Lines[0]
	expense.Amount, expense.AmountDKK, expense.VATCode = "98.75", "98.75", nil
	vat := numina.JournalLine{
		AccountID: "test-vat", AccountNumber: 6900, Amount: "24.69", AmountDKK: "24.69",
		Currency: dkk, Rate: "1", VATCode: new(current.Policy.ExpenseVAT),
	}
	current.Entry.Lines = append(current.Entry.Lines, vat)
}

func TestAdvanceConfirmsBookingWithZeroRateVATCode(t *testing.T) {
	t.Parallel()

	zeroRate := candidate()
	zeroRate.Policy.ExpenseVAT = "Z0"
	zeroRate.Voucher.VATMinor = 0
	zeroRate.VAT = purchaseVAT("Z0", "standard", "gross", "0")
	zeroRate.Entry.Lines[0].VATCode = new(zeroRate.Policy.ExpenseVAT)

	checkSuccessfulBooking(t, zeroRate, nil)
}

func TestAdvanceConfirmsDomesticVATThatRoundsToZero(t *testing.T) {
	t.Parallel()

	const tinyDebit, tinyCredit = "0.02", "-0.02"

	tiny := candidate()
	tiny.Voucher.AmountMinor, tiny.Voucher.VATMinor = 2, 0
	tiny.Entry.Lines[0].Amount, tiny.Entry.Lines[0].AmountDKK = tinyDebit, tinyDebit
	tiny.Entry.Lines[1].Amount, tiny.Entry.Lines[1].AmountDKK = tinyCredit, tinyCredit
	tiny.Bank.Amount = tinyCredit

	checkSuccessfulBooking(t, tiny, nil)
}

func TestAdvanceConfirmsForeignBookingWithBalancedVATEntries(t *testing.T) {
	t.Parallel()

	checkSuccessfulBooking(t, reverseChargeCandidate(), addReverseChargeVATSplit)
}

func TestAdvanceRejectsForeignBookingWithWrongVATEntries(t *testing.T) {
	t.Parallel()

	checkMismatchedBookingReadbacks(t, reverseChargeCandidate, []bookedReadbackCase{
		{"offsetting VAT at the wrong rate", func(current *posting.Candidate) {
			addReverseChargeVATSplit(current)
			current.Entry.Lines[2].Amount, current.Entry.Lines[2].AmountDKK = oneOre, "0.06"
			current.Entry.Lines[3].Amount, current.Entry.Lines[3].AmountDKK = "-0.01", "-0.06"
		}},
	})
}

func TestAdvanceRejectsForeignBookedExpenseWithWrongConversion(t *testing.T) {
	t.Parallel()

	checkMismatchedBookingReadbacks(t, foreignCandidate, []bookedReadbackCase{
		{"reported conversion disagrees with the rate", func(current *posting.Candidate) {
			current.Entry.Lines[0].AmountDKK = grossDKK
			current.Entry.Lines[0].Rate = "7"
		}},
	})
}

func TestAdvanceConfirmsRoundedForeignBookedExpense(t *testing.T) {
	t.Parallel()

	checkSuccessfulBooking(t, foreignCandidate(), func(current *posting.Candidate) {
		current.Entry.Lines[0].AmountDKK = grossDKK
	})
}

func reverseChargeCandidate() posting.Candidate {
	foreign := foreignCandidate()
	foreign.Policy.ExpenseVAT = "R25"
	foreign.VAT = purchaseVAT("R25", "reverse_charge", "net", "25")
	foreign.Entry.Lines[0].VATCode = new(foreign.Policy.ExpenseVAT)

	return foreign
}

func foreignCandidate() posting.Candidate {
	foreign := untaxedCandidate()
	foreign.Voucher.Currency = usd
	foreign.Voucher.AmountMinor = 2000
	foreign.Voucher.VATMinor, foreign.Voucher.VATStated = 0, false
	foreign.Entry.Lines[0].Amount = "20.00"
	foreign.Entry.Lines[0].Currency = usd
	foreign.Entry.Lines[0].Rate = "6.1718"

	return foreign
}

func TestForeignReverseChargeIsReadyWhenRoundingAgrees(t *testing.T) {
	t.Parallel()

	swedish := reverseChargeCandidate()
	swedish.Policy.MaxAmountMinor = 100_000
	swedish.Voucher.AmountMinor, swedish.Voucher.Currency = 10001, sek
	swedish.Entry.Lines[0].Amount, swedish.Entry.Lines[0].Currency = "100.01", sek
	swedish.Entry.Lines[0].Rate = "0.65"
	swedish.Bank.Amount, swedish.Entry.Lines[1].Amount = "-65.01", "-65.01"
	linkAttachment(&swedish)

	if got := posting.NextAction(swedish); got != posting.Book {
		t.Fatalf("NextAction() = %v, want %v", got, posting.Book)
	}
}

func TestAdvanceConfirmsAnEarlierBookingAtAnUnusualRate(t *testing.T) {
	t.Parallel()

	const credit = "-200.00"

	earlier := foreignCandidate()
	linkAttachment(&earlier)
	earlier.Policy.MaxAmountMinor = 100_000
	earlier.Bank.Amount = credit
	earlier.Entry.Lines[0].Rate, earlier.Entry.Lines[0].AmountDKK = "10", "200.00"
	earlier.Entry.Lines[1].Amount, earlier.Entry.Lines[1].AmountDKK = credit, credit
	earlier.Entry.State = booked
	earlier.Bank.JournalEntries[0].State = booked
	earlier.Attachment.BookedAccountingYear = "2026"

	ledger := fakeLedger{
		current: earlier, lookups: 0, links: 1, books: 0,
		afterLink: nil, afterBook: nil, bookError: nil,
	}

	advanceAndCheck(t, &ledger, posting.AlreadyPosted, 0)
}

func addReverseChargeVATSplit(current *posting.Candidate) {
	current.Entry.Lines[0].AmountDKK = grossDKK
	code := new(current.Policy.ExpenseVAT)
	rate := current.Entry.Lines[0].Rate
	current.Entry.Lines = append(current.Entry.Lines,
		numina.JournalLine{
			AccountID: "test-vat-input", AccountNumber: 6900,
			Amount: "5.00", AmountDKK: "30.86", Currency: usd, Rate: rate, VATCode: code,
		},
		numina.JournalLine{
			AccountID: "test-vat-output", AccountNumber: 6901,
			Amount: "-5.00", AmountDKK: "-30.86", Currency: usd, Rate: rate, VATCode: code,
		},
	)
}

func checkSuccessfulBooking(
	t *testing.T, current posting.Candidate, addVAT func(*posting.Candidate),
) {
	t.Helper()

	ledger := fakeLedger{
		current: current, lookups: 0, links: 0, books: 0, afterLink: nil,
		afterBook: addVAT, bookError: nil,
	}

	advanceAndCheck(t, &ledger, posting.Posted, 1)
	advanceAndCheck(t, &ledger, posting.AlreadyPosted, 1)
}

func untaxedCandidate() posting.Candidate {
	var noVAT numina.VATCode

	current := candidate()
	current.Policy.ExpenseVAT = ""
	current.Entry.Lines[0].VATCode = nil
	current.VAT = noVAT

	return current
}

type bookedReadbackCase struct {
	name   string
	change func(*posting.Candidate)
}

func TestAdvanceRejectsMismatchedBookingReadback(t *testing.T) {
	t.Parallel()

	checkMismatchedBookingReadbacks(t, untaxedCandidate, []bookedReadbackCase{
		{
			"different supplier",
			func(c *posting.Candidate) { c.Entry.ContactID = "changed-contact" },
		},
		{"different date", func(c *posting.Candidate) { c.Entry.Date = "2026-03-04" }},
		{"invoice linked", func(c *posting.Candidate) { c.Entry.InvoiceID = "different-invoice" }},
		{"different expense account", func(c *posting.Candidate) {
			c.Entry.Lines[0].AccountID = "changed-expense"
		}},
		{"different bank credit", func(c *posting.Candidate) { c.Entry.Lines[1].Amount = "-1.00" }},
		{"unbalanced ledger", func(c *posting.Candidate) {
			c.Entry.Lines[0].Amount = "0.01"
			c.Entry.Lines[0].AmountDKK = "0.01"
		}},
		{"missing DKK readback", func(c *posting.Candidate) {
			c.Entry.Lines[0].AmountDKK = ""
		}},
		{"inconsistent DKK bank line", func(c *posting.Candidate) {
			c.Entry.Lines[1].AmountDKK = "-123.45"
		}},
	})
}

func TestAdvanceRequiresEvidenceOfBookedVAT(t *testing.T) {
	t.Parallel()

	checkMismatchedBookingReadbacks(t, candidate, []bookedReadbackCase{
		{"configured VAT missing on a balanced entry", func(c *posting.Candidate) {
			c.Entry.Lines[0].VATCode = nil
		}},
		{"configured VAT only on the unsplit expense", func(*posting.Candidate) {}},
		{"balanced domestic VAT below the configured rate", func(c *posting.Candidate) {
			addDomesticVATSplit(c)
			c.Entry.Lines[0].Amount, c.Entry.Lines[0].AmountDKK = "123.43", "123.43"
			c.Entry.Lines[2].Amount, c.Entry.Lines[2].AmountDKK = oneOre, oneOre
		}},
		{"another VAT code on the tax line", func(c *posting.Candidate) {
			addDomesticVATSplit(c)
			c.Entry.Lines[2].VATCode = new("other-vat")
		}},
		{"unclassified tax line", func(c *posting.Candidate) {
			addDomesticVATSplit(c)
			c.Entry.Lines[2].VATCode = nil
		}},
		{"company rate missing", func(c *posting.Candidate) {
			addDomesticVATSplit(c)
			c.VAT.Rate = ""
		}},
		{"unsupported VAT treatment", func(c *posting.Candidate) {
			addDomesticVATSplit(c)
			c.VAT.Treatment = "partial_deduction"
		}},
		{"duplicate bank credit in a balanced ledger", func(c *posting.Candidate) {
			addDomesticVATSplit(c)
			c.Entry.Lines = append(c.Entry.Lines, c.Entry.Lines[1], numina.JournalLine{
				AccountID: "test-vat", AccountNumber: 6900, Amount: grossDKK, AmountDKK: grossDKK,
				Currency: dkk, Rate: "1", VATCode: new(c.Policy.ExpenseVAT),
			})
		}},
	})
}

func TestAdvanceHoldsUnsupportedVATBeforeBooking(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*posting.Candidate){
		"code missing or defined twice": func(c *posting.Candidate) { c.VAT = purchaseVAT("", "", "", "") },
		"sales code":                    func(c *posting.Candidate) { c.VAT.Direction = "sale" },
		"partial deduction":             func(c *posting.Candidate) { c.VAT.Treatment = "partial_deduction" },
		"unknown treatment":             func(c *posting.Candidate) { c.VAT.Treatment = "" },
		"standard VAT on a net amount":  func(c *posting.Candidate) { c.VAT.AmountBasis = "net" },
		"standard VAT in a foreign currency": func(c *posting.Candidate) {
			*c = reverseChargeCandidate()
			c.VAT.Treatment, c.VAT.AmountBasis = "standard", "gross"
		},
		"rate missing": func(c *posting.Candidate) { c.VAT.Rate = "" },
		"reverse charge that rounds two ways": func(c *posting.Candidate) {
			*c = reverseChargeCandidate()
			c.Voucher.AmountMinor = 1999
			c.Bank.Amount, c.Entry.Lines[1].Amount = "-123.37", "-123.37"
			c.Entry.Lines[0].Amount = "19.99"
		},
		"reverse charge whose DKK amounts round apart": func(c *posting.Candidate) {
			*c = reverseChargeCandidate()
			c.Voucher.AmountMinor = 400
			c.Bank.Amount, c.Entry.Lines[1].Amount = "-24.70", "-24.70"
			c.Entry.Lines[0].Amount, c.Entry.Lines[0].Rate = "4.00", "6.1744"
		},
		"foreign VAT charged under reverse charge": func(c *posting.Candidate) {
			*c = reverseChargeCandidate()
			c.Voucher.VATMinor, c.Voucher.VATStated = 400, true
		},
		"VAT charged under a zero rate": func(c *posting.Candidate) { c.VAT.Rate = "0" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			current := candidate()
			change(&current)

			if posting.ReadyToPost(current) {
				t.Fatal("a draft with unsupported VAT was reported as ready")
			}

			ledger := fakeLedger{
				current: current, lookups: 0, links: 0, books: 0,
				afterLink: nil, afterBook: nil, bookError: nil,
			}

			advanceAndCheck(t, &ledger, posting.Attached, 0)
			advanceAndCheck(t, &ledger, posting.Deferred, 0)
		})
	}
}

func checkMismatchedBookingReadbacks(
	t *testing.T,
	initial func() posting.Candidate,
	tests []bookedReadbackCase,
) {
	t.Helper()

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			checkMismatchedBookingReadback(t, initial(), test.change)
		})
	}
}

func checkMismatchedBookingReadback(
	t *testing.T,
	initial posting.Candidate,
	change func(*posting.Candidate),
) {
	t.Helper()

	ledger := fakeLedger{
		current: initial, lookups: 0, links: 0, books: 0, afterLink: nil,
		afterBook: change, bookError: nil,
	}
	voucher, policy := ledger.current.Voucher, ledger.current.Policy

	got, err := posting.Advance(t.Context(), &ledger, voucher, policy)
	if err == nil || got != posting.Deferred || ledger.books != 1 {
		t.Fatalf(
			"first Advance() = %v, %v, books %d; want one write and an unconfirmed outcome",
			got, err, ledger.books,
		)
	}

	got, err = posting.Advance(t.Context(), &ledger, voucher, policy)
	if err != nil || got != posting.Deferred || ledger.links != 1 || ledger.books != 1 {
		t.Fatalf(
			"repeat Advance() = %v, %v, links %d, books %d; want review without another write",
			got, err, ledger.links, ledger.books,
		)
	}
}

func TestAdvanceDefersWhenNuminaRefusesAStaleBookingRevision(t *testing.T) {
	t.Parallel()

	ledger := fakeLedger{
		current:   candidate(),
		lookups:   0,
		links:     0,
		books:     0,
		afterLink: nil,
		afterBook: nil,
		bookError: numina.ErrDraftChanged,
	}

	got, err := posting.Advance(t.Context(), &ledger, ledger.current.Voucher, ledger.current.Policy)
	if err != nil || got != posting.Deferred || ledger.books != 0 ||
		ledger.current.Entry.State != draftState {
		t.Fatalf(
			"Advance() = %v, %v, bookings %d; want Deferred with no booking",
			got,
			err,
			ledger.books,
		)
	}
}

type fakeLedger struct {
	current   posting.Candidate
	lookups   int
	links     int
	books     int
	afterLink func(*posting.Candidate)
	afterBook func(*posting.Candidate)
	bookError error
}

func (ledger *fakeLedger) Current(
	_ context.Context, _ posting.Voucher, _ posting.SupplierPolicy,
) (posting.Candidate, error) {
	ledger.lookups++

	return ledger.current, nil
}

func (ledger *fakeLedger) Attach(
	_ context.Context,
	entry numina.JournalEntry,
	attachmentID string,
) error {
	if entry.ID != ledger.current.Entry.ID || attachmentID != ledger.current.Attachment.ID ||
		entry.Revision != ledger.current.Entry.Revision {
		return errLostResponse
	}

	ledger.links++
	linkAttachment(&ledger.current)
	ledger.current.Entry.Revision = `"fixture-revision-after-attach"`

	if ledger.afterLink != nil {
		ledger.afterLink(&ledger.current)
	}

	return nil
}

func (ledger *fakeLedger) Book(_ context.Context, entry numina.JournalEntry) error {
	if entry.ID != ledger.current.Entry.ID || entry.Revision != ledger.current.Entry.Revision ||
		errors.Is(ledger.bookError, numina.ErrDraftChanged) {
		return numina.ErrDraftChanged
	}

	ledger.books++
	ledger.current.Entry.State = booked
	ledger.current.Bank.JournalEntries[0].State = booked
	ledger.current.Attachment.BookedAccountingYear = "2026"

	ledger.current.Entry.Lines = slices.Clone(ledger.current.Entry.Lines)
	for i := range ledger.current.Entry.Lines {
		line := &ledger.current.Entry.Lines[i]
		line.AmountDKK = line.Amount
	}

	if ledger.afterBook != nil {
		ledger.afterBook(&ledger.current)
	}

	return ledger.bookError
}
