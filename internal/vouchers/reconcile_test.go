package vouchers_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/bookkeeper/internal/mail"
	"github.com/devantler-tech/bookkeeper/internal/numina"
	"github.com/devantler-tech/bookkeeper/internal/posting"
	"github.com/devantler-tech/bookkeeper/internal/vouchers"
	"github.com/giraffesyo/pdf/pdftest"
)

func TestReconcileKeepsAnUnsignedReceiptOutOfNumina(t *testing.T) {
	t.Parallel()

	box, options := postingMailFixture()
	box.unverified = true
	checkNoReceiptUploaded(t, box, options)
}

func TestReconcileRefusesAnAttachmentOutsideTheSignedMessage(t *testing.T) {
	t.Parallel()

	box, options := postingMailFixture()

	const unrelatedBlob = "different-pdf-blob"

	data := receiptPDF(" different bytes")
	box.blobs[unrelatedBlob] = data
	box.messages[0].Attachments[0] = part(
		unrelatedBlob,
		"application/pdf",
		"same-name.pdf",
		len(data),
	)
	checkNoReceiptUploaded(t, box, options)
}

func checkNoReceiptUploaded(t *testing.T, box *postingBox, options vouchers.Options) {
	t.Helper()

	inbox := newInbox()
	ledger := new(postingLedger)
	ledger.bankAvailable = true

	result, err := vouchers.Reconcile(
		t.Context(),
		box,
		inbox,
		ledger,
		options,
		[]vouchers.PostingSource{testPostingSource(t)},
		true,
	)
	if err != nil || len(inbox.uploads) != 0 || result.Posted != 0 || ledger.linked != 0 {
		t.Fatalf("unverified receipt reached Numina: uploads=%d links=%d posted=%d err=%v",
			len(inbox.uploads), ledger.linked, result.Posted, err)
	}
}

func TestReconcileRetriesAVoucherWhenItsBankTransactionArrives(t *testing.T) {
	t.Parallel()

	box, opt := postingMailFixture()

	inbox := newInbox()
	ledger := new(postingLedger)
	sources := []vouchers.PostingSource{testPostingSource(t)}

	reconcile := func(apply bool) vouchers.PostingSummary {
		t.Helper()

		summary, err := vouchers.Reconcile(t.Context(), box, inbox, ledger, opt, sources, apply)
		if err != nil {
			t.Fatal(err)
		}

		return summary
	}

	preview := reconcile(false)
	checkReconcile(t, preview.Pending, ledger, 0)

	ledger.bankAvailable = true
	inbox.duplicate = true

	preview = reconcile(false)
	checkReconcile(t, preview.Eligible, ledger, 0)

	result := reconcile(true)
	checkReconcile(t, result.Posted, ledger, 1)
	result = reconcile(true)
	checkReconcile(t, result.AlreadyPosted, ledger, 1)

	box.addDocument("conflict", receiptPDF(" second document"))

	result = reconcile(true)
	checkReconcileCounts(t, result.Ambiguous, ledger, 2, 1)
}

func TestReconcileProcessesOtherVouchersWhenADraftHasNoRevision(t *testing.T) {
	t.Parallel()

	box, options := postingMailFixture()
	box.addDocument("second-purchase", receiptPDFForReference("TEST-REF-99", ""))

	inbox := newInbox()
	ledger := new(revisionLedger)
	ledger.bankAvailable = true
	sources := []vouchers.PostingSource{testPostingSource(t)}

	result, err := vouchers.Reconcile(t.Context(), box, inbox, ledger, options, sources, true)
	if !errors.Is(err, numina.ErrDraftRevisionUnavailable) ||
		result.Pending != 1 || result.Posted != 1 || len(inbox.uploads) != 2 || ledger.linked != 1 || ledger.booked != 1 {
		t.Fatalf("reconcile missing revision = %+v, uploads %d, links %d, posts %d, error %v",
			result, len(inbox.uploads), ledger.linked, ledger.booked, err)
	}
}

type revisionLedger struct {
	postingLedger

	unavailableRef string
}

func (ledger *revisionLedger) Current(
	ctx context.Context, voucher posting.Voucher, policy posting.SupplierPolicy,
) (posting.Candidate, error) {
	if ledger.unavailableRef == "" {
		ledger.unavailableRef = voucher.PaymentRef
	}

	if voucher.PaymentRef == ledger.unavailableRef {
		current := testPostingCandidate(voucher, policy)
		current.Bank.PaymentReference = voucher.PaymentRef
		current.Entry.Revision = ""

		return current, nil
	}

	current, err := ledger.postingLedger.Current(ctx, voucher, policy)
	current.Bank.PaymentReference = voucher.PaymentRef

	return current, err
}

func (ledger *revisionLedger) Attach(
	ctx context.Context,
	entry numina.JournalEntry,
	attachmentID string,
) error {
	if entry.Revision == "" {
		return numina.ErrDraftRevisionUnavailable
	}

	return ledger.postingLedger.Attach(ctx, entry, attachmentID)
}

func checkReconcile(t *testing.T, count int, ledger *postingLedger, wantWrites int) {
	t.Helper()
	checkReconcileCounts(t, count, ledger, 1, wantWrites)
}

func checkReconcileCounts(
	t *testing.T,
	count int,
	ledger *postingLedger,
	wantCount, wantWrites int,
) {
	t.Helper()

	if count != wantCount || ledger.linked != wantWrites || ledger.booked != wantWrites {
		t.Fatalf("outcomes, links, bookings = %d, %d, %d; want %d, %d, %d",
			count, ledger.linked, ledger.booked, wantCount, wantWrites, wantWrites)
	}
}

func TestReconcileHoldsOverlappingCardReceipts(t *testing.T) {
	t.Parallel()

	box, options := postingMailFixture()
	box.addDocument("different-purchase", receiptPDFForReference("TEST-REF-99", ""))

	source := testPostingSource(t)
	source.Policy.AllowCardMatch = true
	ledger := &postingLedger{bankAvailable: true, linked: 0, booked: 0}

	got, err := vouchers.Reconcile(
		t.Context(),
		box,
		newInbox(),
		ledger,
		options,
		[]vouchers.PostingSource{source},
		true,
	)
	if err != nil || got.Ambiguous != 2 || ledger.linked != 0 || ledger.booked != 0 {
		t.Fatalf("reconcile overlapping card receipts = %+v, %v, links %d, posts %d",
			got, err, ledger.linked, ledger.booked)
	}
}

func TestReconcileHoldsCardReceiptsWhenAnOlderConflictCrossesTheCutoff(t *testing.T) {
	t.Parallel()

	cutoff := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	olderDate := cutoff.AddDate(0, 0, -2)

	for _, received := range []time.Time{olderDate, cutoff} {
		t.Run(received.Format(time.DateOnly), func(t *testing.T) {
			t.Parallel()

			box, options := postingMailFixture()
			box.addDocument("older-purchase", receiptPDFForDateAndReference(
				olderDate.Format(time.DateOnly), "TEST-REF-99", "",
			))
			box.messages[0].ReceivedAt = cutoff
			box.messages[1].ReceivedAt = received
			options.Since = olderDate

			source := testPostingSource(t)
			source.Policy.AllowCardMatch = true
			ledger := &postingLedger{bankAvailable: true, linked: 0, booked: 0}
			inbox := newInbox()
			sources := []vouchers.PostingSource{source}

			checkHold := func(wantAmbiguous int) {
				t.Helper()

				got, err := vouchers.Reconcile(
					t.Context(), box, inbox, ledger, options, sources, true,
				)
				if err != nil || len(inbox.uploads) != 0 {
					t.Fatalf("reconcile at cutoff %s = %+v, uploads %d, err %v",
						options.Since, got, len(inbox.uploads), err)
				}

				checkReconcileCounts(t, got.Ambiguous, ledger, wantAmbiguous, 0)
			}

			checkHold(2)

			options.Since = cutoff

			checkHold(1)

			box.messages = box.messages[1:]

			checkHold(0)
		})
	}
}

func TestReconcileHoldsCardReceiptsNearAnUnreadReceipt(t *testing.T) {
	t.Parallel()

	const day = 24 * time.Hour

	truncated := receiptPDF("")
	truncated = truncated[:len(truncated)/2]
	otherLayout := bytes.ReplaceAll(receiptPDF(""), []byte("Reference:"), []byte("Quotation:"))

	for _, test := range []struct {
		name      string
		document  []byte
		cardMatch bool
		sameMail  bool
		apart     time.Duration
		unread    int
		posted    int
	}{
		{"unreadable receipt", truncated, true, false, 5 * day, 1, 0},
		{"another layout", otherLayout, true, false, -5 * day, 1, 0},
		{"outside the payment window", truncated, true, false, 6 * day, 1, 1},
		{"payment reference required", truncated, false, false, 0, 1, 1},
		{"invoice sent with its receipt", otherLayout, true, true, 0, 0, 1},
		{"unreadable file sent with a receipt", truncated, true, true, 0, 1, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			box, options := postingMailFixture()
			options.Since = time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)

			box.addDocument("unread", test.document)
			box.messages[1].ReceivedAt = box.messages[1].ReceivedAt.Add(test.apart)

			if test.sameMail {
				box.messages[0].Attachments = append(
					box.messages[0].Attachments, box.messages[1].Attachments...)
				box.messages = box.messages[:1]
				box.signed = test.document
			}

			checkUnreadReceipts(t, box, options, test.cardMatch, test.unread, test.posted)
		})
	}
}

func TestReconcileHoldsAReceiptWithItsRefund(t *testing.T) {
	t.Parallel()

	for _, cardMatch := range []bool{true, false} {
		for _, sameMail := range []bool{true, false} {
			t.Run(fmt.Sprintf("card %t, same mail %t", cardMatch, sameMail), func(t *testing.T) {
				t.Parallel()

				refund := receiptPDF(" Refunded")
				box, options := postingMailFixture()
				box.addDocument("refund", refund)

				if sameMail {
					box.messages[0].Attachments = append(
						box.messages[0].Attachments, box.messages[1].Attachments...)
					box.messages = box.messages[:1]
					box.signed = refund
				}

				got, uploads, _ := reconcileOneSupplier(t, box, options, cardMatch)
				if got.Ambiguous != 2 || got.Posted != 0 || uploads != 0 {
					t.Fatalf("reconcile a receipt with its refund = %+v", got)
				}
			})
		}
	}
}

func TestReconcileKeepsARefundOutOfNumina(t *testing.T) {
	t.Parallel()

	box, options := postingMailFixture()
	box.messages = nil
	box.addDocument("refund", receiptPDF(" Refunded"))

	got, uploads, _ := reconcileOneSupplier(t, box, options, true)
	if got.Ambiguous != 1 || uploads != 0 {
		t.Fatalf("reconcile a refund = %+v with %d uploads", got, uploads)
	}
}

func TestReconcileHoldsSameMailCreditNote(t *testing.T) {
	t.Parallel()

	box, options := postingMailFixture()
	addSameMailCreditNote(box, syntheticRef, "-98.00 DKK")

	source := signedAmountPostingSource(t)
	inbox, ledger := newInbox(), &postingLedger{bankAvailable: true, linked: 0, booked: 0}

	for _, apply := range []bool{false, true} {
		got, err := vouchers.Reconcile(
			t.Context(), box, inbox, ledger, options, []vouchers.PostingSource{source}, apply,
		)
		if err != nil || got.Unread != 0 || got.Ambiguous != 2 || got.Eligible != 0 ||
			len(inbox.uploads) != 0 {
			t.Fatalf(
				"reconcile matching credit note = %+v, uploads %d, err %v",
				got,
				len(inbox.uploads),
				err,
			)
		}

		checkReconcileCounts(t, got.Posted, ledger, 0, 0)
	}
}

func TestReconcileReplaysCreditNoteForADifferentPurchase(t *testing.T) {
	t.Parallel()

	box, options := postingMailFixture()
	note := addSameMailCreditNote(box, "TEST-REF-99", "-98.00 EUR")
	box.addDocument("repeated-credit-note", note)

	source := signedAmountPostingSource(t)
	source.Policy.AllowCardMatch = true
	inbox, ledger := newInbox(), &postingLedger{bankAvailable: true, linked: 0, booked: 0}

	for run, want := range []struct{ posted, alreadyPosted int }{
		{posted: 1, alreadyPosted: 0},
		{posted: 0, alreadyPosted: 1},
	} {
		inbox.duplicate = run > 0

		got, err := vouchers.Reconcile(
			t.Context(), box, inbox, ledger, options, []vouchers.PostingSource{source}, true,
		)
		if err != nil || got.Unread != 0 || got.Ambiguous != 1 ||
			got.AlreadyPosted != want.alreadyPosted ||
			len(inbox.uploads) != run+1 {
			t.Fatalf(
				"reconcile distinct credit note = %+v, uploads %d, err %v",
				got,
				len(inbox.uploads),
				err,
			)
		}

		checkReconcileCounts(t, got.Posted, ledger, want.posted, 1)
	}
}

func TestReconcileReviewsAnUnresolvedCreditNoteInTheSameMail(t *testing.T) {
	t.Parallel()

	for _, scenario := range []struct {
		name, total, extra        string
		acceptNegative, cardMatch bool
	}{
		{"signed total outside the layout, exact reference", "-98.00 DKK", "", false, false},
		{"malformed amount", "-98.0 DKK", "", true, true},
		{"unread currency", "-98.00 ?", "", true, true},
		{"two purchase references", "-98.00 DKK", "Reference: TEST-REF-99", true, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()

			box, options := postingMailFixture()
			addSameMailCreditNote(box, syntheticRef, scenario.total, scenario.extra)

			source := testPostingSource(t)
			if scenario.acceptNegative {
				source = signedAmountPostingSource(t)
			}

			source.Policy.AllowCardMatch = scenario.cardMatch
			inbox, ledger := newInbox(), &postingLedger{bankAvailable: true, linked: 0, booked: 0}

			got, err := vouchers.Reconcile(
				t.Context(), box, inbox, ledger, options, []vouchers.PostingSource{source}, true,
			)
			if err != nil || got.Unread != 1 || got.Ambiguous != 1 || len(inbox.uploads) != 0 {
				t.Fatalf(
					"reconcile unread credit note = %+v, uploads %d, err %v",
					got,
					len(inbox.uploads),
					err,
				)
			}

			checkReconcileCounts(t, got.Posted, ledger, 0, 0)
		})
	}
}

func addSameMailCreditNote(box *postingBox, ref, total string, extra ...string) []byte {
	note := receiptPDFWithTotal(
		"2026-03-01",
		ref,
		total,
		append([]string{"Credit note"}, extra...)...)
	box.addDocument("credit-note", note)
	box.messages[0].Attachments = append(
		box.messages[0].Attachments,
		box.messages[1].Attachments...)
	box.messages = box.messages[:1]
	box.signed = note

	return note
}

func reconcileOneSupplier(
	t *testing.T, box *postingBox, options vouchers.Options, cardMatch bool,
) (vouchers.PostingSummary, int, *postingLedger) {
	t.Helper()

	rule := testPostingSource(t)
	rule.Policy.AllowCardMatch = cardMatch
	inbox, books := newInbox(), new(postingLedger)
	books.bankAvailable = true

	got, err := vouchers.Reconcile(
		t.Context(), box, inbox, books, options, []vouchers.PostingSource{rule}, true,
	)
	if err != nil {
		t.Fatal(err)
	}

	return got, len(inbox.uploads), books
}

func checkUnreadReceipts(
	t *testing.T, box *postingBox, options vouchers.Options, cardMatch bool, unread, posted int,
) {
	t.Helper()

	got, uploads, books := reconcileOneSupplier(t, box, options, cardMatch)
	if got.Unread != unread || got.Ambiguous != 1-posted ||
		uploads != posted {
		t.Fatalf("reconcile near an unread receipt = %+v", got)
	}

	checkReconcileCounts(t, got.Posted, books, posted, posted)
}

func TestReconcileHoldsCardReceiptsNearAnUnverifiedReceipt(t *testing.T) {
	t.Parallel()

	for name, result := range map[string]error{"failed signature": mail.ErrUnverifiedSupplier, "no signed PDF": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			box, options := postingMailFixture()
			box.addDocument("unsigned", receiptPDFForReference("TEST-REF-99", ""))
			box.unsigned = map[string]error{"unsigned": result}

			checkUnreadReceipts(t, box, options, true, 1, 0)
		})
	}
}

func TestReconcileFailsWhenThePDFWorkerIsUnavailable(t *testing.T) {
	t.Parallel()

	box, options := postingMailFixture()
	source := testPostingSource(t)
	source.Template.UsePDFSocket(filepath.Join(t.TempDir(), "missing.sock"))

	inbox := newInbox()

	_, err := vouchers.Reconcile(t.Context(), box, inbox, new(postingLedger), options,
		[]vouchers.PostingSource{source}, true)
	if !errors.Is(err, posting.ErrReceiptWorker) || len(inbox.uploads) != 0 {
		t.Fatalf("Reconcile() error = %v, uploads %d; want an unavailable worker",
			err, len(inbox.uploads))
	}
}

func TestReconcileKeepsMailReceivedBeforeTheCutoffOutOfNumina(t *testing.T) {
	t.Parallel()

	box, options := postingMailFixture()
	options.Since = time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	box.messages[0].ReceivedAt = options.Since.Add(-time.Hour)

	inbox := newInbox()
	ledger := &postingLedger{bankAvailable: true, linked: 0, booked: 0}
	sources := []vouchers.PostingSource{testPostingSource(t)}

	got, err := vouchers.Reconcile(t.Context(), box, inbox, ledger, options, sources, true)
	if err != nil || got.Mails != 1 || got.Posted != 0 || len(inbox.uploads) != 0 ||
		ledger.booked != 0 {
		t.Fatalf("mail before cutoff was eligible: %+v, uploads %d, bookings %d, err %v",
			got, len(inbox.uploads), ledger.booked, err)
	}
}

type windowPreview struct {
	issuedOffset int
	mailOffset   time.Duration
	conflicting  bool
	repeated     bool
	unverified   bool
	ready        bool
	booked       bool
	want         vouchers.PostingSummary
	uploads      int
}

func TestReconcilePreviewReviewsUnresolvedVouchersBeforeTheyAgeOut(t *testing.T) {
	t.Parallel()

	const day = 24 * time.Hour

	var pending, ambiguous, unread, ready windowPreview

	pending.uploads = 1
	pending.want.Mails, pending.want.Pending, pending.want.PendingReview = 1, 1, 1

	youngerMail := pending
	youngerMail.mailOffset = day
	olderMail := pending
	olderMail.issuedOffset, olderMail.mailOffset = 1, day-time.Nanosecond
	youngerPending := youngerMail
	youngerPending.issuedOffset, youngerPending.want.PendingReview = 1, 0
	repeated := youngerPending
	repeated.mailOffset, repeated.repeated, repeated.want.Mails = 0, true, 2

	ambiguous.conflicting = true
	ambiguous.want.Mails, ambiguous.want.Ambiguous, ambiguous.want.AmbiguousReview = 2, 2, 2

	unread.unverified = true
	unread.want.Mails, unread.want.Unread, unread.want.UnreadReview = 1, 1, 1
	youngerUnread := unread
	youngerUnread.mailOffset, youngerUnread.want.UnreadReview = day, 0
	overlapUnread := youngerUnread
	overlapUnread.mailOffset, overlapUnread.want.Unread = -time.Nanosecond, 0

	ready.ready, ready.uploads = true, 1
	ready.want.Mails, ready.want.Eligible = 1, 1
	booked := ready
	booked.booked, booked.want.Eligible, booked.want.AlreadyPosted = true, 0, 1

	for name, test := range map[string]windowPreview{
		"unmatched at the cutoff":                      pending,
		"younger mail with an older receipt":           youngerMail,
		"older mail with a younger receipt":            olderMail,
		"younger unmatched voucher":                    youngerPending,
		"younger copy keeps the voucher in the window": repeated,
		"ambiguous documents":                          ambiguous,
		"unread receipt":                               unread,
		"younger unread receipt":                       youngerUnread,
		"unread receipt in the overlap only":           overlapUnread,
		"ready at the cutoff":                          ready,
		"confirmed booking at the cutoff":              booked,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			checkWindowPreview(t, test)
		})
	}
}

func checkWindowPreview(t *testing.T, test windowPreview) {
	t.Helper()

	cutoff := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	box, options := postingMailFixture()
	options.Since, options.ReviewBefore = cutoff, cutoff.AddDate(0, 0, 1)
	box.messages = nil
	box.unverified = test.unverified
	issued := cutoff.AddDate(0, 0, test.issuedOffset).Format(time.DateOnly)
	box.addDocument("original", receiptPDFForDateAndReference(issued, syntheticRef, ""))
	box.messages[0].ReceivedAt = cutoff.Add(test.mailOffset)

	if test.conflicting {
		box.addDocument(
			"conflict",
			receiptPDFForDateAndReference(issued, syntheticRef, " another document"),
		)
	}

	if test.repeated {
		box.addDocument("copy", box.blobs["original"])
		box.messages[1].ReceivedAt = options.ReviewBefore
	}

	existingWrites := 0
	if test.booked {
		existingWrites = 1
	}

	ledger := &postingLedger{
		bankAvailable: test.ready,
		linked:        existingWrites,
		booked:        existingWrites,
	}
	inbox := newInbox()
	sources := []vouchers.PostingSource{testPostingSource(t)}

	got, err := vouchers.Reconcile(t.Context(), box, inbox, ledger, options, sources, false)
	wantReview := test.want.PendingReview+test.want.AmbiguousReview+test.want.UnreadReview > 0

	if got != test.want || len(inbox.uploads) != test.uploads ||
		errors.Is(err, vouchers.ErrWindowReview) != wantReview || (!wantReview && err != nil) {
		t.Fatalf("preview = %+v, uploads %d, error %v; want %+v, uploads %d, review %t",
			got, len(inbox.uploads), err, test.want, test.uploads, wantReview)
	}

	checkReconcileCounts(t, got.Posted, ledger, 0, existingWrites)
}

type supplierScenario struct {
	name         string
	pdfNote      string
	counterparty string
	contactID    string
	post         bool
	uploads      int
	eligible     int
	ambiguous    int
	posted       int
}

func TestReconcileDistinguishesVouchersAndSupplierRules(t *testing.T) {
	t.Parallel()
	first := testPostingSource(t)
	cases := []supplierScenario{
		{
			name:         "same reference on distinct suppliers' receipts",
			pdfNote:      " another supplier's receipt",
			counterparty: "Other supplier",
			contactID:    "other-contact",
			post:         false,
			uploads:      2,
			eligible:     2,
			ambiguous:    0,
			posted:       0,
		},
		{
			name:    "same PDF under conflicting rules",
			pdfNote: "", counterparty: first.Policy.Counterparty, contactID: "other-contact",
			post: true, uploads: 0, eligible: 0, ambiguous: 1, posted: 0,
		},
		{
			name:    "same PDF under equivalent rules",
			pdfNote: "", counterparty: first.Policy.Counterparty, contactID: first.Policy.ContactID,
			post: true, uploads: 1, eligible: 0, ambiguous: 0, posted: 1,
		},
	}

	for _, scenario := range cases {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			checkSupplierReconciliation(t, first, scenario)
		})
	}
}

func checkSupplierReconciliation(
	t *testing.T,
	first vouchers.PostingSource,
	scenario supplierScenario,
) {
	t.Helper()

	box, options := postingMailFixture()
	box.addDocument("from-another-sender", receiptPDF(scenario.pdfNote))
	box.messages[1].From[0].Email = otherSender

	second := first
	second.Sender = otherSender
	second.Policy.Counterparty = scenario.counterparty
	second.Policy.ContactID = scenario.contactID

	ledger := new(postingLedger)
	ledger.bankAvailable = true
	inbox := newInbox()

	result, err := vouchers.Reconcile(
		t.Context(),
		box,
		inbox,
		ledger,
		options,
		[]vouchers.PostingSource{first, second},
		scenario.post,
	)
	if err != nil || len(inbox.uploads) != scenario.uploads ||
		result.Eligible != scenario.eligible || result.Ambiguous != scenario.ambiguous {
		t.Fatalf(
			"unexpected reconciliation: result %+v, uploads %d, err %v",
			result,
			len(inbox.uploads),
			err,
		)
	}

	checkReconcileCounts(t, result.Posted, ledger, scenario.posted, scenario.posted)
}

const (
	syntheticSender  = "billing@supplier.example"
	otherSender      = "receipts@other.example"
	syntheticRef     = "TEST-REF-73"
	postingCurrency  = "DKK"
	postingCredit    = "-98.00"
	bookedState      = "booked"
	supplierFolderID = "supplier"
)

type postingBox struct {
	*fakeBox

	messages   []mail.SupplierMessage
	unverified bool
	signed     []byte           // a second signed PDF in every message
	unsigned   map[string]error // messages without a verified PDF
}

func postingMailFixture() (*postingBox, vouchers.Options) {
	const boxName = "Verified supplier vouchers"

	box := &postingBox{
		fakeBox: newBox(), messages: nil, unverified: false, signed: nil, unsigned: nil,
	}
	box.folders = append(
		box.folders,
		mail.Mailbox{ID: supplierFolderID, Name: boxName, ParentID: nil, Role: nil},
	)
	box.addDocument("original", receiptPDF(""))

	return box, vouchers.Options{
		Folder:       boxName,
		Since:        firstDay(),
		Limit:        10,
		ScanSince:    time.Time{},
		ReviewBefore: time.Time{},
	}
}

func (box *postingBox) VerifiedPDFs(
	_ context.Context, message mail.SupplierMessage, _ string, _ int64,
) (map[[sha256.Size]byte]bool, error) {
	if box.unverified {
		return nil, mail.ErrUnverifiedSupplier
	}

	result, found := box.unsigned[message.ID]
	if found {
		return nil, result
	}

	return map[[sha256.Size]byte]bool{
		sha256.Sum256(box.blobs[message.ID]): true, sha256.Sum256(box.signed): true,
	}, nil
}

var errWrongFixtureFolder = errors.New("wrong test folder")

func (box *postingBox) PostingCandidates(
	_ context.Context, folder string, since time.Time, _ int,
) ([]mail.SupplierMessage, error) {
	if folder != supplierFolderID {
		return nil, errWrongFixtureFolder
	}

	var messages []mail.SupplierMessage
	for _, message := range box.messages {
		if !message.ReceivedAt.Before(since) {
			messages = append(messages, message)
		}
	}

	return messages, nil
}

func (box *postingBox) addDocument(messageID string, data []byte) {
	var message mail.SupplierMessage

	message.ID = messageID
	message.Subject = invoiceSubject
	message.ReceivedAt = time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	message.Attachments = []mail.Part{
		part(messageID, "application/pdf", "test-receipt.pdf", len(data)),
	}
	message.From = []mail.Address{{Email: syntheticSender}}
	box.blobs[messageID] = data
	box.messages = append(box.messages, message)
}

func receiptPDF(extra string) []byte {
	return receiptPDFForReference(syntheticRef, extra)
}

func receiptPDFForReference(ref, extra string) []byte {
	return receiptPDFForDateAndReference("2026-03-01", ref, extra)
}

func receiptPDFForDateAndReference(date, ref, extra string) []byte {
	return receiptPDFWithTotal(date, ref, "98.00 DKK", "Test fixture"+extra)
}

func receiptPDFWithTotal(date, ref, total string, extra ...string) []byte {
	const content = `BT
/F1 12 Tf
40 700 Td (Test Supplier) Tj
0 -18 Td (Bill to: Test Company) Tj
0 -18 Td (Reference: REFERENCE-VALUE) Tj
0 -18 Td (Issued: ISSUE-DATE) Tj
0 -18 Td (Total paid: TOTAL-VALUE) Tj
0 -18 Td (`

	contentWithValues := strings.NewReplacer(
		"REFERENCE-VALUE", ref, "ISSUE-DATE", date, "TOTAL-VALUE", total,
	).Replace(content)

	return pdftest.Build(
		1, pdftest.Catalog(2), pdftest.Pages(3),
		pdftest.Page(2, 4, "<< /Font << /F1 5 0 R >> >>"),
		pdftest.Stream("", contentWithValues+strings.Join(extra, ") Tj\n0 -18 Td (")+") Tj ET"),
		pdftest.Helvetica(),
	)
}

func testPostingSource(t *testing.T) vouchers.PostingSource {
	t.Helper()

	return postingSourceWithFields(t, testReceiptFields())
}

func signedAmountPostingSource(t *testing.T) vouchers.PostingSource {
	t.Helper()

	fields := testReceiptFields()
	fields.GrossAmount = `(?m)^Total paid: (-?[0-9.]+) [A-Z]{3}$`
	fields.Currency = `(?m)^Total paid: -?[0-9.]+ ([A-Z]{3})$`

	return postingSourceWithFields(t, fields)
}

func testReceiptFields() posting.ReceiptFields {
	return posting.ReceiptFields{
		Issuer:      `(?m)^Test Supplier$`,
		Recipient:   `(?m)^Bill to: Test Company$`,
		Reference:   `(?m)^Reference: ([A-Z0-9-]+)$`,
		IssuedDate:  `(?m)^Issued: ([0-9-]+)$`,
		GrossAmount: `(?m)^Total paid: ([0-9.]+) [A-Z]{3}$`,
		Currency:    `(?m)^Total paid: [0-9.]+ ([A-Z]{3})$`,
		DateLayout:  "2006-01-02",
		VATAmount:   "",
		SmallPrint:  "",
	}
}

func postingSourceWithFields(t *testing.T, fields posting.ReceiptFields) vouchers.PostingSource {
	t.Helper()

	template, err := posting.NewReceiptTemplate(fields)
	if err != nil {
		t.Fatal(err)
	}

	return vouchers.PostingSource{
		Sender: syntheticSender, Template: template,
		Policy: posting.SupplierPolicy{
			ContactID:      "test-contact",
			Counterparty:   "Test supplier",
			ExpenseAccount: "test-expense",
			ExpenseVAT:     "",
			BankAccountID:  "test-bank",
			MaxAmountMinor: 10_000,
			AllowCardMatch: false,
		},
	}
}

type postingLedger struct {
	bankAvailable  bool
	linked, booked int
}

func (ledger *postingLedger) Attach(_ context.Context, _ numina.JournalEntry, _ string) error {
	ledger.linked++

	return nil
}

func (ledger *postingLedger) Book(_ context.Context, _ numina.JournalEntry) error {
	ledger.booked++

	return nil
}

func (ledger *postingLedger) Current(
	_ context.Context, voucher posting.Voucher, policy posting.SupplierPolicy,
) (posting.Candidate, error) {
	var current posting.Candidate

	if !ledger.bankAvailable {
		return current, nil
	}

	current = testPostingCandidate(voucher, policy)
	if ledger.linked > 0 {
		current.Entry.Attachment = &numina.AttachmentLink{ID: voucher.AttachmentID}
		current.Attachment.JournalEntryIDs = []string{current.Entry.ID}
	}

	if ledger.booked > 0 {
		current.Entry.State = bookedState
		current.Bank.JournalEntries[0].State = bookedState
		current.Attachment.BookedAccountingYear = "2026"
	}

	return current, nil
}

func testPostingCandidate(
	voucher posting.Voucher,
	policy posting.SupplierPolicy,
) posting.Candidate {
	const (
		paymentDay = "2026-03-02"
		draft      = "draft"
	)

	var uploaded numina.Attachment

	uploaded.ID, uploaded.ContentSHA256 = voucher.AttachmentID, voucher.SHA256
	uploaded.Status, uploaded.FileCount = "processed", 1
	uploaded.Empty = new(false)
	uploaded.JournalEntryIDs = make([]string, 0)

	return posting.Candidate{
		UniqueMatch: true,
		Voucher:     voucher,
		Policy:      policy,
		Bank: numina.BankTransaction{
			ID:                  "test-bank-line",
			AccountID:           policy.BankAccountID,
			LedgerAccountNumber: 55000,
			Date:                paymentDay,
			Amount:              postingCredit,
			Currency:            postingCurrency,
			Counterparty:        policy.Counterparty,
			PaymentReference:    syntheticRef,
			State:               "reconciled",
			AgentProcessing:     new(false),
			JournalEntries:      []numina.JournalLink{{ID: "test-entry", State: draft}},
		},
		Entry: numina.JournalEntry{
			ID:         "test-entry",
			Date:       paymentDay,
			ContactID:  policy.ContactID,
			State:      draft,
			Status:     "open",
			InvoiceID:  "",
			Attachment: nil,
			Revision:   `"fixture-revision"`,
			Lines:      testPostingLines(policy.ExpenseAccount),
		},
		Attachment: uploaded,
		Years: []numina.AccountingYear{
			{Start: "2026-01-01", End: "2026-12-31", Closed: new(false)},
		},
		VAT: numina.VATCode{Code: "", Direction: "", Treatment: "", AmountBasis: "", Rate: ""},
	}
}

func testPostingLines(expenseAccount string) []numina.JournalLine {
	return []numina.JournalLine{
		{
			AccountID:     expenseAccount,
			AccountNumber: 3600,
			VATCode:       nil,
			Amount:        "98.00",
			AmountDKK:     "98.00",
			Currency:      postingCurrency,
			Rate:          "1",
		},
		{
			AccountID:     "test-ledger-bank",
			AccountNumber: 55000,
			VATCode:       nil,
			Amount:        postingCredit,
			AmountDKK:     postingCredit,
			Currency:      postingCurrency,
			Rate:          "1",
		},
	}
}
