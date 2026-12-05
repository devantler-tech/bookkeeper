package numina

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	bankPageLimit = 200
	maxBankScan   = 2400
	journalPath   = "/v1/journal-entries/"
)

var (
	uuidPattern       = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	errLedgerID       = errors.New("invalid Numina identifier")
	errLedgerCompany  = errors.New("company or base currency did not match")
	errLedgerPage     = errors.New("incomplete Numina bank transaction list")
	errLedgerRefused  = errors.New("refused Numina ledger request")
	errLedgerResponse = errors.New("invalid Numina ledger response")
)

// Ledger uses the independently scoped ledger API token. The inbox Client never uses this token.
type Ledger struct {
	baseURL string
	token   string
	http    *http.Client
}

// OpenLedger verifies the company and accounting currency before returning a ledger client.
func OpenLedger(
	ctx context.Context,
	baseURL, token, companyID string,
	httpClient *http.Client,
) (*Ledger, error) {
	if !uuidPattern.MatchString(companyID) {
		return nil, errLedgerID
	}

	client := *httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ledger := &Ledger{baseURL: strings.TrimRight(baseURL, "/"), token: token, http: &client}

	var company struct {
		ID       string `json:"id"`
		Currency string `json:"base_currency"`
	}

	err := ledger.read(ctx, "/v1/company", &company)
	if err != nil {
		return nil, fmt.Errorf("verify ledger company: %w", err)
	}

	if company.ID != companyID || company.Currency != "DKK" {
		return nil, errLedgerCompany
	}

	return ledger, nil
}

type bankPage struct {
	Transactions []BankTransaction `json:"bank_transactions"`
	HasMore      *bool             `json:"has_more"`
	NextOffset   *int              `json:"next_offset"`
}

// BankTransactions reads every page in the search window or returns an error. The caller must
// have the complete set of bank lines before it can establish that a match is unique.
func (c *Ledger) BankTransactions(
	ctx context.Context,
	bankAccountID, start, end string,
) ([]BankTransaction, error) {
	if !uuidPattern.MatchString(bankAccountID) {
		return nil, errLedgerID
	}

	query := url.Values{
		"bank_account_id": {bankAccountID},
		"from_date":       {start},
		"to_date":         {end},
		"limit":           {strconv.Itoa(bankPageLimit)},
	}
	found := make(map[string]bool)

	var transactions []BankTransaction

	for offset := 0; offset < maxBankScan; offset = len(transactions) {
		query.Set("offset", strconv.Itoa(offset))

		var page bankPage

		err := c.read(ctx, "/v1/bank-transactions?"+query.Encode(), &page)
		if err != nil {
			return nil, err
		}

		if !acceptBankPage(page, found, bankAccountID) {
			return nil, errLedgerPage
		}

		transactions = append(transactions, page.Transactions...)

		if !*page.HasMore {
			return transactions, nil
		}

		if page.NextOffset == nil || *page.NextOffset != len(transactions) ||
			len(transactions) == offset {
			return nil, errLedgerPage
		}
	}

	return nil, errLedgerPage
}

func acceptBankPage(page bankPage, found map[string]bool, accountID string) bool {
	if page.HasMore == nil || page.Transactions == nil || len(page.Transactions) > bankPageLimit {
		return false
	}

	for _, line := range page.Transactions {
		if line.AccountID != accountID || !uuidPattern.MatchString(line.ID) || found[line.ID] {
			return false
		}

		found[line.ID] = true
	}

	return true
}

// BankTransaction returns the current links and processing status of one bank line.
func (c *Ledger) BankTransaction(ctx context.Context, id string) (BankTransaction, error) {
	var line BankTransaction

	err := c.readRecord(ctx, "/v1/bank-transactions/", id, &line)
	if err == nil && line.ID != id {
		err = errLedgerResponse
	}

	return line, err
}

// JournalEntry returns the current draft or booked journal entry.
func (c *Ledger) JournalEntry(ctx context.Context, id string) (JournalEntry, error) {
	var entry JournalEntry

	err := c.readRecord(ctx, journalPath, id, &entry)
	if err == nil && entry.ID != id {
		err = errLedgerResponse
	}

	return entry, err
}

// Attachment returns the current voucher and its journal links.
func (c *Ledger) Attachment(ctx context.Context, id string) (Attachment, error) {
	var voucher Attachment

	err := c.readRecord(ctx, "/v1/attachments/", id, &voucher)
	if err == nil && voucher.ID != id {
		err = errLedgerResponse
	}

	return voucher, err
}

// AccountingYears returns the known accounting periods.
func (c *Ledger) AccountingYears(ctx context.Context) ([]AccountingYear, error) {
	var periods struct {
		Years []AccountingYear `json:"accounting_years"`
	}

	err := c.read(ctx, "/v1/accounting-years", &periods)

	return periods.Years, err
}

// Attach sets only the already uploaded voucher on an existing draft.
func (c *Ledger) Attach(ctx context.Context, entryID, attachmentID string) error {
	if !uuidPattern.MatchString(entryID) || !uuidPattern.MatchString(attachmentID) {
		return errLedgerID
	}

	body := []byte(`{"attachment_id":"` + attachmentID + `"}`)
	_, err := c.call(ctx, http.MethodPut, journalPath+entryID, body)

	return err
}

// Book posts an existing draft. Numina treats a repeat on an already posted ID as a read.
func (c *Ledger) Book(ctx context.Context, entryID string) error {
	if !uuidPattern.MatchString(entryID) {
		return errLedgerID
	}

	_, err := c.call(ctx, http.MethodPost, journalPath+entryID+"/book", nil)

	return err
}

func (c *Ledger) readRecord(ctx context.Context, path, id string, result any) error {
	if !uuidPattern.MatchString(id) {
		return errLedgerID
	}

	return c.read(ctx, path+id, result)
}

func (c *Ledger) read(ctx context.Context, endpoint string, result any) error {
	body, err := c.call(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}

	err = json.Unmarshal(body, result)
	if err != nil {
		return errLedgerResponse
	}

	return nil
}

func (c *Ledger) call(ctx context.Context, method, endpoint string, body []byte) ([]byte, error) {
	request, err := http.NewRequestWithContext(
		ctx,
		method,
		c.baseURL+endpoint,
		bytes.NewReader(body),
	)
	if err != nil {
		return nil, errBadRequest
	}

	request.Header.Set("Authorization", "Bearer "+c.token)
	request.Header.Set("Accept", "application/json")

	if len(body) > 0 {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := c.http.Do(request)
	if err != nil {
		return nil, errUnreachable
	}

	defer func() { _ = response.Body.Close() }()

	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w with HTTP status %d", errLedgerRefused, response.StatusCode)
	}

	answer, err := io.ReadAll(io.LimitReader(response.Body, maxAnswerBytes+1))
	if err != nil || len(answer) > maxAnswerBytes {
		return nil, errUnreadable
	}

	return answer, nil
}
