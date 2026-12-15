package numina

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	bankPageSize = 100
	maxBankPages = 50
	oreDigits    = 2
)

var (
	errBankAccess = errors.New("numina requires bank read access only, for the configured company")
	errBankPage   = errors.New("invalid page from the Numina bank ledger")
	errBankLimit  = errors.New("too many Numina bank lines; use a shorter arrival window")
)

// BankDeposit is an unreconciled DKK bank line with a Stripe reference.
type BankDeposit struct {
	Date   time.Time
	Amount int64 // øre
}

//nolint:tagliatelle // The field names are defined by Numina's API.
type bankTransaction struct {
	ID               string            `json:"id"`
	BankAccountID    string            `json:"bank_account_id"`
	LedgerAccount    int               `json:"ledger_account_number"`
	Date             string            `json:"date"`
	Amount           json.Number       `json:"amount"`
	Currency         string            `json:"currency"`
	Counterparty     string            `json:"counterparty"`
	PaymentReference string            `json:"payment_reference"`
	State            string            `json:"state"`
	Entries          []json.RawMessage `json:"journal_entries"`
	AgentProcessing  *bool             `json:"agent_processing"`
}

//nolint:tagliatelle // The field names are defined by Numina's API.
type bankPage struct {
	Lines      []bankTransaction `json:"bank_transactions"`
	HasMore    *bool             `json:"has_more"`
	NextOffset *int              `json:"next_offset"`
}

type bankWindow struct {
	account    string
	start, end time.Time
}

// ReadStripeDeposits returns candidate bank lines from one account and date range.
// The start and end dates are inclusive. No write permission is accepted.
func (c *Client) ReadStripeDeposits(
	ctx context.Context,
	company, account string,
	start, end time.Time,
) ([]BankDeposit, error) {
	allowed, err := c.hasCompanyScopes(ctx, company, "bank:read")
	if err != nil {
		return nil, err
	}

	if !allowed || account == "" || end.Before(start) {
		return nil, errBankAccess
	}

	query := url.Values{
		"bank_account_id": {account},
		"from_date":       {start.Format(time.DateOnly)},
		"to_date":         {end.Format(time.DateOnly)},
		"state":           {"unreconciled"},
		"text":            {"stripe"},
		"limit":           {strconv.Itoa(bankPageSize)},
	}
	seen := make(map[string]bool)

	var deposits []BankDeposit

	window := bankWindow{account: account, start: start, end: end}

	offset := 0
	for range maxBankPages {
		page, err := c.readBankPage(ctx, query, offset)
		if err != nil {
			return nil, err
		}

		deposits, err = page.appendStripeDeposits(deposits, window, seen)
		if err != nil {
			return nil, err
		}

		if !*page.HasMore {
			return deposits, nil
		}

		offset = *page.NextOffset
	}

	return nil, errBankLimit
}

func (c *Client) readBankPage(ctx context.Context, query url.Values, offset int) (bankPage, error) {
	query.Set("offset", strconv.Itoa(offset))

	answer, err := c.journalRequest(
		ctx,
		http.MethodGet,
		"/v1/bank-transactions?"+query.Encode(),
		nil,
		"",
	)
	if err != nil {
		return bankPage{}, err
	}

	if answer.status != http.StatusOK {
		return bankPage{}, fmt.Errorf("%w: HTTP %d", errBankPage, answer.status)
	}

	var page bankPage
	if json.Unmarshal(answer.body, &page) != nil || !page.validOffset(offset) {
		return bankPage{}, errBankPage
	}

	return page, nil
}

func (page bankPage) validOffset(offset int) bool {
	if page.HasMore == nil || page.Lines == nil || len(page.Lines) > bankPageSize {
		return false
	}

	if !*page.HasMore {
		return page.NextOffset == nil
	}

	return page.NextOffset != nil && len(page.Lines) > 0 &&
		*page.NextOffset == offset+len(page.Lines)
}

func (page bankPage) appendStripeDeposits(
	deposits []BankDeposit,
	window bankWindow,
	seen map[string]bool,
) ([]BankDeposit, error) {
	for _, row := range page.Lines {
		if seen[row.ID] || !row.validFor(window.account) {
			return nil, errBankPage
		}

		seen[row.ID] = true

		deposit, eligible := row.stripeDeposit(window)
		if eligible {
			deposits = append(deposits, deposit)
		}
	}

	return deposits, nil
}

func (row bankTransaction) validFor(account string) bool {
	return row.ID != "" && row.BankAccountID == account && row.AgentProcessing != nil &&
		row.Entries != nil
}

func (row bankTransaction) stripeDeposit(window bankWindow) (BankDeposit, bool) {
	var deposit BankDeposit
	if *row.AgentProcessing || row.State != "unreconciled" || len(row.Entries) != 0 ||
		row.LedgerAccount <= 0 ||
		!strings.EqualFold(row.Currency, "DKK") ||
		!stripeReference(row.Counterparty+" "+row.PaymentReference) {
		return deposit, false
	}

	date, err := time.Parse(time.DateOnly, row.Date)
	if err != nil || date.Before(window.start) || date.After(window.end) {
		return deposit, false
	}

	amount, ok := positiveOre(row.Amount)

	return BankDeposit{Date: date, Amount: amount}, ok
}

func stripeReference(text string) bool {
	words := strings.FieldsFunc(
		text,
		func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) },
	)
	for _, word := range words {
		if strings.EqualFold(word, "Stripe") {
			return true
		}
	}

	return false
}

func positiveOre(amount json.Number) (int64, bool) {
	whole, decimal, _ := strings.Cut(amount.String(), ".")

	decimal = strings.TrimRight(decimal, "0")
	if len(decimal) > oreDigits || whole == "" {
		return 0, false
	}

	minor, err := strconv.ParseInt(
		whole+decimal+strings.Repeat("0", oreDigits-len(decimal)),
		10,
		64,
	)

	return minor, err == nil && minor > 0
}
