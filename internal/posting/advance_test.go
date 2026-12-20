package posting_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/devantler-tech/bookkeeper/internal/numina"
	"github.com/devantler-tech/bookkeeper/internal/posting"
)

var errLostResponse = errors.New("synthetic transport failure")

func TestAdvanceAttachesBeforeTheDraftIsReadyToBook(t *testing.T) {
	t.Parallel()

	ledger := fakeLedger{
		current: candidate(), lookups: 0, links: 0, books: 0,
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
		current:   candidate(),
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
		current:   candidate(),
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

func TestAdvanceRejectsMismatchedBookingReadback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		change func(*posting.Candidate)
	}{
		{
			"different supplier",
			func(c *posting.Candidate) { c.Entry.ContactID = "changed-contact" },
		},
		{"different date", func(c *posting.Candidate) { c.Entry.Date = "2026-03-04" }},
		{"invoice linked", func(c *posting.Candidate) { c.Entry.InvoiceID = "different-invoice" }},
		{
			"different expense account",
			func(c *posting.Candidate) { c.Entry.Lines[0].AccountID = "changed-expense" },
		},
		{"different bank credit", func(c *posting.Candidate) { c.Entry.Lines[1].Amount = "-1.00" }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ledger := fakeLedger{
				current: candidate(), lookups: 0, links: 0, books: 0, afterLink: nil,
				afterBook: test.change, bookError: nil,
			}

			got, err := posting.Advance(
				t.Context(),
				&ledger,
				ledger.current.Voucher,
				ledger.current.Policy,
			)
			if err == nil || got != posting.Deferred || ledger.books != 1 {
				t.Fatalf(
					"Advance() = %v, %v, books %d; want one write and an unconfirmed outcome",
					got,
					err,
					ledger.books,
				)
			}
		})
	}
}

func TestAdvanceConfirmsBookingAfterVATSplit(t *testing.T) {
	t.Parallel()

	ledger := fakeLedger{
		current: candidate(), lookups: 0, links: 0, books: 0, afterLink: nil, bookError: nil,
		afterBook: func(current *posting.Candidate) {
			current.Entry.Lines[0].Amount = "98.75"
			vat := numina.JournalLine{
				AccountID: "test-vat", AccountNumber: 6900, Amount: "24.69",
				Currency: dkk, Rate: "1", VATCode: new("I25"),
			}
			current.Entry.Lines = append([]numina.JournalLine{vat}, current.Entry.Lines...)
		},
	}
	advanceAndCheck(t, &ledger, posting.Posted, 1)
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

	if ledger.afterBook != nil {
		ledger.current.Entry.Lines = slices.Clone(ledger.current.Entry.Lines)
		ledger.afterBook(&ledger.current)
	}

	return ledger.bookError
}
