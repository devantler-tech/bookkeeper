package numina_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/bookkeeper/internal/numina"
)

func TestCanceledStripeFeeIsNotRecreatedAfterTheRequestExpires(t *testing.T) {
	t.Parallel()

	var posts atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc(
		"GET /v1/journal-entries",
		func(writer http.ResponseWriter, request *http.Request) {
			query := request.URL.Query()
			if query.Get("external_reference") != fixtureReference || query.Has("state") {
				t.Error("the lookup must include canceled history for this reference")
			}

			_, _ = io.WriteString(writer, `{"has_more":false,"journal_entries":[{
			"id":"canceled","external_reference":"bookkeeper:stripe-fee:txn_fixture",
			"date":"2026-11-22","state":"canceled","lines":[]}]}`)
		},
	)
	mux.HandleFunc("POST /v1/journal-entries", func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(
			w,
			`{"id":"new","external_reference":"bookkeeper:stripe-fee:txn_fixture","status":"open"}`,
		)
	})
	server := httptest.NewServer(mux)

	defer server.Close()

	client := numina.New(server.URL, "fixture-only", server.Client())

	existing, err := client.CreateStripeFeeDraft(t.Context(), journalFee(), allowFixtureDraft)
	if !existing || err != nil || posts.Load() != 0 {
		t.Fatalf(
			"canceled fee replay posted %d drafts, existing=%v, error=%v",
			posts.Load(),
			existing,
			err,
		)
	}
}

func TestStripeFeeMatchesPreviouslyRecordedAccounting(t *testing.T) {
	t.Parallel()

	valid := fixtureJournalEntry("draft", "2026-11-22")
	for _, trial := range []struct {
		name, rows string
		existing   bool
	}{
		{"open draft", valid, true},
		{"booked entry", fixtureJournalEntry("booked", "2026-11-22"), true},
		{"different date", fixtureJournalEntry("draft", "2026-11-23"), false},
		{"different amount", strings.Replace(valid, `"amount":1`, `"amount":2`, 1), false},
		{"different account", strings.Replace(valid, `"account_number":3330`, `"account_number":3331`, 1), false},
		{"different currency", strings.Replace(valid, `"currency_code":"DKK"`, `"currency_code":"EUR"`, 1), false},
		{"VAT applied", strings.Replace(valid, `"vat_code":null`, `"vat_code":"fixture"`, 1), false},
		{"invoice linked", strings.Replace(valid, `"invoice_id":null`, `"invoice_id":"other"`, 1), false},
		{"unknown state", fixtureJournalEntry("unknown", "2026-11-22"), false},
		{"wrong reference", strings.Replace(valid, fixtureReference, "bookkeeper:stripe-fee:txn_other", 1), false},
		{"multiple entries", valid + "," + valid, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(
				http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					if request.Method != http.MethodGet ||
						request.URL.Query().Get("external_reference") != fixtureReference {
						t.Error("existing or ambiguous fees must not be sent")
						writer.WriteHeader(http.StatusBadRequest)

						return
					}

					writeFixtureJournalPage(writer, trial.rows)
				}),
			)
			defer server.Close()

			client := numina.New(server.URL, "fixture-only", server.Client())

			existing, err := client.CreateStripeFeeDraft(
				t.Context(),
				journalFee(),
				allowFixtureDraft,
			)
			if existing != trial.existing || (err == nil) != trial.existing {
				t.Errorf("existing=%v, error=%v", existing, err)
			}
		})
	}
}

func newConcurrentStripeJournal(t *testing.T) *numina.Client {
	t.Helper()

	var (
		created      atomic.Bool
		initialReads atomic.Int32
	)

	firstLookups := make(chan struct{})
	entries := fixtureJournalEntry("draft", "2026-11-22")
	mux := http.NewServeMux()
	mux.HandleFunc(
		"GET /v1/journal-entries",
		func(writer http.ResponseWriter, request *http.Request) {
			if created.Load() {
				writeFixtureJournalPage(writer, entries)

				return
			}

			if initialReads.Add(1) == 2 {
				close(firstLookups)
			}

			select {
			case <-firstLookups:
				writeFixtureJournalPage(writer, "")
			case <-request.Context().Done():
				t.Error("both imports did not check the reference")
			}
		},
	)
	mux.HandleFunc(
		"POST /v1/journal-entries",
		func(writer http.ResponseWriter, request *http.Request) {
			if request.Header.Get("Idempotency-Key") != fixtureReference {
				t.Error("concurrent imports did not share the stable request key")
			}

			if !created.CompareAndSwap(false, true) {
				writer.WriteHeader(http.StatusConflict)

				return
			}

			writer.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(writer, entries)
		},
	)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return numina.New(server.URL, "fixture-only", server.Client())
}

func TestStripeFeeLookupAfterAConcurrentConflict(t *testing.T) {
	t.Parallel()

	client := newConcurrentStripeJournal(t)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	type outcome struct {
		existing bool
		err      error
	}

	outcomes := make(chan outcome, 2)

	for range 2 {
		go func() {
			existing, err := client.CreateStripeFeeDraft(ctx, journalFee(), allowFixtureDraft)
			outcomes <- outcome{existing: existing, err: err}
		}()
	}

	first, second := <-outcomes, <-outcomes
	if first.err != nil || second.err != nil || first.existing == second.existing {
		t.Fatalf(
			"concurrent imports did not return one creation and one existing entry: %+v %+v",
			first,
			second,
		)
	}
}

func TestStripeFeeRefusesChangedIdempotencyRequest(t *testing.T) {
	t.Parallel()

	var reads atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/journal-entries", func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		writeFixtureJournalPage(w, "")
	})
	mux.HandleFunc("POST /v1/journal-entries", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"error":"idempotency_key_reused"}`)
	})
	server := httptest.NewServer(mux)

	defer server.Close()

	client := numina.New(server.URL, "fixture-only", server.Client())

	existing, err := client.CreateStripeFeeDraft(t.Context(), journalFee(), allowFixtureDraft)
	if existing || err == nil || !strings.Contains(err.Error(), "review it in Numina") ||
		reads.Load() != 1 {
		t.Fatalf(
			"changed request not reported: existing=%v, error=%v, lookups=%d",
			existing,
			err,
			reads.Load(),
		)
	}
}

func TestStripeDraftRetriesIdenticalRateLimitedRequest(t *testing.T) {
	t.Parallel()

	sent := make(chan string, 2)

	var attempts atomic.Int32

	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Method == http.MethodGet {
				writeFixtureJournalPage(writer, "")

				return
			}

			body, err := io.ReadAll(request.Body)
			if err != nil {
				t.Error(err)
			}

			sent <- request.Header.Get("Idempotency-Key") + "|" + string(body)

			if attempts.Add(1) == 1 {
				writer.Header().Set("Retry-After", "2")
				writer.WriteHeader(http.StatusTooManyRequests)

				return
			}

			writer.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(
				writer,
				fixtureJournalEntry("draft", "2026-11-22"),
			)
		}),
	)
	defer server.Close()

	client := numina.New(server.URL, "fixture-only", server.Client())

	var waits []time.Duration

	client.SetSleep(func(_ context.Context, delay time.Duration) error {
		waits = append(waits, delay)

		return nil
	})

	existing, err := client.CreateStripeFeeDraft(t.Context(), journalFee(), allowFixtureDraft)
	if err != nil || existing || attempts.Load() != 2 || len(waits) != 1 ||
		waits[0] != 2*time.Second {
		t.Fatalf("existing=%v error=%v attempts=%d waits=%v", existing, err, attempts.Load(), waits)
	}

	if first, second := <-sent, <-sent; first != second {
		t.Fatal("retry changed the idempotency key or body")
	}
}

const fixtureReference = "bookkeeper:stripe-fee:txn_fixture"

const fixtureFeeLines = `[
	{"account_number":5810,"currency_code":"DKK","vat_code":null,"amount":-1.0,"amount_dkk":-1},
	{"account_number":3330,"currency_code":"DKK","vat_code":null,"amount":1,"amount_dkk":1.00}
]`

func fixtureJournalEntry(state, date string) string {
	return fmt.Sprintf(
		`{"id":"fixture-entry","external_reference":%q,"date":%q,"status":"open","state":%q,"invoice_id":null,"lines":%s}`,
		fixtureReference,
		date,
		state,
		fixtureFeeLines,
	)
}

func writeFixtureJournalPage(w http.ResponseWriter, entries string) {
	_, _ = fmt.Fprintf(w, `{"has_more":false,"journal_entries":[%s]}`, entries)
}

func journalFee() numina.StripeFeeDraft {
	return numina.StripeFeeDraft{
		TransactionID:  "txn_fixture",
		Date:           "2026-11-22",
		Amount:         100,
		BalanceAccount: 5810,
		FeeAccount:     3330,
	}
}

func allowFixtureDraft(string, bool) error {
	return nil
}
