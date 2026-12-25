package numina

import "encoding/json"

// BankTransaction is the Numina bank line and its current journal links.
type BankTransaction struct {
	ID                  string        `json:"id"`
	AccountID           string        `json:"bank_account_id"`
	LedgerAccountNumber int           `json:"ledger_account_number"`
	Date                string        `json:"date"`
	Amount              json.Number   `json:"amount"`
	Currency            string        `json:"currency"`
	Counterparty        string        `json:"counterparty"`
	PaymentReference    string        `json:"payment_reference"`
	State               string        `json:"state"`
	JournalEntries      []JournalLink `json:"journal_entries"`
	AgentProcessing     *bool         `json:"agent_processing"`
}

// JournalLink is a journal entry listed on a bank transaction.
type JournalLink struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

// JournalEntry is Numina's current journal entry, with gross amounts on draft lines.
type JournalEntry struct {
	ID         string          `json:"id"`
	Date       string          `json:"date"`
	Status     string          `json:"status"`
	State      string          `json:"state"`
	InvoiceID  string          `json:"invoice_id"`
	ContactID  string          `json:"contact_id"`
	Lines      []JournalLine   `json:"lines"`
	Attachment *AttachmentLink `json:"attachment"`
	Revision   string          `json:"-"` // The strong validator from the individual entry response.
}

// HasWriteRevision reports whether an entry can be used for a conditional write.
func (entry JournalEntry) HasWriteRevision() bool {
	return strongRevision.MatchString(entry.Revision)
}

// JournalLine is a debit or credit on the Numina entry.
type JournalLine struct {
	AccountID     string      `json:"account_id"`
	AccountNumber int         `json:"account_number"`
	Amount        json.Number `json:"amount"`
	AmountDKK     json.Number `json:"amount_dkk"`
	Currency      string      `json:"currency_code"`
	Rate          json.Number `json:"currency_rate"`
	VATCode       *string     `json:"vat_code"`
}

// AttachmentLink is the attachment reference from the journal entry.
type AttachmentLink struct {
	ID string `json:"id"`
}

// Attachment is the provider's voucher record and its current journal links.
type Attachment struct {
	ID                   string   `json:"id"`
	Status               string   `json:"status"`
	ContentSHA256        string   `json:"content_sha256"`
	FileCount            int      `json:"file_count"`
	Empty                *bool    `json:"is_empty"`
	JournalEntryIDs      []string `json:"journal_entry_ids"`
	BookedAccountingYear string   `json:"booked_accounting_year"`
}

// AccountingYear is a published ledger period. A missing closed indicator is unknown.
type AccountingYear struct {
	Start  string `json:"start_date"`
	End    string `json:"end_date"`
	Closed *bool  `json:"is_closed"`
}
