package vouchers_test

import (
	"context"
	"crypto/sha256"
	"errors"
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

func TestReconcileAcceptsTheSameReferenceFromDistinctCounterparties(t *testing.T) {
	t.Parallel()

	box, options := postingMailFixture()
	box.addDocument("second-supplier", receiptPDF(" another supplier's receipt"))

	first := testPostingSource(t)
	second := first
	second.Sender = otherSender
	second.Policy.Counterparty = "Other supplier"
	second.Policy.ContactID = "other-contact"
	box.messages[1].From[0].Email = second.Sender
	ledger := new(postingLedger)
	ledger.bankAvailable = true
	inbox := newInbox()

	result, err := vouchers.Reconcile(
		t.Context(), box, inbox, ledger, options, []vouchers.PostingSource{first, second}, false,
	)
	if err != nil || result.Ambiguous != 0 || result.Eligible != 2 || len(inbox.uploads) != 2 {
		t.Fatalf("distinct suppliers must keep both receipts: result %+v, uploads %d, err %v",
			result, len(inbox.uploads), err)
	}
}

func TestReconcileHoldsTheSamePDFWithConflictingSupplierRules(t *testing.T) {
	t.Parallel()

	box, options := postingMailFixture()
	box.addDocument("duplicate", receiptPDF(""))

	first := testPostingSource(t)
	second := first
	second.Sender = otherSender
	second.Policy.ContactID = "other-contact"
	box.messages[1].From[0].Email = second.Sender
	ledger := new(postingLedger)
	ledger.bankAvailable = true
	inbox := newInbox()

	result, err := vouchers.Reconcile(
		t.Context(), box, inbox, ledger, options, []vouchers.PostingSource{first, second}, true,
	)
	if err != nil || len(inbox.uploads) != 0 || result.Ambiguous != 1 {
		t.Fatalf("conflicting rules for one PDF must defer it once: result %+v, uploads %d, err %v",
			result, len(inbox.uploads), err)
	}

	checkReconcileCounts(t, result.Ambiguous, ledger, 1, 0)
}

func TestReconcileDeduplicatesTheSamePDFUnderEquivalentRules(t *testing.T) {
	t.Parallel()

	box, options := postingMailFixture()
	box.addDocument("duplicate", receiptPDF(""))

	first := testPostingSource(t)
	second := first
	second.Sender = otherSender
	box.messages[1].From[0].Email = second.Sender
	ledger := new(postingLedger)
	ledger.bankAvailable = true
	inbox := newInbox()

	result, err := vouchers.Reconcile(
		t.Context(), box, inbox, ledger, options, []vouchers.PostingSource{first, second}, true,
	)
	if err != nil || len(inbox.uploads) != 1 || result.Ambiguous != 0 {
		t.Fatalf("equivalent rules must keep one voucher: result %+v, uploads %d, err %v",
			result, len(inbox.uploads), err)
	}

	checkReconcileCounts(t, result.Posted, ledger, 1, 1)
}

const (
	syntheticSender  = "billing@supplier.example"
	otherSender      = "receipts@other.example"
	syntheticRef     = "TEST-REF-73"
	postingCurrency  = "DKK"
	bookedState      = "booked"
	supplierFolderID = "supplier"
)

type postingBox struct {
	*fakeBox

	messages   []mail.SupplierMessage
	unverified bool
}

func postingMailFixture() (*postingBox, vouchers.Options) {
	const boxName = "Verified supplier vouchers"

	box := &postingBox{fakeBox: newBox(), messages: nil, unverified: false}
	box.folders = append(
		box.folders,
		mail.Mailbox{ID: supplierFolderID, Name: boxName, ParentID: nil, Role: nil},
	)
	box.addDocument("original", receiptPDF(""))

	return box, vouchers.Options{Folder: boxName, Since: firstDay(), Limit: 10}
}

func (box *postingBox) VerifiedPDFs(
	_ context.Context, message mail.SupplierMessage, _ string, _ int64,
) (map[[sha256.Size]byte]bool, error) {
	if box.unverified {
		return nil, mail.ErrUnverifiedSupplier
	}

	return map[[sha256.Size]byte]bool{sha256.Sum256(box.blobs[message.ID]): true}, nil
}

var errWrongFixtureFolder = errors.New("wrong test folder")

func (box *postingBox) PostingCandidates(
	_ context.Context, folder string, _ time.Time, _ int,
) ([]mail.SupplierMessage, error) {
	if folder != supplierFolderID {
		return nil, errWrongFixtureFolder
	}

	return box.messages, nil
}

func (box *postingBox) addDocument(messageID string, data []byte) {
	var message mail.SupplierMessage

	message.ID = messageID
	message.Subject = invoiceSubject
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
	const content = `BT
/F1 12 Tf
40 700 Td (Test Supplier) Tj
0 -18 Td (Bill to: Test Company) Tj
0 -18 Td (Reference: REFERENCE-VALUE) Tj
0 -18 Td (Issued: 2026-03-01) Tj
0 -18 Td (Total paid: 98.00 DKK) Tj
0 -18 Td (Test fixture`

	return pdftest.Build(
		1, pdftest.Catalog(2), pdftest.Pages(3),
		pdftest.Page(2, 4, "<< /Font << /F1 5 0 R >> >>"),
		pdftest.Stream("", strings.Replace(content, "REFERENCE-VALUE", ref, 1)+extra+") Tj ET"),
		pdftest.Helvetica(),
	)
}

func testPostingSource(t *testing.T) vouchers.PostingSource {
	t.Helper()

	template, err := posting.NewReceiptTemplate(posting.ReceiptFields{
		Issuer:      `(?m)^Test Supplier$`,
		Recipient:   `(?m)^Bill to: Test Company$`,
		Reference:   `(?m)^Reference: ([A-Z0-9-]+)$`,
		IssuedDate:  `(?m)^Issued: ([0-9-]+)$`,
		GrossAmount: `(?m)^Total paid: ([0-9.]+) [A-Z]{3}$`,
		Currency:    `(?m)^Total paid: [0-9.]+ ([A-Z]{3})$`,
		DateLayout:  "2006-01-02",
	})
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
			Amount:              "-98.00",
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
	}
}

func testPostingLines(expenseAccount string) []numina.JournalLine {
	return []numina.JournalLine{
		{
			AccountID:     expenseAccount,
			AccountNumber: 3600,
			VATCode:       nil,
			Amount:        "98.00",
			Currency:      postingCurrency,
			Rate:          "1",
		},
		{
			AccountID:     "test-ledger-bank",
			AccountNumber: 55000,
			VATCode:       nil,
			Amount:        "-98.00",
			Currency:      postingCurrency,
			Rate:          "1",
		},
	}
}
