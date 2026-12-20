package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/bookkeeper/internal/stripefees"
)

const (
	fixtureCompany = "00000000-0000-4000-8000-000000000025"
	fixtureRef     = "bookkeeper:stripe-fee:txn_fixture_1"
	fixtureEntry   = `{"id":"fixture-entry","external_reference":"` + fixtureRef + `",
		"date":"2026-02-02","status":"open","state":"draft",
		"lines":[{"account_number":3330,"amount":3.59,"amount_dkk":3.59,"currency_code":"DKK","vat_code":null},
		         {"account_number":6600,"amount":-3.59,"amount_dkk":-3.59,"currency_code":"DKK","vat_code":null}]}`
)

type stripeFeeTransport struct {
	target *url.URL
}

func (transport stripeFeeTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	local := request.Clone(request.Context())
	local.URL.Scheme, local.URL.Host = transport.target.Scheme, transport.target.Host

	response, err := http.DefaultTransport.RoundTrip(local)
	if err != nil {
		return nil, fmt.Errorf("fixture transport: %w", err)
	}

	return response, nil
}

type stripeFeeFixture struct {
	client      *http.Client
	reads       atomic.Int32
	writes      atomic.Int32
	deleted     atomic.Bool
	unconfirmed atomic.Bool
}

func newStripeFeeFixture(t *testing.T) *stripeFeeFixture {
	t.Helper()

	var fixture stripeFeeFixture

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/balance_transactions", fixture.ledger(t))
	mux.HandleFunc("GET /v1/me", func(response http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(response, `{"auth_type":"oauth","company":{"id":"`+fixtureCompany+
			`"},"scopes":["journal:read","journal:write"]}`)
	})
	mux.HandleFunc("POST /v1/journal-entries", fixture.createDraft(t))
	mux.HandleFunc(
		"GET /v1/journal-entries",
		func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Query().Get("external_reference") != fixtureRef {
				t.Error("replay did not look up the original draft")
			}

			entry := ""
			if fixture.writes.Load() != 0 && !fixture.deleted.Load() {
				entry = fixtureEntry
			}

			_, _ = io.WriteString(response, `{"has_more":false,"journal_entries":[`+entry+`]}`)
		},
	)

	fixture.client = newStripeFeeTestClient(t, mux)

	return &fixture
}

func newStripeFeeTestClient(t *testing.T, handler http.Handler) *http.Client {
	t.Helper()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	client := newHTTPClient()
	client.Transport = stripeFeeTransport{target: target}

	return client
}

func (fixture *stripeFeeFixture) ledger(t *testing.T) http.HandlerFunc {
	t.Helper()

	return func(response http.ResponseWriter, request *http.Request) {
		fixture.reads.Add(1)

		query := request.URL.Query()
		if query.Get("created[gte]") != "1769904000" || query.Get("created[lt]") != "1772323200" {
			t.Error("Stripe request missed the explicit reporting window")
		}

		switch query.Get("starting_after") {
		case "":
			_, _ = io.WriteString(
				response,
				`{"has_more":true,"data":[{"id":"txn_fixture_1","reporting_category":"charge",
				"currency":"dkk","status":"available","created":1769990400,"amount":20000,"fee":359,"net":19641,
				"fee_details":[{"type":"stripe_fee","currency":"dkk","amount":359}]}]}`,
			)
		case "txn_fixture_1":
			_, _ = io.WriteString(
				response,
				`{"has_more":false,"data":[{"id":"txn_fixture_2","reporting_category":"payout",
				"currency":"dkk","status":"available","created":1769990400,"amount":-19641,"fee":0,"net":-19641}]}`,
			)
		default:
			t.Error("Stripe request did not continue from the previous page")
			response.WriteHeader(http.StatusBadRequest)
		}
	}
}

func (fixture *stripeFeeFixture) createDraft(t *testing.T) http.HandlerFunc {
	t.Helper()

	return func(response http.ResponseWriter, request *http.Request) {
		checkFeeDraft(t, request)

		if fixture.writes.Add(1) > 1 {
			t.Error("the importer sent a second draft")
			response.WriteHeader(http.StatusConflict)

			return
		}

		response.WriteHeader(http.StatusCreated)

		if !fixture.unconfirmed.Load() {
			_, _ = io.WriteString(response, fixtureEntry)
		}
	}
}

func TestStripeFeeSyncHelp(t *testing.T) {
	t.Parallel()

	assertFeeRun(
		t, newHTTPClient(), []string{"sync-stripe-fees", "--help"}, 0, "Usage of sync-stripe-fees:",
	)
}

func TestStripeFeeSyncDryRunAndReplay(t *testing.T) {
	t.Parallel()

	fixture := newStripeFeeFixture(t)
	args := feeReadArgs(t)

	assertFeeRun(t, fixture.client, args, 0, `"eligible":1`)

	if fixture.writes.Load() != 0 || fixture.reads.Load() != 2 {
		t.Fatal("dry run must read both pages without writing")
	}

	args = append(args, feeWriteArgs(t, fixtureCompany)...)
	assertFeeRun(t, fixture.client, args, 0, `"drafted":1`)
	assertFeeRun(t, fixture.client, args, 0, `"existing":1`)
	assertFeeRun(t, fixture.client, args, 0, `"existing":1`)

	if fixture.writes.Load() != 1 {
		t.Fatal("replaying a recorded fee created a second draft")
	}
}

func TestStripeFeeSyncDoesNotRecreateDeletedDraft(t *testing.T) {
	t.Parallel()

	fixture := newStripeFeeFixture(t)
	args := append(feeReadArgs(t), feeWriteArgs(t, fixtureCompany)...)
	assertFeeRun(t, fixture.client, args, 0, `"drafted":1`)
	fixture.deleted.Store(true)
	assertFeeRun(t, fixture.client, args, 1, `"review":1`)

	if fixture.writes.Load() != 1 {
		t.Fatal("a deleted draft was sent again")
	}
}

func TestStripeFeeSyncConfirmsInterruptedSubmissionWithoutAnotherWrite(t *testing.T) {
	t.Parallel()

	fixture := newStripeFeeFixture(t)
	args := append(feeReadArgs(t), feeWriteArgs(t, fixtureCompany)...)

	fixture.unconfirmed.Store(true)
	assertFeeRun(t, fixture.client, args, 1, "could not confirm")
	assertFeeRun(t, fixture.client, args, 0, `"existing":1`)

	if fixture.writes.Load() != 1 {
		t.Fatal("an interrupted confirmation led to another draft")
	}
}

func TestStripeFeeSyncRefusesAnUnprovisionedRegister(t *testing.T) {
	t.Parallel()

	fixture := newStripeFeeFixture(t)
	args := append(feeReadArgs(t), feeWriteArgs(t, fixtureCompany)...)
	args = append(args, "--fee-register-dir", t.TempDir())
	assertFeeRun(t, fixture.client, args, 1, "stripe fee register unavailable")

	if fixture.writes.Load() != 0 {
		t.Fatal("a draft was sent with an unprovisioned register")
	}
}

func TestStripeFeeSyncRejectsWrongCompany(t *testing.T) {
	t.Parallel()

	fixture := newStripeFeeFixture(t)
	args := append(feeReadArgs(t), feeWriteArgs(t, "00000000-0000-4000-8000-000000000026")...)
	assertFeeRun(t, fixture.client, args, 1, "configured company")

	if fixture.writes.Load() != 0 {
		t.Fatal("a draft was sent to the wrong company")
	}
}

func TestStripeFeeLedgerDefersUnsupportedFeeBreakdowns(t *testing.T) {
	t.Parallel()

	const (
		noExchangeRate = "null"
		validDetails   = `[{"type":"stripe_fee","currency":"dkk","amount":359}]`
	)

	since := time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)
	until := since.AddDate(0, 1, 0)

	for _, test := range []struct {
		name         string
		exchangeRate string
		feeDetails   string
		wantFees     int
		wantDeferred int
	}{
		{"valid DKK fee", noExchangeRate, validDetails, 1, 0},
		{"currency conversion", "1.25", validDetails, 0, 1},
		{"mixed fee types", noExchangeRate, `[{"type":"stripe_fee","currency":"dkk","amount":300},
			{"type":"tax_fee","currency":"dkk","amount":59}]`, 0, 1},
		{"detail total differs from fee", noExchangeRate, `[{"type":"stripe_fee","currency":"dkk","amount":358}]`, 0, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ledger := http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(
					response,
					`{"has_more":false,"data":[{"id":"txn_fee_fixture",
					"reporting_category":"charge","currency":"dkk","status":"available",
					"created":1769990400,"amount":20000,"fee":359,"net":19641,
					"exchange_rate":%s,"fee_details":%s}]}`,
					test.exchangeRate,
					test.feeDetails,
				)
			})
			client := newStripeFeeTestClient(t, ledger)

			result, err := stripefees.Read(t.Context(), client, "fixture", since, until)
			if err != nil {
				t.Fatal(err)
			}

			if len(result.Fees) != test.wantFees || result.Deferred != test.wantDeferred {
				t.Fatalf(
					"eligible fees = %d, deferred transactions = %d (want %d and %d)",
					len(result.Fees), result.Deferred, test.wantFees, test.wantDeferred,
				)
			}
		})
	}
}

func assertFeeRun(t *testing.T, client *http.Client, args []string, expected int, message string) {
	t.Helper()

	var output strings.Builder

	exit := run(t.Context(), args, &output, client)
	if exit != expected || !strings.Contains(output.String(), message) {
		t.Fatalf(
			"wanted status %d and %q, got status %d: %s",
			expected,
			message,
			exit,
			output.String(),
		)
	}
}

func feeReadArgs(t *testing.T) []string {
	t.Helper()

	stripeKey := feeSecretFile(t, "stripe", "rk_"+"test_"+"fixture")

	return []string{
		"sync-stripe-fees",
		"--stripe-key-file",
		stripeKey,
		"--since",
		"2026-02-01",
		"--until",
		"2026-03-01",
	}
}

func feeWriteArgs(t *testing.T, company string) []string {
	t.Helper()

	register := feeRegisterFixtureDir(t, company)

	return []string{
		"--write-drafts",
		"--fee-register-dir",
		register,
		"--numina-token-file",
		feeSecretFile(t, "numina", "fixture-access-token"),
		"--numina-company-id",
		company,
		"--stripe-balance-account",
		"6600",
		"--stripe-fee-account",
		"3330",
	}
}

func feeSecretFile(t *testing.T, name, token string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)

	err := os.WriteFile(path, []byte(token+"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return path
}

func checkFeeDraft(t *testing.T, request *http.Request) {
	t.Helper()

	var draft struct {
		Date      string `json:"date"`
		Reference string `json:"external_reference"` //nolint:tagliatelle // Numina's wire name.
		Lines     []struct {
			Account int         `json:"account_number"` //nolint:tagliatelle // Numina's wire name.
			Amount  json.Number `json:"amount"`
		} `json:"lines"`
	}

	err := json.NewDecoder(request.Body).Decode(&draft)
	if err != nil {
		t.Errorf("could not read the draft: %v", err)

		return
	}

	if draft.Date != "2026-02-02" || draft.Reference != fixtureRef ||
		request.Header.Get("Idempotency-Key") != fixtureRef {
		t.Error("draft did not carry the original date and stable identity")
	}

	if len(draft.Lines) != 2 || draft.Lines[0].Account != 3330 || draft.Lines[0].Amount != "3.59" ||
		draft.Lines[1].Account != 6600 || draft.Lines[1].Amount != "-3.59" {
		t.Error("draft did not debit fees and credit clearing for the exact amount")
	}
}
