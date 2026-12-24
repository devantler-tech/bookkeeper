package numina

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	orePerKrone  = 100
	contactsPage = 100
	// maxContactPages bounds the contact lookup to 5,000 customers.
	maxContactPages = 50
)

var (
	errJournalKey = errors.New(
		"the Numina key must belong to the configured company and hold exactly the permissions " +
			"bank:read, contacts:read, journal:read and journal:write",
	)
	errJournal = errors.New("numina refused the request")
	errAnswer  = errors.New("numina's answer was not usable")
)

// Line is one line of a journal entry in øre: positive is debit, negative is credit.
type Line struct {
	Account int
	Amount  int64
	VATCode string // empty for none
}

// Entry is a draft journal entry.
type Entry struct {
	Reference  string // the caller's own ID; Numina keeps one entry for each
	Date       time.Time
	Text       string
	ContactID  string // optional
	BankLineID string // optional: the bank line this entry explains
	Lines      []Line
}

// HeldEntry is an entry Numina already has.
type HeldEntry struct {
	ID          string
	State       string
	HasDocument bool
}

// BankLine is a line on a bank statement.
type BankLine struct {
	ID      string
	Account int
	Date    time.Time
}

// VerifyJournalCompany checks that the key belongs to the company, reads what the sync needs and
// writes drafts, and has no other permission. A key that can book is refused.
func (c *Client) VerifyJournalCompany(ctx context.Context, expectedID string) error {
	return c.verifyCompany(ctx, expectedID, errJournalKey,
		"bank:read", "contacts:read", "journal:read", "journal:write")
}

// FindEntry returns the entry with the reference, and false when Numina has none. A booked entry
// someone deleted is still found, with the state "canceled". A deleted draft is gone.
func (c *Client) FindEntry(ctx context.Context, reference string) (HeldEntry, bool, error) {
	//nolint:tagliatelle // The field names are Numina's.
	var page struct {
		Entries []struct {
			ID         string           `json:"id"`
			State      string           `json:"state"`
			Reference  string           `json:"external_reference"`
			Attachment *json.RawMessage `json:"attachment"`
		} `json:"journal_entries"`
	}

	err := c.read(ctx, "/v1/journal-entries", url.Values{
		"external_reference": {reference},
		"limit":              {"1"},
	}, &page)
	if err != nil {
		return HeldEntry{}, false, err
	}

	if page.Entries == nil {
		return HeldEntry{}, false, errAnswer
	}

	if len(page.Entries) == 0 {
		return HeldEntry{ID: "", State: "", HasDocument: false}, false, nil
	}

	held := page.Entries[0]
	if held.Reference != reference || held.ID == "" || held.State == "" {
		return HeldEntry{}, false, errAnswer
	}

	return HeldEntry{ID: held.ID, State: held.State, HasDocument: held.Attachment != nil}, true, nil
}

// CreateDraft creates a draft and returns its ID. Numina refuses a reference it already has.
func (c *Client) CreateDraft(ctx context.Context, entry Entry) (string, error) {
	//nolint:tagliatelle // The field names are Numina's.
	type line struct {
		Account int         `json:"account_number"`
		Amount  json.Number `json:"amount"`
		VATCode string      `json:"vat_code,omitempty"`
	}

	lines := make([]line, 0, len(entry.Lines))
	for _, part := range entry.Lines {
		lines = append(lines, line{part.Account, json.Number(kroner(part.Amount)), part.VATCode})
	}

	//nolint:tagliatelle // The field names are Numina's.
	body, err := json.Marshal(struct {
		Date       string `json:"date"`
		Text       string `json:"text"`
		Reference  string `json:"external_reference"`
		ContactID  string `json:"contact_id,omitempty"`
		BankLineID string `json:"bank_transaction_id,omitempty"`
		Lines      []line `json:"lines"`
	}{
		entry.Date.Format(time.DateOnly),
		entry.Text,
		entry.Reference,
		entry.ContactID,
		entry.BankLineID,
		lines,
	})
	if err != nil {
		return "", errBadRequest
	}

	got, err := c.send(ctx, request{
		method:      http.MethodPost,
		path:        "/v1/journal-entries",
		contentType: "application/json",
		body:        body,
	})
	if err != nil {
		return "", err
	}

	if got.status != http.StatusCreated {
		return "", fmt.Errorf("%w with HTTP status %d", errJournal, got.status)
	}

	var created struct {
		ID string `json:"id"`
	}

	if json.Unmarshal(got.body, &created) != nil || created.ID == "" {
		return "", errAnswer
	}

	return created.ID, nil
}

// AttachPDF puts a document on an entry that has none. Numina only stores it: the entry's lines
// are already known, so neither OCR nor its bookkeeping agent runs.
func (c *Client) AttachPDF(ctx context.Context, entryID, fileName string, data []byte) error {
	body, formType, err := uploadForm(fileName, "application/pdf", data, false)
	if err != nil {
		return err
	}

	got, err := c.send(ctx, request{
		method:      http.MethodPost,
		path:        "/v1/journal-entries/" + url.PathEscape(entryID) + "/attachments",
		contentType: formType,
		body:        body,
	})
	if err != nil {
		return err
	}

	if got.status != http.StatusOK && got.status != http.StatusCreated {
		return fmt.Errorf("%w with HTTP status %d", errJournal, got.status)
	}

	return nil
}

// StripeDeposits returns the DKK bank lines from Stripe with exactly this amount in øre that
// nothing explains yet, oldest first. Both days are included.
func (c *Client) StripeDeposits(
	ctx context.Context,
	amount int64,
	from, until time.Time,
) ([]BankLine, error) {
	//nolint:tagliatelle // The field names are Numina's.
	var page struct {
		Lines []struct {
			ID       string `json:"id"`
			Account  int    `json:"ledger_account_number"`
			Currency string `json:"currency"`
			Date     string `json:"date"`
			Busy     bool   `json:"agent_processing"`
			Entries  []struct {
				ID string `json:"id"`
			} `json:"journal_entries"`
		} `json:"bank_transactions"`
	}

	err := c.read(ctx, "/v1/bank-transactions", url.Values{
		"amount_min": {kroner(amount)},
		"amount_max": {kroner(amount)},
		"from_date":  {from.Format(time.DateOnly)},
		"to_date":    {until.Format(time.DateOnly)},
		"state":      {"unreconciled"},
		"text":       {"stripe"},
	}, &page)
	if err != nil {
		return nil, err
	}

	if page.Lines == nil {
		return nil, errAnswer
	}

	lines := make([]BankLine, 0, len(page.Lines))

	for _, line := range page.Lines {
		date, err := time.Parse(time.DateOnly, line.Date)
		if err != nil || line.ID == "" || line.Account <= 0 {
			return nil, errAnswer
		}

		// A line that already has a draft is explained, even before someone books it.
		if line.Currency == "DKK" && len(line.Entries) == 0 && !line.Busy {
			lines = append(lines, BankLine{ID: line.ID, Account: line.Account, Date: date})
		}
	}

	slices.Reverse(lines) // Numina lists the newest first.

	return lines, nil
}

// ContactByVAT returns the one contact with the VAT number, or "" when there is none or several.
func (c *Client) ContactByVAT(ctx context.Context, vatNumber string) (string, error) {
	found := ""

	for page := range maxContactPages {
		//nolint:tagliatelle // The field names are Numina's.
		var answer struct {
			Contacts []struct {
				ID        string `json:"id"`
				VATNumber string `json:"vat_number"`
				Archived  bool   `json:"archived"`
			} `json:"contacts"`
			HasMore bool `json:"has_more"`
		}

		err := c.read(ctx, "/v1/contacts", url.Values{
			"limit":  {strconv.Itoa(contactsPage)},
			"offset": {strconv.Itoa(page * contactsPage)},
		}, &answer)
		if err != nil {
			return "", err
		}

		if answer.Contacts == nil {
			return "", errAnswer
		}

		for _, contact := range answer.Contacts {
			if contact.Archived || !sameVAT(contact.VATNumber, vatNumber) {
				continue
			}

			if found != "" {
				return "", nil
			}

			found = contact.ID
		}

		if !answer.HasMore {
			return found, nil
		}
	}

	return "", errAnswer
}

func sameVAT(left, right string) bool {
	left, right = strings.ReplaceAll(left, " ", ""), strings.ReplaceAll(right, " ", "")

	return left != "" && strings.EqualFold(left, right)
}

// read sends a GET request and decodes its answer.
func (c *Client) read(ctx context.Context, path string, query url.Values, into any) error {
	got, err := c.send(ctx, get(path+"?"+query.Encode()))
	if err != nil {
		return err
	}

	if got.status != http.StatusOK {
		return fmt.Errorf("%w with HTTP status %d", errJournal, got.status)
	}

	decoder := json.NewDecoder(bytes.NewReader(got.body))
	if decoder.Decode(into) != nil {
		return errAnswer
	}

	return nil
}

// kroner writes øre as a decimal number of kroner, without rounding.
func kroner(ore int64) string {
	sign := ""
	if ore < 0 {
		sign, ore = "-", -ore
	}

	return fmt.Sprintf("%s%d.%02d", sign, ore/orePerKrone, ore%orePerKrone)
}
