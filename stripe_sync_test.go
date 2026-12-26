package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	fixtureStripeKey  = "rk_test_fixture"
	fixtureJournalKey = "fixture-journal-key"
	journalProfile    = `{"auth_type":"api_key","user":null,"company":{"id":"` + fixtureCompanyID +
		`"},"scopes":["journal:write","journal:read","contacts:read","bank:read"]}`
	danishInvoice = `{"number":"A-1","status":"paid","currency":"dkk","livemode":false,` +
		`"total":10000,"total_excluding_tax":8000,"amount_paid":10000,` +
		`"customer_tax_exempt":"none","customer_tax_ids":[],"effective_at":ISSUED,"total_taxes":[` +
		`{"taxability_reason":"standard_rated","tax_rate_details":{"tax_rate":"txr_danish"}}],` +
		`"invoice_pdf":"PDFURL"}`
	euInvoice = `{"number":"A-2","status":"paid","currency":"dkk","livemode":false,` +
		`"total":8000,"total_excluding_tax":8000,"amount_paid":8000,` +
		`"customer_tax_exempt":"reverse","customer_tax_ids":[{"type":"eu_vat",` +
		`"value":"SE123456789001"}],"effective_at":ISSUED,"total_taxes":[],"invoice_pdf":"PDFURL"}`
)

// books is a stand-in for Stripe and Numina in one server, which remembers the drafts it got.
type books struct {
	*httptest.Server

	mu        sync.Mutex
	movements []string
	invoice   string
	bank      string
	held      map[string]string // reference to state
	documents int
	drafts    []map[string]any
	refuse    int // status for the next attachment, 0 to accept
	profile   string
	issued    time.Time
	from      string // the created[gte] Stripe was asked for
}

func newBooks(t *testing.T, invoice string, movements ...string) *books {
	t.Helper()

	fake := &books{
		Server:    nil,
		mu:        sync.Mutex{},
		movements: movements,
		invoice:   invoice,
		bank:      `[]`,
		held:      map[string]string{},
		documents: 0,
		drafts:    nil,
		refuse:    0,
		profile:   journalProfile,
		from:      "",
		issued:    recently(),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/balance_transactions", fake.balance)
	mux.HandleFunc("GET /v1/invoice_payments", fake.payment)
	mux.HandleFunc("GET /invoice.pdf", func(writer http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" {
			t.Error("the invoice link must not get the Stripe key")
		}

		_, _ = io.WriteString(writer, "%PDF-1.7")
	})
	mux.HandleFunc("GET /v1/me", func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(writer, fake.profile)
	})
	mux.HandleFunc("GET /v1/contacts", func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(writer,
			`{"contacts":[{"id":"contact-se","vat_number":"SE 123456789001"},`+
				`{"id":"contact-xi","vat_number":"XI123456789"},`+
				`{"id":"contact-dk","vat_number":"DK12345678"}],"has_more":false}`)
	})
	mux.HandleFunc("GET /v1/bank-transactions", fake.deposits)
	mux.HandleFunc("GET /v1/journal-entries", fake.find)
	mux.HandleFunc("POST /v1/journal-entries", fake.create)
	mux.HandleFunc("POST /v1/journal-entries/{id}/attachments", fake.attach)

	fake.Server = httptest.NewServer(mux)
	t.Cleanup(fake.Close)

	return fake
}

func (b *books) balance(writer http.ResponseWriter, req *http.Request) {
	// One movement a page, newest first, so every test also walks the pages.
	index := 0

	b.from = req.URL.Query().Get("created[gte]")

	after := req.URL.Query().Get("starting_after")
	if after != "" {
		index = 1 + slices.IndexFunc(b.movements, func(movement string) bool {
			return strings.Contains(movement, `"`+after+`"`)
		})
	}

	_, _ = fmt.Fprintf(writer, `{"data":[%s],"has_more":%t}`,
		b.movements[index], index < len(b.movements)-1)
}

func (b *books) payment(writer http.ResponseWriter, _ *http.Request) {
	data := ""
	if b.invoice != "" {
		data = `{"invoice":` + strings.NewReplacer("PDFURL", b.URL+"/invoice.pdf",
			"ISSUED", strconv.FormatInt(b.issued.Unix(), 10)).Replace(b.invoice) + `}`
	}

	_, _ = io.WriteString(writer, `{"data":[`+data+`],"has_more":false}`)
}

func (b *books) deposits(writer http.ResponseWriter, req *http.Request) {
	if req.URL.Query().Get("amount_min") != "95.00" ||
		req.URL.Query().Get("state") != "unreconciled" {
		http.Error(writer, "", http.StatusBadRequest)

		return
	}

	_, _ = io.WriteString(writer, `{"bank_transactions":`+b.bank+`}`)
}

func (b *books) find(writer http.ResponseWriter, req *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()

	reference := req.URL.Query().Get("external_reference")
	entries := []map[string]any{}

	if state, ok := b.held[reference]; ok {
		entry := map[string]any{
			"id": "entry", "state": state, "external_reference": reference, "attachment": nil,
		}
		if b.documents > 0 {
			entry["attachment"] = map[string]string{"id": "document"}
		}

		entries = append(entries, entry)
	}

	err := json.NewEncoder(writer).Encode(map[string]any{"journal_entries": entries})
	if err != nil {
		http.Error(writer, "", http.StatusInternalServerError)
	}
}

func (b *books) create(writer http.ResponseWriter, req *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()

	var draft map[string]any

	decoder := json.NewDecoder(req.Body)
	decoder.UseNumber()

	if decoder.Decode(&draft) != nil {
		http.Error(writer, "", http.StatusBadRequest)

		return
	}

	reference, _ := draft["external_reference"].(string)
	if reference == "" {
		http.Error(writer, "", http.StatusBadRequest)

		return
	}

	b.held[reference] = "draft"
	b.drafts = append(b.drafts, draft)

	writer.WriteHeader(http.StatusCreated)
	_, _ = io.WriteString(writer, `{"id":"entry"}`)
}

func (b *books) attach(writer http.ResponseWriter, req *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.refuse != 0 {
		http.Error(writer, "private response text", b.refuse)

		return
	}

	if req.FormValue("run_ocr") != "false" {
		http.Error(writer, "", http.StatusBadRequest)

		return
	}

	b.documents++

	writer.WriteHeader(http.StatusCreated)
}

// run syncs once and returns the exit code and the logged summary.
func (b *books) run(t *testing.T, extra ...string) (int, map[string]int, string) {
	t.Helper()

	var out bytes.Buffer

	code := run(context.Background(), append([]string{
		"sync-stripe",
		"--stripe-url", b.URL,
		numinaURLArg, b.URL,
		"--stripe-key-file", secret(t, fixtureStripeKey),
		numinaFileArg, secret(t, fixtureJournalKey),
		numinaCompanyArg, fixtureCompanyID,
		sinceArg, time.Now().AddDate(0, 0, -20).Format(dayLayout),
		"--balance-account", "5800",
		"--fee-account", "3000",
		"--sales-account", "1010",
		"--eu-sales-account", "1026",
		"--sales-tax-rate", "txr_danish",
	}, extra...), &out, newHTTPClient())

	var last struct {
		Summary map[string]int `json:"summary"`
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	_ = json.Unmarshal([]byte(lines[len(lines)-1]), &last)

	return code, last.Summary, out.String()
}

// draftLines renders a draft's lines as "account amount vat", which is easy to compare.
func (b *books) draftLines(t *testing.T, index int) string {
	t.Helper()

	if index >= len(b.drafts) {
		t.Fatalf("expected at least %d drafts, got %d", index+1, len(b.drafts))
	}

	lines, _ := b.drafts[index]["lines"].([]any)
	parts := make([]string, 0, len(lines))

	for _, line := range lines {
		fields, _ := line.(map[string]any)
		part := fmt.Sprintf("%v %v", fields["account_number"], fields["amount"])

		if code, ok := fields["vat_code"]; ok {
			part += fmt.Sprintf(" %v", code)
		}

		parts = append(parts, part)
	}

	return strings.Join(parts, "; ")
}

func movement(name, kind string, created time.Time, amount, fee int, source string) string {
	return fmt.Sprintf(`{"id":"txn_%s","type":%q,"currency":"dkk","created":%d,"amount":%d,`+
		`"fee":%d,"source":%s}`, name, kind, created.Unix(), amount, fee, source)
}

const paidBy = `{"payment_intent":"pi_1","livemode":false}`

// recently is inside the lookback, and long enough ago that a review item no longer fails the run.
func recently() time.Time { return time.Now().AddDate(0, 0, -10) }

func TestSyncStripeDraftsASaleItsRefundAndAFee(t *testing.T) {
	t.Parallel()

	fake := newBooks(t, danishInvoice,
		movement("fee", "stripe_fee", recently(), -70, 0, "null"),
		movement("refund", "refund", recently(), -2500, 0, paidBy),
		movement("sale", "charge", recently(), 10000, 330, paidBy))

	code, sum, out := fake.run(t, "--service-fee-vat-code", "IEUY")
	if code != 0 || sum["drafted"] != 3 || fake.documents != 1 {
		t.Fatalf("expected three drafts and one document: %d %s", code, out)
	}

	for index, want := range []string{
		"1010 -100.00 U25; 5800 96.70; 3000 3.30",
		"1010 25.00 U25; 5800 -25.00",
		"3000 0.70 IEUY; 5800 -0.70",
	} {
		if got := fake.draftLines(t, index); got != want {
			t.Errorf("draft %d: got %q, want %q", index, got, want)
		}
	}

	code, sum, out = fake.run(t, "--service-fee-vat-code", "IEUY")
	if code != 0 || sum["existing"] != 3 || len(fake.drafts) != 3 || fake.documents != 1 {
		t.Fatalf("a second run must change nothing: %d %s", code, out)
	}
}

func TestSyncStripeBooksAnEUCompanyWithoutVATOnItsContact(t *testing.T) {
	t.Parallel()

	fake := newBooks(t, euInvoice, movement("sale", "charge", recently(), 8000, 300, paidBy))

	code, _, out := fake.run(t)
	if code != 0 || fake.draftLines(t, 0) != "1026 -80.00 UEUY; 5800 77.00; 3000 3.00" ||
		fake.drafts[0]["contact_id"] != "contact-se" {
		t.Fatalf("unexpected EU sale: %d %v %s", code, fake.drafts, out)
	}
}

func TestSyncStripeMatchesAPayoutToItsBankLine(t *testing.T) {
	t.Parallel()

	arrival := time.Now().AddDate(0, 0, -3)
	source := fmt.Sprintf(`{"arrival_date":%d,"livemode":false}`, arrival.Unix())
	fake := newBooks(t, "", movement("payout", "payout", arrival, -9500, 0, source))

	code, sum, out := fake.run(t)
	if code != 0 || sum["waiting"] != 1 || len(fake.drafts) != 0 {
		t.Fatalf("a payout that is not in the bank yet must wait: %d %s", code, out)
	}

	date := func(days int) string { return arrival.AddDate(0, 0, days).Format(dayLayout) }
	line := `{"id":%q,"ledger_account_number":%d,"currency":%q,"agent_processing":%t,` +
		`"date":%q,"journal_entries":[%s]}`
	fake.bank = "[" + strings.Join([]string{
		fmt.Sprintf(line, "newest", 5820, "DKK", false, date(3), ""),
		fmt.Sprintf(line, "oldest", 5820, "DKK", false, date(2), ""),
		fmt.Sprintf(line, "busy", 5830, "DKK", true, date(1), ""),
		fmt.Sprintf(
			line,
			"explained",
			5830,
			"DKK",
			false,
			date(0),
			`{"id":"entry","state":"draft"}`,
		),
		fmt.Sprintf(line, "other-currency", 5830, "EUR", false, date(-1), ""),
	}, ",") + "]"

	fake.checkPayoutOnce(t, "oldest")

	if fake.draftLines(t, 0) != "5820 95.00; 5800 -95.00" || fake.drafts[0]["date"] != date(2) {
		t.Fatal("unexpected payout lines or date")
	}
}

func TestSyncStripeReviewsConflictingPayoutAccounts(t *testing.T) {
	t.Parallel()

	arrival := time.Now().AddDate(0, 0, -3)
	source := fmt.Sprintf(`{"arrival_date":%d,"livemode":false}`, arrival.Unix())
	payout := movement("payout", "payout", arrival, -9500, 0, source)
	line := func(id string, account, days int) string {
		return fmt.Sprintf(`{"id":%q,"ledger_account_number":%d,`+
			`"currency":"DKK","date":%q,"journal_entries":[]}`,
			id, account, arrival.AddDate(0, 0, days).Format(dayLayout))
	}

	for name, deposits := range map[string][]string{
		"one order":        {line("new", 5820, 1), line("old", 5830, 0)},
		"other order":      {line("new", 5830, 1), line("old", 5820, 0)},
		"oldest two agree": {line("new", 5830, 1), line("middle", 5820, 0), line("old", 5820, -1)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := newBooks(t, "", payout)
			fake.bank = "[" + strings.Join(deposits, ",") + "]"

			for range 2 {
				code, sum, out := fake.run(t)
				if code != 1 || sum["review"] != 1 || sum["newReview"] != 1 ||
					len(fake.drafts) != 0 {
					t.Fatalf("expected review without a draft: %d %s", code, out)
				}
			}

			// Once only one eligible deposit remains, link it exactly once.
			fake.bank = "[" + deposits[0] + "]"

			fake.checkPayoutOnce(t, "new")
		})
	}
}

func (b *books) checkPayoutOnce(t *testing.T, bankLine string) {
	t.Helper()

	for _, outcome := range []string{"drafted", "existing"} {
		code, sum, out := b.run(t)
		if code != 0 || sum[outcome] != 1 || len(b.drafts) != 1 ||
			b.drafts[0]["bank_transaction_id"] != bankLine {
			t.Fatalf("expected one linked draft: %d %s", code, out)
		}
	}
}

func TestSyncStripeUsesTheDanishDay(t *testing.T) {
	t.Parallel()

	// 23:30 UTC is already the next day in Denmark, which can be another VAT period.
	late := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -5).Add(-30 * time.Minute)
	fake := newBooks(t, danishInvoice, movement("sale", "charge", late, 10000, 330, paidBy))
	fake.issued = late

	fake.run(t)

	if want := late.AddDate(0, 0, 1).Format(dayLayout); fake.drafts[0]["date"] != want {
		t.Fatalf("got %v, want %s", fake.drafts[0]["date"], want)
	}
}

func TestSyncStripeLeavesUnclearMovementsForReview(t *testing.T) {
	t.Parallel()

	sale := movement("sale", "charge", recently(), 10000, 330, paidBy)

	for name, test := range map[string]struct{ invoice, movement string }{
		"no invoice":  {"", sale},
		"partly paid": {strings.Replace(danishInvoice, `"amount_paid":10000`, `"amount_paid":9000`, 1), sale},
		"paid less than the total": {
			strings.Replace(danishInvoice, `"amount_paid":10000`, `"amount_paid":9000`, 1),
			movement("sale", "charge", recently(), 9000, 330, paidBy),
		},
		"unpaid invoice":        {strings.Replace(danishInvoice, `"paid",`, `"open",`, 1), sale},
		"refund above the sale": {danishInvoice, movement("r", "refund", recently(), -12000, 0, paidBy)},
		"other amount":          {danishInvoice, movement("sale", "charge", recently(), 9000, 330, paidBy)},
		"other VAT rate":        {strings.Replace(danishInvoice, ":8000", ":8500", 1), sale},
		"no VAT, no proof":      {strings.Replace(danishInvoice, ":8000", ":10000", 1), sale},
		"unknown contact": {
			strings.Replace(euInvoice, "SE123456789001", "SE999999999901", 1),
			movement("sale", "charge", recently(), 8000, 300, paidBy),
		},
		"Danish reverse charge": {
			strings.Replace(euInvoice, "SE123456789001", "DK12345678", 1),
			movement("sale", "charge", recently(), 8000, 300, paidBy),
		},
		"another country's 25% VAT": {strings.Replace(danishInvoice, "txr_danish", "txr_swedish", 1), sale},
		"Northern Irish reverse charge": {
			strings.Replace(euInvoice, "SE123456789001", "XI123456789", 1),
			movement("sale", "charge", recently(), 8000, 300, paidBy),
		},
		"payout failed":       {"", failedPayout()},
		"dispute":             {danishInvoice, movement("x", "adjustment", recently(), -10000, 0, "null")},
		"other currency":      {danishInvoice, strings.Replace(sale, `"dkk"`, `"eur"`, 1)},
		"fee without a code":  {"", movement("fee", "stripe_fee", recently(), -70, 0, "null")},
		"payout never landed": {"", overduePayout()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := newBooks(t, test.invoice, test.movement)

			code, sum, out := fake.run(t)
			if code != 0 || sum["review"] != 1 || len(fake.drafts) != 0 {
				t.Fatalf("expected one review item and no draft: %d %s", code, out)
			}
		})
	}
}

func failedPayout() string {
	return movement("payout", "payout", recently(), -9500, 0,
		fmt.Sprintf(`{"arrival_date":%d,"status":"failed"}`, recently().Unix()))
}

func overduePayout() string {
	arrival := time.Now().AddDate(0, 0, -15)

	return movement("payout", "payout", arrival, -9500, 0,
		fmt.Sprintf(`{"arrival_date":%d}`, arrival.Unix()))
}

func TestSyncStripeFailsTheRunForANewReviewItem(t *testing.T) {
	t.Parallel()

	fake := newBooks(
		t,
		"",
		movement("sale", "charge", time.Now().AddDate(0, 0, -6), 10000, 330, paidBy),
	)

	if code, sum, out := fake.run(t); code != 1 || sum["newReview"] != 1 {
		t.Fatalf("a new review item must raise an alert: %d %s", code, out)
	}
}

func TestSyncStripeAttachesAMissedInvoiceNextTime(t *testing.T) {
	t.Parallel()

	fake := newBooks(t, danishInvoice, movement("sale", "charge", recently(), 10000, 330, paidBy))
	fake.refuse = http.StatusInternalServerError

	code, sum, out := fake.run(t)
	if code != 1 || sum["failed"] != 1 || strings.Contains(out, "private response text") {
		t.Fatalf("a failed document must fail the run quietly: %d %s", code, out)
	}

	fake.refuse = 0

	code, _, out = fake.run(t)
	if code != 0 || fake.documents != 1 || len(fake.drafts) != 1 {
		t.Fatalf("the next run must only add the document: %d %s", code, out)
	}
}

func TestSyncStripeLeavesADeletedBookedEntryAlone(t *testing.T) {
	t.Parallel()

	fake := newBooks(t, danishInvoice, movement("sale", "charge", recently(), 10000, 330, paidBy))
	fake.held["stripe:txn_sale"] = "canceled"

	code, sum, out := fake.run(t)
	if code != 0 || sum["existing"] != 1 || len(fake.drafts) != 0 || fake.documents != 0 {
		t.Fatalf("a deleted booked entry must not come back: %d %s", code, out)
	}
}

func TestSyncStripeRefusesUnsafeSettings(t *testing.T) {
	t.Parallel()

	sale := movement("sale", "charge", recently(), 10000, 330, paidBy)

	for name, extra := range map[string][]string{
		"test key in live mode": {"--live"},
		"no first day":          {sinceArg, ""},
		"same accounts":         {"--fee-account", "5800"},
		"no company":            {numinaCompanyArg, ""},
		"plain HTTP":            {numinaURLArg, "http://api.example.com"},
		"stray argument":        {"now"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := newBooks(t, danishInvoice, sale)
			if code, _, out := fake.run(t, extra...); code != 1 || len(fake.drafts) != 0 {
				t.Fatalf("expected a refusal: %d %s", code, out)
			}
		})
	}
}

func TestSyncStripeRefusesAKeyThatCanBook(t *testing.T) {
	t.Parallel()

	fake := newBooks(t, danishInvoice, movement("sale", "charge", recently(), 10000, 330, paidBy))
	fake.profile = strings.Replace(
		journalProfile,
		`"journal:read"`,
		`"journal:read","journal:book"`,
		1,
	)

	if code, _, out := fake.run(t); code != 1 || len(fake.drafts) != 0 ||
		!strings.Contains(out, "before reading Stripe") {
		t.Fatalf("a key that can book must be refused: %d %s", code, out)
	}
}

func TestSyncStripeRefusesLiveDataInTestMode(t *testing.T) {
	t.Parallel()

	fake := newBooks(t, danishInvoice, strings.Replace(
		movement("sale", "charge", recently(), 10000, 330, paidBy), "false", "true", 1))

	if code, _, out := fake.run(t); code != 1 || len(fake.drafts) != 0 {
		t.Fatalf("live data must stop a test run: %d %s", code, out)
	}
}

func TestSyncStripeRefusesALiveInvoiceInTestMode(t *testing.T) {
	t.Parallel()

	fake := newBooks(t, strings.Replace(danishInvoice, `"livemode":false`, `"livemode":true`, 1),
		movement("sale", "charge", recently(), 10000, 330, paidBy))

	if code, sum, out := fake.run(t); code != 1 || sum["failed"] != 1 || len(fake.drafts) != 0 {
		t.Fatalf("a live invoice must stop its draft: %d %s", code, out)
	}
}

func TestSyncStripeReadsFromTheFirstDayButNeverTheWholeHistory(t *testing.T) {
	t.Parallel()

	sale := movement("sale", "charge", recently(), 10000, 330, paidBy)

	for since, want := range map[int]int{20: 20, 100: 35} {
		fake := newBooks(t, danishInvoice, sale)
		fake.run(t, sinceArg, time.Now().AddDate(0, 0, -since).Format(dayLayout))

		from, err := strconv.ParseInt(fake.from, 10, 64)
		if err != nil {
			t.Fatal(err)
		}

		// The first day starts at midnight, so it is up to a day and an hour earlier than now.
		days := time.Since(time.Unix(from, 0)).Hours() / 24
		if days < float64(want)-0.1 || days > float64(want)+1.1 {
			t.Errorf("--since %d days ago read %.1f days, want about %d", since, days, want)
		}
	}
}

func TestSyncStripeAcceptsReverseChargeFromStripeTax(t *testing.T) {
	t.Parallel()

	invoice := strings.NewReplacer(`"customer_tax_exempt":"reverse"`, `"customer_tax_exempt":"none"`,
		`"total_taxes":[]`, `"total_taxes":[{"taxability_reason":"reverse_charge",`+
			`"tax_rate_details":{"tax_rate":"txr_zero"}}]`).
		Replace(euInvoice)
	fake := newBooks(t, invoice, movement("sale", "charge", recently(), 8000, 300, paidBy))

	if code, _, out := fake.run(t); code != 0 ||
		fake.draftLines(t, 0) != "1026 -80.00 UEUY; 5800 77.00; 3000 3.00" {
		t.Fatalf("unexpected EU sale: %d %v %s", code, fake.drafts, out)
	}
}

func TestSyncStripeLeavesAnInvoiceFromAnotherMonthForReview(t *testing.T) {
	t.Parallel()

	fake := newBooks(t, danishInvoice, movement("sale", "charge", recently(), 10000, 330, paidBy))
	fake.issued = recently().AddDate(0, 0, -31)

	if code, sum, out := fake.run(t); code != 0 || sum["review"] != 1 || len(fake.drafts) != 0 {
		t.Fatalf("the VAT may belong to an earlier period: %d %s", code, out)
	}
}
