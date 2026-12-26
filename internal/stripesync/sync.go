// Package stripesync turns Stripe's balance movements into draft journal entries in Numina. Each
// movement becomes at most one draft. What the rules cannot decide safely is counted for review.
package stripesync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/devantler-tech/bookkeeper/internal/numina"
	"github.com/devantler-tech/bookkeeper/internal/stripe"
)

const (
	day = 24 * time.Hour
	// lookback covers a missed month of runs. Older movements were handled long ago.
	lookback = 35 * day
	// payoutWait is how long after its arrival day a payout may take to reach the bank feed.
	payoutWait = 7 * day
	// alertFor is how long a review item fails the run. It is counted from the movement, because
	// nothing remembers earlier runs, so it is long enough for a few days without any.
	alertFor = 7 * day

	vatShare    = 5 // 25% on top is one fifth of the total
	draftState  = "draft"
	monthLayout = "2006-01"
)

// errWaiting reports a movement that a later run can handle.
var errWaiting = errors.New("not ready yet")

// reviewError reports a movement a person has to look at.
type reviewError struct{ since time.Time }

func (reviewError) Error() string { return "needs review" }

// Payments reads Stripe.
type Payments interface {
	Movements(ctx context.Context, since time.Time) ([]stripe.Movement, error)
	InvoiceFor(ctx context.Context, paymentIntent string) (stripe.Invoice, error)
	PDF(ctx context.Context, invoice stripe.Invoice) ([]byte, error)
}

// Books reads and drafts in Numina.
type Books interface {
	FindEntry(ctx context.Context, reference string) (numina.HeldEntry, bool, error)
	CreateDraft(ctx context.Context, entry numina.Entry) (string, error)
	AttachPDF(ctx context.Context, entryID, fileName string, data []byte) error
	StripeDeposits(
		ctx context.Context,
		amount int64,
		from, until time.Time,
	) ([]numina.BankLine, error)
	ContactByVAT(ctx context.Context, vatNumber string) (string, error)
}

// Accounts are the account numbers and VAT codes in the company's chart of accounts.
type Accounts struct {
	Balance int // the money Stripe holds
	Fees    int
	Sales   int
	EUSales int

	SalesVAT   string // 25% sales VAT
	SalesRate  string // the ID of the Stripe tax rate that is 25% Danish VAT
	EUSalesVAT string // services sold with reverse charge in the EU
	FeeVAT     string // Stripe's own services; empty leaves them for review
}

// Options are the settings of one run.
type Options struct {
	Accounts Accounts
	Since    time.Time // no earlier movement is read
	Now      time.Time
	Zone     *time.Location // the books' time zone, which decides an entry's date
}

// Summary counts what one run did. It holds no amounts or names.
type Summary struct {
	Drafted  int `json:"drafted"`
	Existing int `json:"existing"`
	Waiting  int `json:"waiting"`
	Review   int `json:"review"`
	New      int `json:"newReview"`
	Failed   int `json:"failed"`
}

type run struct {
	payments Payments
	books    Books
	opt      Options
}

// Sync drafts every movement Numina does not have yet, oldest first.
func Sync(
	ctx context.Context,
	payments Payments,
	books Books,
	opt Options,
	log *slog.Logger,
) (Summary, error) {
	var sum Summary

	since := opt.Now.Add(-lookback)
	if opt.Since.After(since) {
		since = opt.Since
	}

	movements, err := payments.Movements(ctx, since)
	if err != nil {
		return sum, fmt.Errorf("read the Stripe balance: %w", err)
	}

	job := run{payments: payments, books: books, opt: opt}

	for _, movement := range movements {
		created, err := job.one(ctx, movement)
		if ctx.Err() != nil {
			return sum, fmt.Errorf("run interrupted: %w", ctx.Err())
		}

		if sum.count(created, err, opt.Now) {
			log.Error("movement failed", "kind", movement.Kind, "error", err.Error())
		}
	}

	return sum, nil
}

// count adds the outcome of one movement and reports whether it failed.
func (s *Summary) count(created bool, err error, now time.Time) bool {
	var review reviewError

	switch {
	case errors.Is(err, errWaiting):
		s.Waiting++
	case errors.As(err, &review):
		s.Review++

		if now.Sub(review.since) < alertFor {
			s.New++
		}
	case err != nil:
		s.Failed++

		return true
	case created:
		s.Drafted++
	default:
		s.Existing++
	}

	return false
}

// one drafts a movement and reports whether it created anything.
func (r run) one(ctx context.Context, movement stripe.Movement) (bool, error) {
	reference := "stripe:" + movement.ID

	held, found, err := r.books.FindEntry(ctx, reference)
	if err != nil {
		return false, fmt.Errorf("look up the entry: %w", err)
	}

	if found {
		// An earlier run may have stopped between the draft and its document. A booked entry
		// someone deleted is also found here, and is left alone.
		if movement.Kind == stripe.Charge && held.State == draftState && !held.HasDocument {
			return false, r.attach(ctx, held.ID, movement)
		}

		return false, nil
	}

	entry, err := r.entry(ctx, movement)
	if err != nil {
		return false, err
	}

	entry.Reference = reference

	created, err := r.books.CreateDraft(ctx, entry)
	if err != nil {
		return false, fmt.Errorf("create the draft: %w", err)
	}

	if movement.Kind == stripe.Charge {
		return true, r.attach(ctx, created, movement)
	}

	return true, nil
}

func (r run) attach(ctx context.Context, entryID string, movement stripe.Movement) error {
	invoice, err := r.payments.InvoiceFor(ctx, movement.PaymentIntent)
	if err != nil {
		return fmt.Errorf("read the invoice: %w", err)
	}

	document, err := r.payments.PDF(ctx, invoice)
	if err != nil {
		return fmt.Errorf("download the invoice: %w", err)
	}

	err = r.books.AttachPDF(ctx, entryID, "stripe-"+invoice.Number+".pdf", document)
	if err != nil {
		return fmt.Errorf("attach the invoice: %w", err)
	}

	return nil
}

func (r run) entry(ctx context.Context, movement stripe.Movement) (numina.Entry, error) {
	if movement.Currency != "dkk" {
		return numina.Entry{}, reviewError{movement.Created}
	}

	switch movement.Kind {
	case stripe.Charge, stripe.Refund:
		return r.sale(ctx, movement)
	case stripe.Payout:
		return r.payout(ctx, movement)
	case stripe.Fee:
		return r.fee(movement)
	case stripe.Other:
	}

	return numina.Entry{}, reviewError{movement.Created}
}

// sale books a payment as a sale, or a refund as the same sale reversed. The invoice decides the
// VAT, so a payment that does not match its invoice is left for review.
func (r run) sale(ctx context.Context, movement stripe.Movement) (numina.Entry, error) {
	review := reviewError{movement.Created}

	invoice, err := r.payments.InvoiceFor(ctx, movement.PaymentIntent)
	if errors.Is(err, stripe.ErrNoInvoice) {
		return numina.Entry{}, review
	}

	if err != nil {
		return numina.Entry{}, fmt.Errorf("read the invoice: %w", err)
	}

	contact := ""
	if invoice.VATNumber != "" {
		contact, err = r.books.ContactByVAT(ctx, invoice.VATNumber)
		if err != nil {
			return numina.Entry{}, fmt.Errorf("look up the customer: %w", err)
		}
	}

	account, code, ok := r.saleRule(invoice, contact)
	if !ok || !matchesInvoice(movement, invoice) || !r.sameMonth(movement, invoice) {
		return numina.Entry{}, review
	}

	text := "Stripe " + invoice.Number
	lines := []numina.Line{
		{Account: account, Amount: -movement.Amount, VATCode: code},
		plain(r.opt.Accounts.Balance, movement.Amount-movement.Fee),
	}

	if movement.Kind == stripe.Refund {
		text = "Stripe refund " + invoice.Number
	}

	if movement.Fee != 0 {
		lines = append(lines, plain(r.opt.Accounts.Fees, movement.Fee))
	}

	return numina.Entry{
		Reference:  "",
		Date:       movement.Created.In(r.opt.Zone),
		Text:       text,
		ContactID:  contact,
		BankLineID: "",
		Lines:      lines,
	}, nil
}

// saleRule returns the sales account and VAT code for an invoice, and false when none is certain.
func (r run) saleRule(invoice stripe.Invoice, contact string) (int, string, bool) {
	accounts := r.opt.Accounts

	if invoice.TaxRate == accounts.SalesRate && !invoice.ReverseCharge && hasFullVAT(invoice) {
		return accounts.Sales, accounts.SalesVAT, true
	}

	// The monthly EU sales list needs the buyer's VAT number, which Numina reads from the contact.
	if invoice.ReverseCharge && invoice.Tax == 0 && abroad(invoice.VATNumber) && contact != "" {
		return accounts.EUSales, accounts.EUSalesVAT, true
	}

	return 0, "", false
}

// hasFullVAT reports 25% VAT on the whole invoice. Stripe rounds the VAT to whole øre, so a fifth
// of the total may be off by one.
func hasFullVAT(invoice stripe.Invoice) bool {
	off := invoice.Total - vatShare*invoice.Tax

	return invoice.Tax > 0 && off >= -vatShare && off <= vatShare
}

// abroad reports a VAT number from another EU country. Northern Ireland (XI) is only in the EU's
// VAT area for goods.
func abroad(vatNumber string) bool {
	number := strings.ToUpper(vatNumber)

	return number != "" && !strings.HasPrefix(number, "DK") && !strings.HasPrefix(number, "XI")
}

// sameMonth reports that a payment and its invoice fall in one month. If they do not, the VAT may
// belong to an earlier VAT period than the payment. A refund is always booked on its own day.
func (r run) sameMonth(movement stripe.Movement, invoice stripe.Invoice) bool {
	return movement.Kind == stripe.Refund ||
		movement.Created.In(r.opt.Zone).Format(monthLayout) ==
			invoice.Issued.In(r.opt.Zone).Format(monthLayout)
}

func matchesInvoice(movement stripe.Movement, invoice stripe.Invoice) bool {
	if invoice.Currency != movement.Currency || invoice.Number == "" {
		return false
	}

	if movement.Kind == stripe.Refund {
		return movement.Amount < 0 && -movement.Amount <= invoice.Total && movement.Fee == 0
	}

	return movement.Amount > movement.Fee && movement.Fee >= 0 &&
		movement.Amount == invoice.Total && movement.Amount == invoice.Paid
}

// payout uses the oldest eligible bank line only if every match points to the same account.
func (r run) payout(ctx context.Context, movement stripe.Movement) (numina.Entry, error) {
	if movement.Failed || movement.Amount >= 0 || movement.Fee != 0 || movement.Arrival.IsZero() {
		return numina.Entry{}, reviewError{movement.Created}
	}

	amount := -movement.Amount
	deadline := movement.Arrival.Add(payoutWait)

	deposits, err := r.books.StripeDeposits(ctx, amount, movement.Arrival.Add(-day), deadline)
	if err != nil {
		return numina.Entry{}, fmt.Errorf("find the bank line: %w", err)
	}

	if len(deposits) > 0 {
		deposit := deposits[0]

		for _, other := range deposits[1:] {
			if other.Account != deposit.Account {
				return numina.Entry{}, reviewError{movement.Created}
			}
		}

		return numina.Entry{
			Reference:  "",
			Date:       deposit.Date,
			Text:       "Stripe payout",
			ContactID:  "",
			BankLineID: deposit.ID,
			Lines: []numina.Line{
				plain(deposit.Account, amount),
				plain(r.opt.Accounts.Balance, -amount),
			},
		}, nil
	}

	if r.opt.Now.After(deadline) {
		return numina.Entry{}, reviewError{deadline}
	}

	return numina.Entry{}, errWaiting
}

// fee books what Stripe charges for its other services, such as subscriptions.
func (r run) fee(movement stripe.Movement) (numina.Entry, error) {
	if movement.Amount >= 0 || movement.Fee != 0 || r.opt.Accounts.FeeVAT == "" {
		return numina.Entry{}, reviewError{movement.Created}
	}

	return numina.Entry{
		Reference:  "",
		Date:       movement.Created.In(r.opt.Zone),
		Text:       "Stripe fee",
		ContactID:  "",
		BankLineID: "",
		Lines: []numina.Line{
			{
				Account: r.opt.Accounts.Fees,
				Amount:  -movement.Amount,
				VATCode: r.opt.Accounts.FeeVAT,
			},
			plain(r.opt.Accounts.Balance, movement.Amount),
		},
	}, nil
}

// plain is a line without a VAT code.
func plain(account int, amount int64) numina.Line {
	return numina.Line{Account: account, Amount: amount, VATCode: ""}
}
