package posting_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/bookkeeper/internal/posting"
	"github.com/giraffesyo/pdf/pdftest"
)

const receiptPDFFields = `1 0 0 1 40 680 Tm (Bill to: Test Company 001) Tj
0 -18 Td (Reference: SYNTHETIC-4812) Tj
0 -18 Td (Issued: 2026-03-01) Tj
0 -18 Td (Total paid: 1,000.00 DKK) Tj
ET`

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

	voucher, matched := template.ReadPDF(t.Context(), document)
	if !matched || voucher.SHA256 != hex.EncodeToString(hash[:]) || voucher.AmountMinor != 100000 {
		t.Fatal("expected receipt facts bound to the exact PDF bytes")
	}

	_, matched = template.ReadPDF(t.Context(), document[:len(document)/2])
	if matched {
		t.Fatal("a truncated PDF should never qualify for posting")
	}

	template.UsePDFSocket(filepath.Join(t.TempDir(), "missing.sock"))

	_, matched = template.ReadPDF(t.Context(), document)
	if matched {
		t.Fatal("an unavailable sidecar should leave the receipt for review")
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

	voucher, matched := receiptTemplate(t).ReadPDF(t.Context(), document)
	if !matched || voucher.AmountMinor != 100000 {
		t.Fatal(
			"expected to recognize a receipt with its vendor printed in a visible form annotation",
		)
	}

	var workerOutput bytes.Buffer

	status := posting.RunReceiptPDFWorker(bytes.NewReader(document), &workerOutput)
	if status != 0 {
		t.Fatal("expected the worker to extract the visible form text")
	}

	voucher, matched = receiptTemplate(t).ReadText(workerOutput.String())
	if !matched || voucher.AmountMinor != 100000 {
		t.Fatal("expected the worker output to retain the exact voucher facts")
	}
}

func receiptTemplate(t *testing.T) *posting.ReceiptTemplate {
	t.Helper()

	template, err := posting.NewReceiptTemplate(posting.ReceiptFields{
		Issuer:      `(?m)^Synthetic Vendor$`,
		Recipient:   `(?m)^Bill to: Test Company 001$`,
		Reference:   `(?m)^Reference: ([A-Z0-9-]+)$`,
		IssuedDate:  `(?m)^Issued: ([0-9-]+)$`,
		GrossAmount: `(?m)^Total paid: ([0-9.,]+) [A-Z]{3}$`,
		Currency:    `(?m)^Total paid: [0-9.,]+ ([A-Z]{3})$`,
		DateLayout:  "2006-01-02",
	})
	if err != nil {
		t.Fatal(err)
	}

	return template
}
