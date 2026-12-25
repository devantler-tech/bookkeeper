package posting_test

import (
	"encoding/json"
	"testing"

	"github.com/devantler-tech/bookkeeper/internal/numina"
	"github.com/devantler-tech/bookkeeper/internal/posting"
)

const (
	bankID       = "00000000-0000-4000-8000-000000000001"
	draftID      = "00000000-0000-4000-8000-000000000002"
	documentID   = "00000000-0000-4000-8000-000000000003"
	supplierID   = "00000000-0000-4000-8000-000000000004"
	bankAccount  = "00000000-0000-4000-8000-000000000005"
	expense      = "00000000-0000-4000-8000-000000000006"
	receiptHash  = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	paymentRef   = "SYNTHETIC-4812"
	counterparty = "Synthetic Vendor"
	dkk          = "DKK"
	usd          = "USD"
	eur          = "EUR"
	sek          = "SEK"
	grossDKK     = "123.44"
	bankCredit   = "-123.44"
	booked       = "booked"
	draftState   = "draft"
)

type readinessCase struct {
	name   string
	change func(*posting.Candidate)
	want   posting.Action
}

func TestVoucherBankMatch(t *testing.T) {
	t.Parallel()

	checkReadiness(t, []readinessCase{
		{"verified exact match", func(*posting.Candidate) {}, posting.Attach},
		{"read back attachment", linkAttachment, posting.Book},
		{"already posted", func(c *posting.Candidate) { c.Entry.State = booked }, posting.Hold},
		{
			"ambiguous transaction",
			func(c *posting.Candidate) { c.UniqueMatch = false },
			posting.Hold,
		},
		{
			"other counterparty",
			func(c *posting.Candidate) { c.Bank.Counterparty = "Other Vendor" },
			posting.Hold,
		},
		{
			"missing payment reference",
			func(c *posting.Candidate) { c.Bank.PaymentReference = "" },
			posting.Hold,
		},
		{
			"different payment amount",
			func(c *posting.Candidate) { c.Bank.Amount = "-999.99" },
			posting.Hold,
		},
		{
			"bank settled in other currency",
			func(c *posting.Candidate) { c.Bank.Currency = eur },
			posting.Hold,
		},
		{
			"bank transaction outside window",
			func(c *posting.Candidate) {
				c.Bank.Date = "2026-03-16"
				c.Entry.Date = c.Bank.Date
			},
			posting.Hold,
		},
		{"multiple drafts", func(c *posting.Candidate) {
			c.Bank.JournalEntries = append(c.Bank.JournalEntries, c.Bank.JournalEntries[0])
		}, posting.Hold},
		{
			"bank agent busy",
			func(c *posting.Candidate) { c.Bank.AgentProcessing = new(true) },
			posting.Hold,
		},
		{
			"unknown bank agent state",
			func(c *posting.Candidate) { c.Bank.AgentProcessing = nil },
			posting.Hold,
		},
		{"unknown bank state", func(c *posting.Candidate) { c.Bank.State = "" }, posting.Hold},
	})
}

func TestVoucherJournalMatch(t *testing.T) {
	t.Parallel()

	checkReadiness(t, []readinessCase{
		{"mismatched expense account", func(c *posting.Candidate) {
			linkAttachment(c)
			c.Entry.Lines[0].AccountID = supplierID
		}, posting.Hold},
		{
			"VAT treatment differs",
			func(c *posting.Candidate) {
				linkAttachment(c)
				c.Entry.Lines[0].VATCode = nil
			},
			posting.Hold,
		},
		{"fraction of a cent", func(c *posting.Candidate) {
			c.Entry.Lines[0].Amount = json.Number("123.441")
		}, posting.Hold},
		{
			"journal unbalanced",
			func(c *posting.Candidate) { c.Entry.Lines[1].Amount = "-123.45" },
			posting.Hold,
		},
		{"year closed", func(c *posting.Candidate) { c.Years[0].Closed = new(true) }, posting.Hold},
		{"year missing", func(c *posting.Candidate) { c.Years = nil }, posting.Hold},
		{"draft names a different supplier", func(c *posting.Candidate) {
			c.Entry.ContactID = draftID
		}, posting.Hold},
		{"uncoded local draft with an exact bank match", func(c *posting.Candidate) {
			c.Entry.ContactID, c.Entry.Lines = "", nil
		}, posting.Attach},
	})
}

func TestBookingNeedsEveryApprovedFact(t *testing.T) {
	t.Parallel()

	cases := map[string]func(*posting.Candidate){
		"payment above the supplier's limit": func(c *posting.Candidate) { c.Policy.MaxAmountMinor = 12343 },
		"no supplier limit":                  func(c *posting.Candidate) { c.Policy.MaxAmountMinor = 0 },
		"held receipt":                       func(c *posting.Candidate) { c.Voucher.Held = true },
		"draft without a supplier":           func(c *posting.Candidate) { c.Entry.ContactID = "" },
		"other bank account":                 func(c *posting.Candidate) { c.Policy.BankAccountID = supplierID },
		"draft dated after the payment":      func(c *posting.Candidate) { c.Entry.Date = "2026-03-04" },
		"receipt without its VAT":            func(c *posting.Candidate) { c.Voucher.VATStated = false },
		"receipt with no VAT charged":        func(c *posting.Candidate) { c.Voucher.VATMinor = 0 },
		"tiny receipt with no VAT charged": func(c *posting.Candidate) {
			c.Voucher.AmountMinor, c.Voucher.VATMinor = 5, 0
			c.Entry.Lines[0].Amount, c.Entry.Lines[1].Amount, c.Bank.Amount = "0.05", "-0.05", "-0.05"
		},
		"receipt with other VAT": func(c *posting.Candidate) { c.Voucher.VATMinor = 2471 },
	}

	tests := make([]readinessCase, 0, len(cases))
	for name, change := range cases {
		tests = append(tests, readinessCase{name, func(c *posting.Candidate) {
			linkAttachment(c)
			change(c)
		}, posting.Hold})
	}

	checkReadiness(t, tests)
	checkReadiness(t, []readinessCase{
		{"payment at the supplier's limit", func(c *posting.Candidate) {
			linkAttachment(c)
			c.Policy.MaxAmountMinor = 12344
		}, posting.Book},
		{"VAT rounded per receipt line", func(c *posting.Candidate) {
			linkAttachment(c)
			c.Voucher.VATMinor = 2470
		}, posting.Book},
	})
}

func TestForeignPaymentsNeedAPlausibleRate(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		currency, rate, total string
		want                  posting.Action
	}{
		{usd, "25", "-2500.00", posting.Hold},
		{usd, "1", "-100.00", posting.Hold},
		{usd, "6.80", "-680.00", posting.Attach},
		{eur, "7.46", "-746.00", posting.Attach},
		{eur, "6.80", "-680.00", posting.Hold},
		{"GBP", "8.60", "-860.00", posting.Attach},
		{"GBP", "12", "-1200.00", posting.Hold},
		{sek, "0.68", "-68.00", posting.Attach},
		{"NOK", "0.64", "-64.00", posting.Attach},
		{"NOK", "6.40", "-640.00", posting.Hold},
	} {
		t.Run(test.currency+" at "+test.rate, func(t *testing.T) {
			t.Parallel()

			current := candidate()
			useForeignCurrency(&current)

			current.Policy.MaxAmountMinor = 1_000_000
			current.Voucher.Currency, current.Entry.Lines[0].Currency = test.currency, test.currency
			current.Entry.Lines[0].Rate = json.Number(test.rate)
			current.Entry.Lines[1].Amount = json.Number(test.total)
			current.Bank.Amount = json.Number(test.total)

			if got := posting.NextAction(current); got != test.want {
				t.Fatalf("NextAction() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestVoucherCardAndForeignCurrencyMatch(t *testing.T) {
	t.Parallel()

	checkReadiness(t, []readinessCase{
		{"approved card match without reference", useCard, posting.Attach},
		{"approved card merchant with an exact bank reference", func(c *posting.Candidate) {
			c.Policy.AllowCardMatch = true
		}, posting.Attach},
		{"approved card merchant with a different bank reference", func(c *posting.Candidate) {
			c.Policy.AllowCardMatch = true
			c.Bank.PaymentReference = "another-receipt"
		}, posting.Hold},
		{"card date outside the shorter window", func(c *posting.Candidate) {
			useCard(c)
			c.Bank.Date = "2026-03-07"
			c.Entry.Date = c.Bank.Date
		}, posting.Hold},
		{"bank and draft confirm converted total", useForeignCurrency, posting.Attach},
		{"expense line lacks original currency", func(c *posting.Candidate) {
			useForeignCurrency(c)
			c.Entry.Lines[0].Currency = dkk
		}, posting.Hold},
		{"converted total differs from bank", func(c *posting.Candidate) {
			useForeignCurrency(c)
			c.Entry.Lines[0].Rate = "6.79"
		}, posting.Hold},
		{"uncoded foreign draft lacks conversion evidence", func(c *posting.Candidate) {
			useForeignCurrency(c)
			c.Entry.ContactID, c.Entry.Lines = "", nil
		}, posting.Hold},
	})
}

func useCard(c *posting.Candidate) {
	c.Policy.AllowCardMatch = true
	c.Bank.PaymentReference = ""
}

func TestReadyToPostRequiresAUsableDraftRevision(t *testing.T) {
	t.Parallel()

	draft := candidate()
	if !posting.ReadyToPost(draft) {
		t.Fatal("a ready draft with a strong revision was held")
	}

	for _, invalid := range []string{"", `W/"weak-version"`, "*"} {
		draft.Entry.Revision = invalid
		if posting.ReadyToPost(draft) {
			t.Errorf("a draft with unusable revision %q was counted as ready", invalid)
		}
	}
}

func useForeignCurrency(candidate *posting.Candidate) {
	const converted = "-679.12"

	candidate.Policy.MaxAmountMinor = 100_000
	candidate.Voucher.Currency = usd
	candidate.Voucher.AmountMinor = 10_000
	candidate.Bank.Amount = converted
	candidate.Entry.Lines[0].Currency = candidate.Voucher.Currency
	candidate.Entry.Lines[0].Amount = "100.00"
	candidate.Entry.Lines[0].Rate = "6.79123"
	candidate.Entry.Lines[1].Amount = converted
}

func TestVoucherAttachmentMatch(t *testing.T) {
	t.Parallel()

	checkReadiness(t, []readinessCase{
		{"attachment processing", func(c *posting.Candidate) {
			c.Attachment.Status = "processing_ocr"
		}, posting.Hold},
		{"attachment swapped", func(c *posting.Candidate) {
			c.Attachment.ContentSHA256 = "31126155e40e543cf45b42eaf405e5f1258d23cef5785831e01e4624463afab6d"
		}, posting.Hold},
		{"attachment has another journal entry", func(c *posting.Candidate) {
			c.Attachment.JournalEntryIDs = []string{supplierID}
		}, posting.Hold},
		{"draft already has another voucher", func(c *posting.Candidate) {
			c.Entry.Attachment = &numina.AttachmentLink{ID: supplierID}
		}, posting.Hold},
		{"voucher link unconfirmed", func(c *posting.Candidate) {
			c.Entry.Attachment = &numina.AttachmentLink{ID: documentID}
		}, posting.Hold},
	})
}

func checkReadiness(t *testing.T, tests []readinessCase) {
	t.Helper()

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			current := candidate()
			test.change(&current)

			if got := posting.NextAction(current); got != test.want {
				t.Fatalf("NextAction() = %v, want %v", got, test.want)
			}
		})
	}
}

func candidate() posting.Candidate {
	return posting.Candidate{
		UniqueMatch: true,
		Voucher: posting.Voucher{
			AttachmentID: documentID,
			SHA256:       receiptHash,
			PaymentRef:   paymentRef,
			AmountMinor:  12344,
			Currency:     dkk,
			Date:         "2026-03-01",
			VATMinor:     2469,
			VATStated:    true,
			Held:         false,
		},
		Policy: posting.SupplierPolicy{
			ContactID:      supplierID,
			Counterparty:   counterparty,
			ExpenseAccount: expense,
			ExpenseVAT:     "I25",
			BankAccountID:  bankAccount,
			MaxAmountMinor: 50000,
			AllowCardMatch: false,
		},
		Bank: numina.BankTransaction{
			ID: bankID, AccountID: bankAccount, LedgerAccountNumber: 55000,
			Date: "2026-03-03", Amount: bankCredit, Currency: dkk, Counterparty: counterparty,
			PaymentReference: paymentRef, State: "reconciled", AgentProcessing: new(false),
			JournalEntries: []numina.JournalLink{{ID: draftID, State: draftState}},
		},
		Entry: fixtureJournal(),
		Attachment: numina.Attachment{
			ID: documentID, Status: "processed", ContentSHA256: receiptHash, FileCount: 1,
			Empty: new(false), JournalEntryIDs: []string{}, BookedAccountingYear: "",
		},
		Years: []numina.AccountingYear{
			{Start: "2026-01-01", End: "2026-12-31", Closed: new(false)},
		},
		VAT: purchaseVAT("I25", "standard", "gross", "25"),
	}
}

func purchaseVAT(code, treatment, basis string, rate json.Number) numina.VATCode {
	return numina.VATCode{
		Code: code, Direction: "purchase", Treatment: treatment, AmountBasis: basis, Rate: rate,
	}
}

func fixtureJournal() numina.JournalEntry {
	return numina.JournalEntry{
		ID: draftID, Date: "2026-03-03", ContactID: supplierID, State: draftState, Status: "open",
		InvoiceID: "", Attachment: nil, Revision: `"fixture-revision-before-attach"`,
		Lines: []numina.JournalLine{
			{
				AccountID:     expense,
				AccountNumber: 3600,
				VATCode:       new("I25"),
				Amount:        grossDKK,
				AmountDKK:     grossDKK,
				Currency:      dkk,
				Rate:          "1",
			},
			{
				AccountID:     bankAccount,
				AccountNumber: 55000,
				VATCode:       nil,
				Amount:        bankCredit,
				AmountDKK:     bankCredit,
				Currency:      dkk,
				Rate:          "1",
			},
		},
	}
}

func linkAttachment(c *posting.Candidate) {
	c.Entry.Attachment = &numina.AttachmentLink{ID: documentID}
	c.Attachment.JournalEntryIDs = []string{draftID}
}
