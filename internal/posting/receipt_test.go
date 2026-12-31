package posting_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devantler-tech/bookkeeper/internal/posting"
	"github.com/giraffesyo/pdf/pdftest"
)

const receiptPDFFields = `1 0 0 1 40 680 Tm (Bill to: Test Company 001) Tj
0 -18 Td (Reference: SYNTHETIC-4812) Tj
0 -18 Td (Issued: 2026-03-01) Tj
0 -18 Td (Total paid: 1,000.00 DKK) Tj
ET`

// paidReceipt is a complete receipt that tests add one more line to.
const paidReceipt = "Synthetic Vendor\nBill to: Test Company 001\n" +
	"Reference: SYNTHETIC-4812\nIssued: 2026-03-01\nTotal paid: 123.44 DKK\n"

func TestReceiptTemplateRequiresUniquePurchaseFacts(t *testing.T) {
	t.Parallel()

	template := receiptTemplate(t)

	const invoice = "Synthetic Vendor\nBill to: Test Company 001\n" +
		"Reference: SYNTHETIC-4812\nIssued: 2026-03-01\nTotal paid: 123,44 DKK"

	voucher, ok := template.ReadText(invoice)
	if !ok || voucher.PaymentRef != paymentRef || voucher.Date != "2026-03-01" ||
		voucher.Currency != dkk || voucher.AmountMinor != 12344 {
		t.Fatal("expected the exact receipt facts")
	}

	rejected := []string{
		strings.Replace(invoice, "Test Company 001", "Other Company 002", 1),
		strings.Replace(invoice, "Synthetic Vendor", "Unknown seller", 1),
		strings.Replace(invoice, "123,44", "1.234", 1),
		strings.Replace(invoice, "123,44", "1,234", 1),
		strings.Replace(invoice, "123,44", "12,34.56", 1),
		strings.Replace(invoice, "123,44", "12.34,56", 1),
		strings.Replace(invoice, "123,44", "1,234.5", 1),
		strings.Replace(invoice, "123,44", "123,456,789,012,345.67", 1),
		strings.Replace(invoice, "2026-03-01", "2026-02-31", 1),
		invoice + "\nTotal paid: 63,55 DKK",
		invoice + "\nReference: SECOND-REF",
	}

	for _, invalid := range rejected {
		_, matched := template.ReadText(invalid)
		if matched {
			t.Fatal("incomplete or conflicting receipt facts should be held")
		}
	}
}

func TestReceiptTemplateHoldsRefundWording(t *testing.T) {
	t.Parallel()

	fields := receiptFields()
	fields.SmallPrint = "Payments cannot be refunded or exchanged."

	template, err := posting.NewReceiptTemplate(fields)
	if err != nil {
		t.Fatal(err)
	}

	for _, line := range []string{
		"Document: Credit note CN-1001", "Credit memo", "CREDIT\nNOTE 1001", "Credit\u00a0note",
		"This is a credit note.", "Kredit nota", "Kreditnotaen", "Kreditfaktura", "REFUND.",
		"Type: Refund for order 4812", "Refunded: 123.44 DKK", "Your payment has been refunded.",
		"Vi har refunderet dit køb.", "Refundering", "Refund2026-1", "CreditNote1001",
		"Credit\u2011note", "Credit \u2013 note", "Kreditering af faktura 1001", "Reimbursement",
		"Tilbagebetaling",
		"Payments cannot be refunded or exchanged. Refunded: 123.44 DKK",
	} {
		if voucher, matched := template.ReadText(paidReceipt + line); !matched || !voucher.Held {
			t.Errorf("a document with %q was not held", line)
		}
	}

	for _, line := range []string{
		"Paid by credit card", "Non-refundable", "Paid with credit. Invoice 1001",
		"Købt på kredit. Fakturanr. 1001", "Payments cannot be refunded\nor exchanged.",
	} {
		if voucher, matched := template.ReadText(paidReceipt + line); !matched || voucher.Held {
			t.Errorf("a purchase with %q was held", line)
		}
	}
}

func TestReceiptTemplateHoldsNegativeTotals(t *testing.T) {
	t.Parallel()

	fields := receiptFields()
	fields.GrossAmount = `(?m)^Total paid: (-?[0-9.,]+) [A-Z]{3}$`
	fields.Currency = `(?m)^Total paid: -?[0-9.,]+ ([A-Z]{3})$`
	fields.VATAmount = `(?m)^VAT [0-9]+%: (-?[0-9.,]+)$`

	template, err := posting.NewReceiptTemplate(fields)
	if err != nil {
		t.Fatal(err)
	}

	for _, amount := range []string{"-1,234.56", "-1.234,56"} {
		note := strings.Replace(paidReceipt, "123.44", amount, 1) + "VAT 25%: -246.91\n"

		voucher, matched := template.ReadText(note)
		if !matched || !voucher.Held || voucher.PaymentRef != paymentRef ||
			voucher.AmountMinor != -123456 || voucher.Currency != dkk || voucher.VATStated {
			t.Errorf("negative total %q yielded evidence %+v, matched %t", amount, voucher, matched)
		}
	}
}

func TestReceiptTemplateReadsTheStatedVAT(t *testing.T) {
	t.Parallel()

	template := vatReceiptTemplate(t)

	for line, want := range map[string]int64{"VAT 25%: 24.69": 2469, "VAT 0%: 0.00": 0} {
		voucher, matched := template.ReadText(paidReceipt + line)
		if !matched || voucher.Held || !voucher.VATStated || voucher.VATMinor != want {
			t.Errorf("%q gave VAT %d, stated %t", line, voucher.VATMinor, voucher.VATStated)
		}
	}
}

func TestReceiptTemplateHoldsAReceiptWithoutReadableVAT(t *testing.T) {
	t.Parallel()

	template := vatReceiptTemplate(t)

	for _, line := range []string{"", "VAT 25%: 24.69\nVAT 12%: 3.00", "VAT 25%: 123.44"} {
		voucher, matched := template.ReadText(paidReceipt + line)
		if !matched || !voucher.Held || voucher.VATStated {
			t.Errorf("a receipt with VAT text %q was not held", line)
		}
	}
}

func TestReceiptTemplateNeedsAVATFieldToReadVAT(t *testing.T) {
	t.Parallel()

	const receipt = "Synthetic Vendor\nBill to: Test Company 001\n" +
		"Reference: SYNTHETIC-4812\nIssued: 2026-03-01\nTotal paid: 123.44 DKK\nVAT 25%: 24.69"

	voucher, matched := receiptTemplate(t).ReadText(receipt)
	if !matched || voucher.VATStated {
		t.Error("a layout without a VAT field must not claim that the receipt states VAT")
	}

	fields := receiptFields()
	fields.VATAmount = "VAT"

	_, err := posting.NewReceiptTemplate(fields)
	if err == nil {
		t.Error("a VAT field that captures nothing was accepted")
	}
}

func TestReceiptTemplateReadsGroupedAmounts(t *testing.T) {
	t.Parallel()

	template := receiptTemplate(t)

	for _, amount := range []string{"1,234,567.89", "1.234.567,89"} {
		const invoice = "Synthetic Vendor\nBill to: Test Company 001\n" +
			"Reference: SYNTHETIC-4812\nIssued: 2026-03-01\nTotal paid: "

		voucher, matched := template.ReadText(invoice + amount + " DKK")
		if !matched || voucher.AmountMinor != 123456789 {
			t.Errorf("expected %q to resolve to the exact minor amount", amount)
		}
	}
}

func TestReceiptTemplateReadsTheUploadedPDF(t *testing.T) {
	t.Parallel()

	const content = "BT /F1 12 Tf 40 700 Td (Synthetic Vendor) Tj\n" + receiptPDFFields

	document := pdftest.Build(
		1, pdftest.Catalog(2), pdftest.Pages(3),
		pdftest.Page(2, 4, "<< /Font << /F1 5 0 R >> >>"),
		pdftest.Stream("", content), pdftest.Helvetica(),
	)
	hash := sha256.Sum256(document)
	template := receiptTemplate(t)

	voucher, err := template.ReadPDF(t.Context(), document)
	if err != nil || voucher.SHA256 != hex.EncodeToString(hash[:]) ||
		voucher.AmountMinor != 100000 {
		t.Fatal("expected receipt facts bound to the exact PDF bytes")
	}

	_, err = template.ReadPDF(t.Context(), document[:len(document)/2])
	if !errors.Is(err, posting.ErrReceiptUnreadable) {
		t.Fatal("a truncated PDF should never qualify for posting")
	}

	template.UsePDFSocket(filepath.Join(t.TempDir(), "missing.sock"))

	_, err = template.ReadPDF(t.Context(), document)
	if !errors.Is(err, posting.ErrReceiptWorker) {
		t.Fatal("an unavailable sidecar must not look like an unreadable receipt")
	}
}

func TestReceiptTemplateReadsVisibleFormText(t *testing.T) {
	t.Parallel()

	const (
		content = "BT /F1 12 Tf\n" + receiptPDFFields
		page    = "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] " +
			"/Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R /Annots [6 0 R] >>"
		annotation = "<< /Type /Annot /Subtype /FreeText /Rect [40 704 340 725] /F 4 /AP << /N 7 0 R >> >>"
		appearance = "/Type /XObject /Subtype /Form /BBox [0 0 300 21] /Resources << /Font << /F1 5 0 R >> >>"
	)

	document := pdftest.Build(
		1, pdftest.Catalog(2), pdftest.Pages(3), page,
		pdftest.Stream("", content), pdftest.Helvetica(), annotation,
		pdftest.Stream(appearance, "BT /F1 12 Tf 0 8 Td (Synthetic Vendor) Tj ET"),
	)

	voucher, err := receiptTemplate(t).ReadPDF(t.Context(), document)
	if err != nil || voucher.AmountMinor != 100000 {
		t.Fatal(
			"expected to recognize a receipt with its vendor printed in a visible form annotation",
		)
	}

	var workerOutput bytes.Buffer

	status := posting.RunReceiptPDFWorker(bytes.NewReader(document), &workerOutput)
	if status != 0 {
		t.Fatal("expected the worker to extract the visible form text")
	}

	voucher, matched := receiptTemplate(t).ReadText(workerOutput.String())
	if !matched || voucher.AmountMinor != 100000 {
		t.Fatal("expected the worker output to retain the exact voucher facts")
	}
}

func receiptTemplate(t *testing.T) *posting.ReceiptTemplate {
	t.Helper()

	template, err := posting.NewReceiptTemplate(receiptFields())
	if err != nil {
		t.Fatal(err)
	}

	return template
}

func vatReceiptTemplate(t *testing.T) *posting.ReceiptTemplate {
	t.Helper()

	fields := receiptFields()
	fields.VATAmount = `(?m)^VAT [0-9]+%: ([0-9.,]+)$`

	template, err := posting.NewReceiptTemplate(fields)
	if err != nil {
		t.Fatal(err)
	}

	return template
}

func receiptFields() posting.ReceiptFields {
	return posting.ReceiptFields{
		Issuer:      `(?m)^Synthetic Vendor$`,
		Recipient:   `(?m)^Bill to: Test Company 001$`,
		Reference:   `(?m)^Reference: ([A-Z0-9-]+)$`,
		IssuedDate:  `(?m)^Issued: ([0-9-]+)$`,
		GrossAmount: `(?m)^Total paid: ([0-9.,]+) [A-Z]{3}$`,
		Currency:    `(?m)^Total paid: [0-9.,]+ ([A-Z]{3})$`,
		DateLayout:  "2006-01-02",
		VATAmount:   "",
		SmallPrint:  "",
	}
}

func TestReceiptSocketTellsAnUnreadablePDFFromABrokenWorker(t *testing.T) {
	t.Parallel()

	const receipt = "Synthetic Vendor\nBill to: Test Company 001\nReference: SYNTHETIC-4812\n" +
		"Issued: 2026-03-01\nTotal paid: 123.44 DKK\n"

	for _, test := range []struct {
		name, script string
		want         error
	}{
		{"receipt", "cat >/dev/null\nprintf '%s' '" + receipt + "'\n", nil},
		{"other layout", "cat >/dev/null\necho invoice\n", posting.ErrReceiptLayout},
		{"scanned page", "cat >/dev/null\n", posting.ErrReceiptUnreadable},
		{"extractor failure", "cat >/dev/null\nexit 1\n", posting.ErrReceiptUnreadable},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			folder := t.TempDir()
			extractor := filepath.Join(folder, "extractor")

			script := []byte("#!/bin/sh\n" + test.script)

			// A process started while the file is open for writing would keep it busy.
			syscall.ForkLock.RLock()

			err := os.WriteFile(extractor, script, 0o700) //nolint:gosec // Must be executable.

			syscall.ForkLock.RUnlock()

			if err != nil {
				t.Fatal(err)
			}

			template, _ := serveReceipts(t, extractor)

			_, err = template.ReadPDF(t.Context(), []byte("synthetic"))
			if !errors.Is(err, test.want) {
				t.Fatalf("ReadPDF() error = %v; want %v", err, test.want)
			}
		})
	}
}

func TestReceiptSocketStopsWhenTheExtractorCannotStart(t *testing.T) {
	t.Parallel()

	template, stopped := serveReceipts(t, filepath.Join(t.TempDir(), "missing"))

	_, err := template.ReadPDF(t.Context(), []byte("synthetic"))
	if !errors.Is(err, posting.ErrReceiptUnreadable) {
		t.Fatalf("first ReadPDF() error = %v", err)
	}

	err = <-stopped
	if !errors.Is(err, posting.ErrReceiptWorker) {
		t.Fatalf("server ended with %v; want an unavailable worker", err)
	}

	_, err = template.ReadPDF(t.Context(), []byte("synthetic"))
	if !errors.Is(err, posting.ErrReceiptWorker) {
		t.Fatalf("next ReadPDF() error = %v; want an unavailable worker", err)
	}
}

func serveReceipts(t *testing.T, extractor string) (*posting.ReceiptTemplate, <-chan error) {
	t.Helper()

	folder, err := os.MkdirTemp("", "pdf") //nolint:usetesting // Socket paths have to be short.
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(folder) })

	path := filepath.Join(folder, "s")
	stopped := make(chan error, 1)

	go func() { stopped <- posting.ServeReceiptPDFSocket(t.Context(), path, extractor) }()

	for !posting.CheckReceiptPDFSocket(t.Context(), path) {
		time.Sleep(time.Millisecond)
	}

	template := receiptTemplate(t)
	template.UsePDFSocket(path)

	return template, stopped
}
