package numina_test

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/bookkeeper/internal/numina"
)

const (
	testCompanyID     = "00000000-0000-4000-8000-000000000011"
	testDraftID       = "00000000-0000-4000-8000-000000000012"
	testVoucherID     = "00000000-0000-4000-8000-000000000013"
	postingToken      = "synthetic-posting-token"
	testDraftRevision = `"fixture-revision"`
	attachedRevision  = `"fixture-revision-after-attach"`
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

	draft, err := ledger.JournalEntry(t.Context(), testDraftID)
	if err != nil {
		t.Fatalf("JournalEntry: %v", err)
	}

	err = ledger.Attach(t.Context(), draft, testVoucherID)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}

	err = ledger.Book(t.Context(), draft)
	if !errors.Is(err, numina.ErrDraftChanged) {
		t.Fatalf("Book with stale revision = %v, want changed draft", err)
	}

	draft, err = ledger.JournalEntry(t.Context(), testDraftID)
	if err != nil {
		t.Fatalf("refresh draft after linking: %v", err)
	}

	err = ledger.Book(t.Context(), draft)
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
		case "GET /v1/journal-entries/" + testDraftID:
			response.Header().Set("ETag", testLedgerRevision(linked.Load()))
			_, _ = fmt.Fprintf(response, `{"id":%q}`, testDraftID)
		case "PUT /v1/journal-entries/" + testDraftID:
			if !validAttachRequest(request) {
				response.WriteHeader(http.StatusBadRequest)

				return
			}

			linked.Add(1)
		case "POST /v1/journal-entries/" + testDraftID + "/book":
			if linked.Load() != 1 || request.Header.Get("If-Match") != attachedRevision {
				response.WriteHeader(http.StatusPreconditionFailed)

				return
			}

			booked.Add(1)
		default:
			response.WriteHeader(http.StatusNotFound)
		}
	}
}

func testLedgerRevision(attached int32) string {
	if attached == 1 {
		return attachedRevision
	}

	return testDraftRevision
}

func validAttachRequest(request *http.Request) bool {
	data, err := io.ReadAll(request.Body)

	return err == nil && string(data) == `{"attachment_id":"`+testVoucherID+`"}` &&
		request.Header.Get("If-Match") == testDraftRevision
}

func TestLedgerRefusesUnversionedAndChangedDrafts(t *testing.T) {
	t.Parallel()

	var linked, booked atomic.Int32

	service := httptest.NewServer(mockLedger(&linked, &booked))
	defer service.Close()

	ledger, err := numina.OpenLedger(
		t.Context(),
		service.URL,
		postingToken,
		testCompanyID,
		service.Client(),
	)
	if err != nil {
		t.Fatal(err)
	}

	var draft numina.JournalEntry

	draft.ID = testDraftID

	for _, invalid := range []string{"", `W/"weak"`, "*"} {
		draft.Revision = invalid
		err = ledger.Book(t.Context(), draft)

		if !errors.Is(err, numina.ErrDraftRevisionUnavailable) {
			t.Fatalf("Book() error = %v; want missing or weak revision", err)
		}
	}

	draft.Revision = `"stale-fixture"`
	err = ledger.Book(t.Context(), draft)

	if !errors.Is(err, numina.ErrDraftChanged) || linked.Load() != 0 || booked.Load() != 0 {
		t.Fatalf("Book() error = %v; want changed draft and no posting", err)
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
