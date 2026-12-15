package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	payoutBank        = "00000000-0000-4000-8000-000000000026"
	payoutDestination = "ba_payoutFixture"
	numinaFileOption  = "--numina-token-file"
	payoutSinceFlag   = "--since"
	payoutSinceDay    = "2026-02-01"
	payoutReadScopes  = `["bank:read"]`
	sandboxModeJSON   = "false"
)

func TestStripePayoutPlanUsageAcceptsExample(t *testing.T) {
	t.Parallel()

	var output bytes.Buffer
	run(t.Context(), nil, &output, nil)

	_, help, found := strings.Cut(output.String(), "\nbookkeeper plan-stripe-payouts ")

	example, _, ended := strings.Cut(help, " [flags]")
	if !found || !ended {
		t.Fatal("usage does not include a payout plan example")
	}

	values := strings.NewReplacer(
		"<path>", "fixture-file",
		"--stripe-payout-destination <id>", "--stripe-payout-destination "+payoutDestination,
		"<id>", fixtureCompany,
		"--since <YYYY-MM-DD>", "--since "+payoutSinceDay,
		"--until <YYYY-MM-DD>", "--until 2026-03-01",
	)

	_, err := payoutPlanFlags(strings.Fields(values.Replace(example)), io.Discard)
	if err != nil {
		t.Fatalf("payout plan example is not accepted: %v", err)
	}
}

func TestStripePayoutPlanFindsExclusiveBankMatchesWithoutWriting(t *testing.T) {
	t.Parallel()

	var stripePages, bankPages atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/me", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(
			w,
			`{"auth_type":"oauth","company":{"id":%q},"scopes":%s}`,
			fixtureCompany, payoutReadScopes,
		)
	})
	mux.HandleFunc("GET /v1/payouts", payoutPages(t, &stripePages))
	mux.HandleFunc("GET /v1/bank-transactions", bankPagesForPayouts(t, &bankPages))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected payout plan request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
	})
	client := newStripeTestClient(t, mux)

	var output bytes.Buffer
	if result := run(t.Context(), payoutPlanArgs(t), &output, client); result != 0 {
		t.Fatalf("payout planning failed: %s", output.String())
	}

	assertPayoutPlanCounts(t, output.Bytes())

	if stripePages.Load() != 2 || bankPages.Load() != 2 {
		t.Fatal("payout plan must read complete pages")
	}
}

type payoutRefusalCase struct {
	name, company, scopes, mode, destination, page string
}

func TestStripePayoutPlanRefusesUntrustedProviderResponses(t *testing.T) {
	t.Parallel()

	cases := []payoutRefusalCase{
		{"wrong company", payoutBank, payoutReadScopes, sandboxModeJSON, payoutDestination, ""},
		{
			"extra write scope",
			fixtureCompany,
			`["bank:read","journal:write"]`,
			sandboxModeJSON,
			payoutDestination,
			"",
		},
		{"mixed Stripe mode", fixtureCompany, payoutReadScopes, "true", payoutDestination, ""},
		{
			"wrong Stripe destination",
			fixtureCompany,
			payoutReadScopes,
			sandboxModeJSON,
			"ba_otherFixture",
			"",
		},
		{
			"bank cursor skipped a line",
			fixtureCompany,
			payoutReadScopes,
			sandboxModeJSON,
			payoutDestination,
			`{"has_more":true,"next_offset":2,"bank_transactions":[` +
				payoutBankLine("bank-unverified", "100.01", "DKK", "2026-02-06", false) + `]}`,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			client := newStripeTestClient(
				t,
				http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
					sendPayoutRefusalFixture(t, response, request, test)
				}),
			)

			var output bytes.Buffer
			if run(t.Context(), payoutPlanArgs(t), &output, client) == 0 ||
				strings.Contains(output.String(), `"summary"`) {
				t.Fatalf(
					"payout plan returned partial or unauthorized results: %s",
					output.String(),
				)
			}
		})
	}
}

func sendPayoutRefusalFixture(
	t *testing.T,
	response http.ResponseWriter,
	request *http.Request,
	test payoutRefusalCase,
) {
	t.Helper()

	if request.Method != http.MethodGet {
		t.Errorf("unexpected payout plan write to %s", request.URL.Path)
		response.WriteHeader(http.StatusBadRequest)

		return
	}

	switch request.URL.Path {
	case "/v1/payouts":
		payload := strings.Replace(
			payoutRowAt("po_redacted", 10001, true, 1770336000, test.destination),
			`"livemode":false`,
			`"livemode":`+test.mode,
			1,
		)
		_, _ = io.WriteString(response, `{"has_more":false,"data":[`+payload+`]}`)
	case "/v1/me":
		if test.mode == "true" || test.destination != payoutDestination {
			t.Error("untrusted Stripe response must stop before reading Numina")
		}

		_, _ = fmt.Fprintf(
			response,
			`{"auth_type":"oauth","company":{"id":%q},"scopes":%s}`,
			test.company,
			test.scopes,
		)
	case "/v1/bank-transactions":
		if test.page == "" {
			t.Error("untrusted provider response must stop before reading bank lines")
		}

		_, _ = io.WriteString(response, test.page)
	default:
		t.Errorf("unexpected payout plan read from %s", request.URL.Path)
		response.WriteHeader(http.StatusBadRequest)
	}
}

func payoutPages(t *testing.T, pages *atomic.Int32) http.HandlerFunc {
	t.Helper()

	return func(response http.ResponseWriter, request *http.Request) {
		checkPayoutFixtureRead(t, request, "rk_test_payout_fixture", map[string]string{
			"destination":       payoutDestination,
			"arrival_date[gte]": "1769472000",
			"arrival_date[lt]":  "1772755200",
		})

		if pages.Add(1) == 1 {
			_, _ = io.WriteString(response, `{"has_more":true,"data":[`+
				payoutRow(
					"po_exclusive",
					10001,
					true,
				)+`,`+payoutRow("po_ambiguous", 10002, true)+`,`+
				payoutRow("po_collision_a", 10003, true)+`]}`)

			return
		}

		if request.URL.Query().Get("starting_after") != "po_collision_a" {
			t.Error("payout cursor did not continue from the first page")
		}

		_, _ = io.WriteString(response, `{"has_more":false,"data":[`+
			payoutRow(
				"po_collision_b",
				10003,
				true,
			)+`,`+payoutRow("po_unavailable", 10004, true)+`,`+
			payoutRow(
				"po_manual",
				10005,
				false,
			)+`,`+payoutRow("po_manual_collides", 10005, true)+`,`+
			payoutRowAt("po_before", 10006, true, 1769472000, payoutDestination)+`,`+
			payoutRowAt("po_first_day", 10006, true, 1769904000, payoutDestination)+`,`+
			payoutRowAt("po_last_day", 10007, true, 1772236800, payoutDestination)+`,`+
			payoutRowAt("po_after", 10007, true, 1772668800, payoutDestination)+`]}`)
	}
}

func payoutRow(id string, amount int64, automatic bool) string {
	return payoutRowAt(id, amount, automatic, 1770336000, payoutDestination)
}

func payoutRowAt(
	payoutID string,
	amount int64,
	automatic bool,
	arrival int64,
	destination string,
) string {
	return fmt.Sprintf(`{"id":%q,"amount":%d,"currency":"dkk","status":"paid",`+
		`"automatic":%t,"livemode":false,"arrival_date":%d,"destination":%q}`,
		payoutID, amount, automatic, arrival, destination)
}

func bankPagesForPayouts(t *testing.T, pages *atomic.Int32) http.HandlerFunc {
	t.Helper()

	return func(response http.ResponseWriter, request *http.Request) {
		checkPayoutFixtureRead(t, request, "fixture-numina-read", map[string]string{
			"bank_account_id": payoutBank,
			"text":            "stripe",
			"state":           "unreconciled",
			"from_date":       payoutSinceDay,
			"to_date":         "2026-03-05",
		})

		if pages.Add(1) == 1 {
			_, _ = io.WriteString(
				response,
				`{"has_more":true,"next_offset":2,"bank_transactions":[`+
					payoutBankLine(
						"bank-dkk-sensitive",
						"100.0100",
						"DKK",
						"2026-02-06",
						false,
					)+`,`+
					payoutBankLine(
						"bank-wrong-currency",
						"100.01",
						"EUR",
						"2026-02-06",
						false,
					)+`]}`,
			)

			return
		}

		if request.URL.Query().Get("offset") != "2" {
			t.Error("bank scan did not follow the supplied offset")
		}

		_, _ = io.WriteString(
			response,
			`{"has_more":false,"next_offset":null,"bank_transactions":[`+
				payoutBankLine("bank-later-duplicate", "100.01", "DKK", "2026-02-07", false)+`,`+
				payoutBankLine("bank-fraction", "100.0101", "DKK", "2026-02-06", false)+`,`+
				payoutBankLine("bank-ambiguous-a", "100.02", "DKK", "2026-02-07", false)+`,`+
				payoutBankLine("bank-ambiguous-b", "100.02", "DKK", "2026-02-08", false)+`,`+
				payoutBankLine("bank-collision", "100.03", "DKK", "2026-02-06", false)+`,`+
				payoutBankLine("bank-manual-collision", "100.05", "DKK", "2026-02-06", false)+`,`+
				payoutBankLine("bank-first", "100.06", "DKK", "2026-02-01", false)+`,`+
				payoutBankLine("bank-last", "100.07", "DKK", "2026-03-05", false)+`,`+
				payoutBankLine("bank-agent-processing", "100.04", "DKK", "2026-02-06", true)+`]}`,
		)
	}
}

func assertPayoutPlanCounts(t *testing.T, output []byte) {
	t.Helper()

	var result struct {
		Summary map[string]int `json:"summary"`
	}

	err := json.Unmarshal(output, &result)
	if err != nil {
		t.Fatal(err)
	}

	if result.Summary["matched"] != 1 || result.Summary["ambiguous"] != 6 ||
		result.Summary["unmatched"] != 1 || result.Summary["deferred"] != 1 {
		t.Fatalf("unexpected payout plan counts: %v", result.Summary)
	}

	if bytes.Contains(output, []byte("bank-dkk-sensitive")) ||
		bytes.Contains(output, []byte("po_exclusive")) {
		t.Fatal("payout plan must report only counts")
	}
}

func payoutBankLine(id, amount, currency, date string, processing bool) string {
	return fmt.Sprintf(`{"id":%q,"bank_account_id":%q,"ledger_account_number":5500,"date":%q,`+
		`"amount":%s,"currency":%q,"counterparty":"STRIPE PAYMENTS","state":"unreconciled",`+
		`"agent_processing":%t,"journal_entries":[]}`, id, payoutBank, date, amount, currency, processing)
}

func payoutPlanArgs(t *testing.T) []string {
	t.Helper()
	root := t.TempDir()
	stripe := filepath.Join(root, "stripe")

	numina := filepath.Join(root, "numina")
	for path, value := range map[string]string{stripe: "rk_test_payout_fixture\n", numina: "fixture-numina-read\n"} {
		err := os.WriteFile(path, []byte(value), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	return []string{
		"plan-stripe-payouts", "--stripe-key-file", stripe, numinaFileOption, numina,
		"--stripe-payout-destination", payoutDestination,
		"--numina-company-id", fixtureCompany, "--numina-bank-account-id", payoutBank,
		payoutSinceFlag, payoutSinceDay, "--until", "2026-03-01",
	}
}

func checkPayoutFixtureRead(
	t *testing.T,
	request *http.Request,
	token string,
	filters map[string]string,
) {
	t.Helper()

	if request.Header.Get("Authorization") != "Bearer "+token {
		t.Errorf("%s used the wrong fixture credential", request.URL.Path)
	}

	query := request.URL.Query()
	for key, value := range filters {
		if query.Get(key) != value {
			t.Errorf("%s did not bind %q to %q", request.URL.Path, key, value)
		}
	}
}
