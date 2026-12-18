package posting_test

import (
	"context"
	"errors"
	"testing"

	"github.com/devantler-tech/bookkeeper/internal/numina"
	"github.com/devantler-tech/bookkeeper/internal/posting"
)

var errLostResponse = errors.New("synthetic transport failure")

func TestAdvanceAttachesBeforeTheDraftIsReadyToBook(t *testing.T) {
	t.Parallel()

	ledger := fakeLedger{
		current: candidate(), lookups: 0, links: 0, books: 0, afterLink: nil, bookError: nil,
	}
	ledger.current.Entry.Lines[0].AccountID = ""

	advanceAndCheck(t, &ledger, posting.Attached, 1, 0)
	advanceAndCheck(t, &ledger, posting.Deferred, 1, 0)

	ledger.current.Entry.Lines[0].AccountID = ledger.current.Policy.ExpenseAccount

	advanceAndCheck(t, &ledger, posting.Posted, 1, 1)
}

func advanceAndCheck(t *testing.T, ledger *fakeLedger, want posting.Outcome, links, books int) {
	t.Helper()

	result, err := posting.Advance(
		t.Context(),
		ledger,
		ledger.current.Voucher,
		ledger.current.Policy,
	)
	if err != nil || result != want || ledger.links != links || ledger.books != books {
		t.Fatalf(
			"outcome %v, links %d, posts %d, error %v; want outcome %v, links %d, posts %d",
			result, ledger.links, ledger.books, err, want, links, books,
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
		current: candidate(), lookups: 0, links: 0, books: 0, bookError: nil,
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
		bookError: errLostResponse,
	}

	got, err := posting.Advance(t.Context(), &ledger, ledger.current.Voucher, ledger.current.Policy)
	if err != nil || got != posting.Posted || ledger.books != 1 {
		t.Fatalf("Advance() = %v, %v, books %d", got, err, ledger.books)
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

	return ledger.bookError
}
