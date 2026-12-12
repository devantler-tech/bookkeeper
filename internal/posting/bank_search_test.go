package posting_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/devantler-tech/bookkeeper/internal/numina"
	"github.com/devantler-tech/bookkeeper/internal/posting"
)

func TestBankSearchCountsPostedMatchesOnLaterPages(t *testing.T) {
	t.Parallel()

	const previousTransaction = "00000000-0000-4000-8000-000000000010"

	records := candidate()
	previous := records.Bank
	previous.ID = previousTransaction
	previous.JournalEntries = []numina.JournalLink{{ID: draftID, State: booked}}

	verifyTwoMatchesAreDeferred(t, records, previous)
}

func TestBankSearchCountsForeignCardMatchesAboveThePostingLimit(t *testing.T) {
	t.Parallel()

	const possibleTransaction = "00000000-0000-4000-8000-000000000011"

	records := candidate()
	useForeignCurrency(&records)
	useCard(&records)

	possible := records.Bank
	possible.ID = possibleTransaction
	possible.Amount = "-1020.00"

	verifyTwoMatchesAreDeferred(t, records, possible)
}

func verifyTwoMatchesAreDeferred(
	t *testing.T,
	records posting.Candidate,
	other numina.BankTransaction,
) {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/company", func(response http.ResponseWriter, _ *http.Request) {
		encodeResponse(response, map[string]string{"id": supplierID, "base_currency": dkk})
	})
	mux.HandleFunc(
		"GET /v1/bank-transactions",
		func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Query().Get("offset") == "0" {
				encodeResponse(response, map[string]any{
					"bank_transactions": []numina.BankTransaction{records.Bank},
					"has_more":          true, "next_offset": 1,
				})

				return
			}

			encodeResponse(response, map[string]any{
				"bank_transactions": []numina.BankTransaction{
					other,
				},
				"has_more":    false,
				"next_offset": nil,
			})
		},
	)

	server := httptest.NewServer(mux)
	defer server.Close()

	client, err := numina.OpenLedger(
		t.Context(),
		server.URL,
		"synthetic-token",
		supplierID,
		server.Client(),
	)
	if err != nil {
		t.Fatal(err)
	}

	ledger := posting.NuminaLedger{Ledger: client}

	got, err := posting.Advance(t.Context(), ledger, records.Voucher, records.Policy)
	if err != nil || got != posting.Deferred {
		t.Fatalf(
			"Advance() = %v, %v; want Deferred with two plausible bank lines",
			got,
			err,
		)
	}
}

func encodeResponse(response http.ResponseWriter, value any) {
	response.Header().Set("Content-Type", "application/json")

	err := json.NewEncoder(response).Encode(value)
	if err != nil {
		response.WriteHeader(http.StatusInternalServerError)
	}
}
