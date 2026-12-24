// Package stripe reads the balance movements of one Stripe account and the invoices behind them.
// It only sends GET requests.
package stripe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is Stripe's API.
const DefaultBaseURL = "https://api.stripe.com"

const (
	apiVersion = "2026-11-18.endive"
	pageSize   = 100
	// maxPages bounds one run to 5,000 movements.
	maxPages       = 50
	maxAnswerBytes = 8 << 20
	maxPDFBytes    = 5 << 20
	maxRedirects   = 3
)

// ErrNoInvoice reports a payment without exactly one paid invoice.
var ErrNoInvoice = errors.New("the payment has no single paid Stripe invoice")

var (
	errRequest   = errors.New("the Stripe request could not be built")
	errReach     = errors.New("stripe could not be reached")
	errRefused   = errors.New("stripe refused the request")
	errAnswer    = errors.New("stripe's answer could not be read")
	errTooMany   = errors.New("too many Stripe movements for one run")
	errPDF       = errors.New("the Stripe invoice PDF could not be read")
	errRedirect  = errors.New("the invoice link left Stripe")
	errWrongMode = errors.New("stripe answered with data from the other mode")
)

// Kind is what a balance movement is.
type Kind string

// The movements the sync knows. Everything else is Other.
const (
	Charge Kind = "charge"
	Refund Kind = "refund"
	Payout Kind = "payout"
	Fee    Kind = "fee"
	Other  Kind = "other"
)

// Movement is one change to the Stripe balance. Amounts are in the currency's smallest unit.
type Movement struct {
	ID            string
	Kind          Kind
	Currency      string
	Created       time.Time
	Arrival       time.Time // payouts only: when the bank should have the money
	Failed        bool      // payouts only: the bank did not get the money
	PaymentIntent string    // charges and refunds only
	Amount        int64
	Fee           int64
}

// Invoice is what the bookkeeping needs from a Stripe invoice.
type Invoice struct {
	Number        string
	Issued        time.Time
	TaxRate       string // the ID of the invoice's tax rate, if it has exactly one
	Currency      string
	Total         int64
	Tax           int64
	Paid          int64
	ReverseCharge bool
	VATNumber     string // the customer's EU VAT number, if it has exactly one
	pdf           string
}

// Client reads one Stripe account.
type Client struct {
	baseURL string
	key     string
	live    bool
	http    *http.Client
}

// New returns a Client. live says which mode every answer must come from.
func New(baseURL, key string, live bool, httpClient *http.Client) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		key:     key,
		live:    live,
		http:    httpClient,
	}
}

type transaction struct {
	ID       string          `json:"id"`
	Type     string          `json:"type"`
	Currency string          `json:"currency"`
	Created  int64           `json:"created"`
	Amount   int64           `json:"amount"`
	Fee      int64           `json:"fee"`
	Source   json.RawMessage `json:"source"`
}

//nolint:tagliatelle // The field names are Stripe's.
type source struct {
	PaymentIntent string `json:"payment_intent"`
	ArrivalDate   int64  `json:"arrival_date"`
	Status        string `json:"status"`
	LiveMode      *bool  `json:"livemode"`
}

// Movements returns every balance movement created since the given time, oldest first.
func (c *Client) Movements(ctx context.Context, since time.Time) ([]Movement, error) {
	query := url.Values{
		"created[gte]": {strconv.FormatInt(since.Unix(), 10)},
		"limit":        {strconv.Itoa(pageSize)},
		"expand[]":     {"data.source"},
	}

	var movements []Movement

	for range maxPages {
		//nolint:tagliatelle // The field names are Stripe's.
		var page struct {
			Data    []transaction `json:"data"`
			HasMore *bool         `json:"has_more"`
		}

		err := c.get(ctx, "/v1/balance_transactions", query, &page)
		if err != nil {
			return nil, err
		}

		if page.HasMore == nil || (*page.HasMore && len(page.Data) == 0) {
			return nil, errAnswer
		}

		for _, txn := range page.Data {
			movement, err := c.movement(txn)
			if err != nil {
				return nil, err
			}

			movements = append(movements, movement)
		}

		if !*page.HasMore {
			slices.Reverse(movements)

			return movements, nil
		}

		query.Set("starting_after", page.Data[len(page.Data)-1].ID)
	}

	return nil, errTooMany
}

func kindOf(name string) Kind {
	switch name {
	case "charge", "payment":
		return Charge
	case "refund", "payment_refund":
		return Refund
	case "payout":
		return Payout
	case "stripe_fee":
		return Fee
	default:
		return Other
	}
}

//nolint:tagliatelle // The field names are Stripe's.
type invoiceData struct {
	Number    string `json:"number"`
	Status    string `json:"status"`
	Currency  string `json:"currency"`
	LiveMode  *bool  `json:"livemode"`
	Total     int64  `json:"total"`
	NoTax     *int64 `json:"total_excluding_tax"`
	Paid      int64  `json:"amount_paid"`
	TaxExempt string `json:"customer_tax_exempt"`
	TaxIDs    []struct {
		Type  string `json:"type"`
		Value string `json:"value"`
	} `json:"customer_tax_ids"`
	Taxes []struct {
		Reason string `json:"taxability_reason"`
		Rate   struct {
			ID string `json:"tax_rate"`
		} `json:"tax_rate_details"`
	} `json:"total_taxes"`
	Issued int64  `json:"effective_at"`
	PDF    string `json:"invoice_pdf"`
}

// InvoiceFor returns the one paid invoice a payment settled, or ErrNoInvoice.
func (c *Client) InvoiceFor(ctx context.Context, paymentIntent string) (Invoice, error) {
	if paymentIntent == "" {
		return Invoice{}, ErrNoInvoice
	}

	var page struct {
		Data []struct {
			Invoice invoiceData `json:"invoice"`
		} `json:"data"`
	}

	err := c.get(ctx, "/v1/invoice_payments", url.Values{
		"payment[type]":           {"payment_intent"},
		"payment[payment_intent]": {paymentIntent},
		"limit":                   {"2"},
		"expand[]":                {"data.invoice"},
	}, &page)
	if err != nil {
		return Invoice{}, err
	}

	if len(page.Data) != 1 {
		return Invoice{}, ErrNoInvoice
	}

	found := page.Data[0].Invoice
	if found.Status != "paid" || found.NoTax == nil || found.Issued <= 0 {
		return Invoice{}, ErrNoInvoice
	}

	if found.LiveMode == nil || *found.LiveMode != c.live {
		return Invoice{}, errWrongMode
	}

	return found.invoice(), nil
}

func (found invoiceData) invoice() Invoice {
	invoice := Invoice{
		Number:        found.Number,
		Issued:        time.Unix(found.Issued, 0),
		TaxRate:       "",
		Currency:      found.Currency,
		Total:         found.Total,
		Tax:           found.Total - *found.NoTax,
		Paid:          found.Paid,
		ReverseCharge: found.TaxExempt == "reverse",
		VATNumber:     "",
		pdf:           found.PDF,
	}

	// Stripe Tax gives the reason on the tax itself, a customer's own setting is on the customer.
	if len(found.Taxes) == 1 {
		invoice.TaxRate = found.Taxes[0].Rate.ID
		invoice.ReverseCharge = invoice.ReverseCharge || found.Taxes[0].Reason == "reverse_charge"
	}

	if len(found.TaxIDs) == 1 && found.TaxIDs[0].Type == "eu_vat" {
		invoice.VATNumber = found.TaxIDs[0].Value
	}

	return invoice
}

// PDF downloads the invoice. Its link carries its own access, so the key is never sent with it,
// and only Stripe's own hosts are followed.
func (c *Client) PDF(ctx context.Context, invoice Invoice) ([]byte, error) {
	link, err := url.Parse(invoice.pdf)
	if err != nil || !c.owns(link) {
		return nil, errPDF
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.String(), nil)
	if err != nil {
		return nil, errPDF
	}

	files := *c.http
	files.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) > maxRedirects || !c.owns(next.URL) {
			return errRedirect
		}

		return nil
	}

	resp, err := files.Do(req)
	if err != nil {
		return nil, errPDF
	}

	defer func() { _ = resp.Body.Close() }()

	return readPDF(resp)
}

func (c *Client) movement(txn transaction) (Movement, error) {
	if !strings.HasPrefix(txn.ID, "txn_") || txn.Created <= 0 {
		return Movement{}, errAnswer
	}

	// Some movements have no source object. Those kinds are left for review.
	var from source

	_ = json.Unmarshal(txn.Source, &from)

	if from.LiveMode != nil && *from.LiveMode != c.live {
		return Movement{}, errWrongMode
	}

	movement := Movement{
		ID:            txn.ID,
		Kind:          kindOf(txn.Type),
		Currency:      txn.Currency,
		Created:       time.Unix(txn.Created, 0),
		Arrival:       time.Time{},
		Failed:        from.Status == "failed" || from.Status == "canceled",
		PaymentIntent: from.PaymentIntent,
		Amount:        txn.Amount,
		Fee:           txn.Fee,
	}
	if from.ArrivalDate > 0 {
		movement.Arrival = time.Unix(from.ArrivalDate, 0)
	}

	return movement, nil
}

func (c *Client) owns(link *url.URL) bool {
	return link.User == nil && (strings.HasPrefix(link.String(), c.baseURL+"/") ||
		(link.Scheme == "https" && link.Port() == "" &&
			strings.HasSuffix(link.Hostname(), ".stripe.com")))
}

func (c *Client) get(ctx context.Context, path string, query url.Values, into any) error {
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		c.baseURL+path+"?"+query.Encode(),
		nil,
	)
	if err != nil {
		return errRequest
	}

	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Stripe-Version", apiVersion)

	resp, err := c.http.Do(req)
	if err != nil {
		return errReach
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w with HTTP status %d", errRefused, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes+1))
	if err != nil || len(body) > maxAnswerBytes || json.Unmarshal(body, into) != nil {
		return errAnswer
	}

	return nil
}

func readPDF(resp *http.Response) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPDFBytes+1))
	if err != nil || resp.StatusCode != http.StatusOK || len(data) > maxPDFBytes ||
		!bytes.HasPrefix(data, []byte("%PDF-")) {
		return nil, errPDF
	}

	return data, nil
}
