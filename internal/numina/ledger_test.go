package numina_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/bookkeeper/internal/numina"
)

const (
	testCompanyID = "00000000-0000-4000-8000-000000000011"
	testDraftID   = "00000000-0000-4000-8000-000000000012"
	testVoucherID = "00000000-0000-4000-8000-000000000013"
	postingToken  = "synthetic-posting-token"
)

func TestLedgerWritesOnlyToPinnedCompany(t *testing.T) {
	t.Parallel()

	var linked, booked atomic.Int32

	server := httptest.NewServer(mockLedger(&linked, &booked))
	defer server.Close()

	_, err := numina.OpenLedger(
		t.Context(),
		server.URL,
		postingToken,
		testVoucherID,
		server.Client(),
	)
	if err == nil {
		t.Fatal("OpenLedger accepted a different company")
	}

	ledger, err := numina.OpenLedger(
		t.Context(),
		server.URL,
		postingToken,
		testCompanyID,
		server.Client(),
	)
	if err != nil {
		t.Fatalf("OpenLedger: %v", err)
	}

	err = ledger.Attach(t.Context(), testDraftID, testVoucherID)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}

	err = ledger.Book(t.Context(), testDraftID)
	if err != nil {
		t.Fatalf("Book: %v", err)
	}

	if linked.Load() != 1 || booked.Load() != 1 {
		t.Fatal("expected one link and one posting")
	}
}

func mockLedger(linked, booked *atomic.Int32) http.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer "+postingToken {
			response.WriteHeader(http.StatusUnauthorized)

			return
		}

		switch request.Method + " " + request.URL.Path {
		case "GET /v1/company":
			_, _ = fmt.Fprintf(response, `{"id":%q,"base_currency":"DKK"}`, testCompanyID)
		case "PUT /v1/journal-entries/" + testDraftID:
			data, err := io.ReadAll(request.Body)
			if err != nil || string(data) != `{"attachment_id":"`+testVoucherID+`"}` {
				response.WriteHeader(http.StatusBadRequest)

				return
			}

			linked.Add(1)
		case "POST /v1/journal-entries/" + testDraftID + "/book":
			booked.Add(1)
		default:
			response.WriteHeader(http.StatusNotFound)
		}
	}
}

func TestLedgerRefusesIncompleteBankPage(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(
		http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case "/v1/company":
				_, _ = fmt.Fprintf(response, `{"id":%q,"base_currency":"DKK"}`, testCompanyID)
			case "/v1/bank-transactions":
				_, _ = io.WriteString(
					response,
					`{"bank_transactions":[],"has_more":true,"next_offset":0}`,
				)
			default:
				response.WriteHeader(http.StatusNotFound)
			}
		}),
	)
	defer server.Close()

	ledger, err := numina.OpenLedger(
		t.Context(),
		server.URL,
		postingToken,
		testCompanyID,
		server.Client(),
	)
	if err != nil {
		t.Fatalf("OpenLedger: %v", err)
	}

	_, err = ledger.BankTransactions(t.Context(), testCompanyID, "2026-03-01", "2026-03-15")
	if err == nil {
		t.Fatal("BankTransactions treated an incomplete page as a complete candidate set")
	}
}
