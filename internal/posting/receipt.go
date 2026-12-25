package posting

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/giraffesyo/pdf"
)

const (
	maxReceiptPages = 8
	maxReceiptBytes = 10 << 20
	maxPatternBytes = 512
	maxReceiptText  = 96 << 10
	receiptTimeout  = 4 * time.Second
	maxPDFStream    = 2 << 20
	maxPDFGlyphs    = 12000
	maxPDFOperators = 25000
	fieldMatchLimit = 2
)

// refundWords recognize money that is given back, in English or Danish.
const refundWords = `(?:credit[ -]?(?:note|memo|invoice)s?|kredit[ -]?(?:nota|faktura)\pL*|` +
	`refund(?:s|ed)?|refunder(?:et|ing)\pL*|tilbagebetal\pL*)`

var (
	// ErrReceiptUnreadable means no text could be taken from the PDF.
	ErrReceiptUnreadable = errors.New("receipt PDF cannot be read")

	// ErrReceiptLayout means the text of the PDF is not in the approved receipt layout.
	ErrReceiptLayout = errors.New("PDF is not in the approved receipt layout")

	// ErrReceiptWorker means the PDF worker itself is unavailable, so nothing is known about the PDF.
	ErrReceiptWorker = errors.New("receipt PDF worker is unavailable")
)

var (
	errReceiptTemplate  = errors.New("invalid or incomplete receipt template")
	amountPattern       = regexp.MustCompile(`^[0-9]{1,14}([,.][0-9]{2})?$`)
	groupedDotDecimal   = regexp.MustCompile(`^[0-9]{1,3}(,[0-9]{3}){1,4}\.[0-9]{2}$`)
	groupedCommaDecimal = regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{3}){1,4},[0-9]{2}$`)
	currencyPattern     = regexp.MustCompile(`^[A-Z]{3}$`)

	refundPattern = regexp.MustCompile(`(?i)\b` + refundWords + `\b`)
	refundHeading = regexp.MustCompile(
		`(?i)^(?:` + refundWords + `(?:$|[^\pL].*)|.*\b` + refundWords + `)$`,
	)
	refundPolicy  = regexp.MustCompile(`(?i)\b(?:policy|policies|terms|politik|vilkår)\b`)
	nonZeroAmount = regexp.MustCompile(`[1-9][0-9.,]*[.,][0-9]{2}\b|\b0[.,](?:0[1-9]|[1-9][0-9])\b`)
)

// ReceiptFields describe the approved layout of a supplier's voucher. Issuer and Recipient match
// identifying text. Reference, IssuedDate, GrossAmount and Currency each capture one value.
// VATAmount is optional and captures the printed VAT. Danish VAT is only booked when it is read.
type ReceiptFields struct {
	Issuer      string `json:"issuer"`
	Recipient   string `json:"recipient"`
	Reference   string `json:"reference"`
	IssuedDate  string `json:"issuedDate"`
	GrossAmount string `json:"grossAmount"`
	Currency    string `json:"currency"`
	DateLayout  string `json:"dateLayout"`
	VATAmount   string `json:"vatAmount,omitempty"`
}

// ReceiptTemplate extracts purchase facts from one approved supplier's voucher format.
type ReceiptTemplate struct {
	issuer, recipient *regexp.Regexp
	reference, date   *regexp.Regexp
	amount, currency  *regexp.Regexp
	vat               *regexp.Regexp
	dateLayout        string
	pdfText           func(context.Context, []byte) (string, error)
}

// NewReceiptTemplate validates the field expressions before any mail is read.
func NewReceiptTemplate(fields ReceiptFields) (*ReceiptTemplate, error) {
	template := new(ReceiptTemplate)
	formats := []struct {
		pattern string
		target  **regexp.Regexp
		groups  int
	}{
		{fields.Issuer, &template.issuer, 0},
		{fields.Recipient, &template.recipient, 0},
		{fields.Reference, &template.reference, 1},
		{fields.IssuedDate, &template.date, 1},
		{fields.GrossAmount, &template.amount, 1},
		{fields.Currency, &template.currency, 1},
	}

	for _, field := range formats {
		pattern := compileField(field.pattern, field.groups)
		if pattern == nil {
			return nil, errReceiptTemplate
		}

		*field.target = pattern
	}

	if fields.DateLayout == "" || len(fields.DateLayout) > maxPatternBytes {
		return nil, errReceiptTemplate
	}

	if fields.VATAmount != "" {
		template.vat = compileField(fields.VATAmount, 1)
		if template.vat == nil {
			return nil, errReceiptTemplate
		}
	}

	template.dateLayout = fields.DateLayout
	template.pdfText = extractReceiptText

	return template, nil
}

// UsePDFWorker configures a Bookkeeper executable to parse vouchers in a separate process.
func (t *ReceiptTemplate) UsePDFWorker(executable string) {
	t.pdfText = func(ctx context.Context, data []byte) (string, error) {
		return readPDFInWorker(ctx, executable, data)
	}
}

func compileField(pattern string, groups int) *regexp.Regexp {
	if pattern == "" || len(pattern) > maxPatternBytes {
		return nil
	}

	compiled, err := regexp.Compile(pattern)
	if err != nil || compiled.NumSubexp() != groups || compiled.MatchString("") {
		return nil
	}

	return compiled
}

// ReadPDF extracts the exact voucher facts and the SHA-256 of the bytes that will be uploaded.
// Unreadable and unrecognized PDFs stay in the receipt folder for review.
func (t *ReceiptTemplate) ReadPDF(ctx context.Context, data []byte) (Voucher, error) {
	var unrecognized Voucher

	if len(data) == 0 || len(data) > maxReceiptBytes {
		return unrecognized, ErrReceiptUnreadable
	}

	limited, cancel := context.WithTimeout(ctx, receiptTimeout)
	defer cancel()

	receipt, err := t.pdfText(limited, data)

	if ctx.Err() != nil {
		// The run itself is ending, which says nothing about this PDF.
		return unrecognized, fmt.Errorf("read receipt PDF: %w", ctx.Err())
	}

	if err != nil {
		return unrecognized, err
	}

	voucher, matched := t.ReadText(receipt)
	if !matched {
		return unrecognized, ErrReceiptLayout
	}

	digest := sha256.Sum256(data)
	voucher.SHA256 = hex.EncodeToString(digest[:])

	return voucher, nil
}

func extractReceiptText(ctx context.Context, data []byte) (string, error) {
	var options pdf.Options

	options.Strict = true
	options.Pages = []pdf.PageRange{{First: 1, Last: maxReceiptPages}}
	options.Limits.MaxStreamBytes = maxPDFStream
	options.Limits.MaxGlyphsPerPage = maxPDFGlyphs
	options.Limits.MaxOperatorsPerPage = maxPDFOperators

	doc, err := pdf.ExtractWithOptions(ctx, bytes.NewReader(data), int64(len(data)), options)
	if err != nil || len(doc.Warnings) != 0 || doc.PageCount > maxReceiptPages ||
		doc.PageCount != len(doc.Pages) {
		return "", ErrReceiptUnreadable
	}

	return boundedReceiptText(doc.Text())
}

// boundedReceiptText refuses the empty text of a scanned page and text above the size limit.
func boundedReceiptText(text string) (string, error) {
	if strings.TrimSpace(text) == "" || len(text) > maxReceiptText {
		return "", ErrReceiptUnreadable
	}

	return text, nil
}

// ReadText recognizes purchase facts in text from the voucher using exactly one of each field.
func (t *ReceiptTemplate) ReadText(text string) (Voucher, bool) {
	var unrecognized Voucher

	if !t.isPurchase(text) {
		return unrecognized, false
	}

	reference := captureOnce(t.reference, text)
	currency := captureOnce(t.currency, text)

	if len(reference) < minReferenceBytes || !currencyPattern.MatchString(currency) {
		return unrecognized, false
	}

	amount, vat, readable := t.readAmounts(text)
	if !readable {
		return unrecognized, false
	}

	date, err := time.Parse(t.dateLayout, captureOnce(t.date, text))
	if err != nil || date.Year() < 2000 {
		return unrecognized, false
	}

	return Voucher{
		AttachmentID: "", SHA256: "", PaymentRef: reference,
		AmountMinor: amount, Currency: currency, Date: date.Format(dayLayout),
		VATMinor: vat, VATStated: t.vat != nil,
	}, true
}

// isPurchase checks the issuer and the recipient, and refuses documents that give money back.
func (t *ReceiptTemplate) isPurchase(text string) bool {
	return len(text) <= maxReceiptText && !givesMoneyBack(text) &&
		len(t.issuer.FindAllString(text, fieldMatchLimit)) == 1 &&
		len(t.recipient.FindAllString(text, fieldMatchLimit)) == 1
}

// givesMoneyBack finds a heading or an amount about a credit note or refund. Small print that only
// explains refunds in a sentence does not count.
func givesMoneyBack(text string) bool {
	for line := range strings.Lines(text) {
		line = strings.Join(strings.Fields(line), " ")
		if !refundPattern.MatchString(line) {
			continue
		}

		if nonZeroAmount.MatchString(line) {
			return true
		}

		sentence := strings.HasSuffix(line, ".") || refundPolicy.MatchString(line)
		zeroRefund := strings.Contains(line, "0.00") || strings.Contains(line, "0,00")

		if !sentence && !zeroRefund && refundHeading.MatchString(line) {
			return true
		}
	}

	return false
}

// readAmounts reads the total and the VAT in it. A layout without a VAT field gives zero VAT.
func (t *ReceiptTemplate) readAmounts(text string) (int64, int64, bool) {
	amount, readable := readAmount(captureOnce(t.amount, text))
	if !readable || amount <= 0 || t.vat == nil {
		return amount, 0, readable && amount > 0
	}

	vat, readable := readAmount(captureOnce(t.vat, text))

	return amount, vat, readable && vat >= 0 && vat < amount
}

func captureOnce(pattern *regexp.Regexp, text string) string {
	found := pattern.FindAllStringSubmatch(text, fieldMatchLimit)
	if len(found) != 1 {
		return ""
	}

	return strings.TrimSpace(found[0][1])
}

func readAmount(value string) (int64, bool) {
	// Drop thousands separators only when the decimal marker and cents are explicit.
	switch {
	case groupedDotDecimal.MatchString(value):
		value = strings.ReplaceAll(value, ",", "")
	case groupedCommaDecimal.MatchString(value):
		value = strings.ReplaceAll(value, ".", "")
	}

	if !amountPattern.MatchString(value) {
		return 0, false
	}

	return minorUnits(json.Number(strings.Replace(value, ",", ".", 1)))
}
