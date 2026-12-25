package numina_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestLedgerReadsOriginalWhenNuminaOmitsDigest(t *testing.T) {
	t.Parallel()

	const pdf = "%PDF-synthetic"

	hash := sha256.Sum256([]byte(pdf))

	detail := fixtureAttachmentDetail("null", 1, testAttachmentFileID, testPDFType)
	ledger := attachmentLedger(t, detail, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.WriteString(w, pdf)
	})

	attachment, err := ledger.Attachment(t.Context(), testVoucherID)
	if err != nil || attachment.ContentSHA256 != hex.EncodeToString(hash[:]) {
		t.Fatalf("attachment did not match the original PDF: %v", err)
	}
}

func TestLedgerDownloadsOnlyUnhashedOriginalPDF(t *testing.T) {
	t.Parallel()

	const knownDigest = "0e8d0bfa1d3d4d62a9a4112d9d4dbd3bcd8473a3b8c700ea0f894105cd399fb1"

	for _, example := range []struct {
		name       string
		detail     string
		wantDigest string
	}{
		{
			name:       "provider digest",
			detail:     fixtureAttachmentDetail(fmt.Sprintf("%q", knownDigest), 1, testAttachmentFileID, testPDFType),
			wantDigest: knownDigest,
		},
		{
			name: "multiple files", detail: fixtureAttachmentDetail("null", 2, testAttachmentFileID, testPDFType),
			wantDigest: "",
		},
		{
			name: "rendered page", detail: fixtureAttachmentDetail("null", 1, testAttachmentFileID, "image/png"),
			wantDigest: "",
		},
		{
			name: "invalid file identifier", detail: fixtureAttachmentDetail("null", 1, "../other", testPDFType),
			wantDigest: "",
		},
	} {
		t.Run(example.name, func(t *testing.T) {
			t.Parallel()

			ledger := attachmentLedger(t, example.detail, nil)

			attachment, err := ledger.Attachment(t.Context(), testVoucherID)
			if err != nil || attachment.ContentSHA256 != example.wantDigest {
				t.Fatalf("attachment proof returned the wrong digest: %v", err)
			}
		})
	}
}

func TestLedgerRefusesUnsafeAttachmentDownloads(t *testing.T) {
	t.Parallel()

	for _, example := range []struct {
		name     string
		download http.HandlerFunc
	}{
		{name: "unexpected content", download: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "not a receipt")
		}},
		{name: "redirect", download: func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/unexpected", http.StatusFound)
		}},
		{name: "too large", download: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", testPDFType)
			_, _ = io.WriteString(w, strings.Repeat("x", (10<<20)+1))
		}},
	} {
		t.Run(example.name, func(t *testing.T) {
			t.Parallel()

			detail := fixtureAttachmentDetail("null", 1, testAttachmentFileID, testPDFType)
			ledger := attachmentLedger(t, detail, example.download)

			attachment, err := ledger.Attachment(t.Context(), testVoucherID)
			if err == nil || attachment.ContentSHA256 != "" {
				t.Fatal("attachment proof accepted an unsafe download response")
			}
		})
	}
}

const (
	testAttachmentFileID = "9f2c1d7a4b3e8f60a1c5d2e7b4f80913"
	testPDFType          = "application/pdf"
)

func fixtureAttachmentDetail(digest string, count int, fileID, fileType string) string {
	const detail = `{"id":%q,"status":"processed","is_empty":false,"content_sha256":%s,"file_count":%d,` +
		`"files":[{"id":%q,"content_type":%q}],"journal_entry_ids":[]}`

	return fmt.Sprintf(detail, testVoucherID, digest, count, fileID, fileType)
}

func attachmentLedger(t *testing.T, detail string, download http.HandlerFunc) *numina.Ledger {
	t.Helper()

	const entryPath = "/v1/attachments/" + testVoucherID

	server := httptest.NewServer(
		http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			authorized := request.Header.Get("Authorization") == "Bearer "+postingToken
			if request.Method != http.MethodGet || !authorized {
				t.Error("attachment proof attempted an unexpected request")
				response.WriteHeader(http.StatusBadRequest)

				return
			}

			switch request.URL.Path {
			case "/v1/company":
				_, _ = fmt.Fprintf(response, `{"id":%q,"base_currency":"DKK"}`, testCompanyID)
			case entryPath:
				_, _ = io.WriteString(response, detail)
			case entryPath + "/files/" + testAttachmentFileID:
				if download == nil {
					t.Error("attachment proof downloaded a file that was not eligible")
					response.WriteHeader(http.StatusNotFound)

					return
				}

				download(response, request)
			default:
				t.Error("attachment proof followed an unexpected route")
				response.WriteHeader(http.StatusNotFound)
			}
		}),
	)

	return openFixtureLedger(t, server)
}

func openFixtureLedger(t *testing.T, server *httptest.Server) *numina.Ledger {
	t.Helper()
	t.Cleanup(server.Close)

	ledger, err := numina.OpenLedger(
		t.Context(),
		server.URL,
		postingToken,
		testCompanyID,
		server.Client(),
	)
	if err != nil {
		t.Fatal(err)
	}

	return ledger
}

func TestLedgerReadsOneExactVATTreatment(t *testing.T) {
	t.Parallel()

	const purchaseCode = `{"vat_code":"I25","vat_type":"purchase_tax","direction":"purchase",` +
		`"treatment":"standard","amount_basis":"gross"`

	var unavailable numina.VATCode

	for _, test := range []struct {
		name  string
		codes string
		want  numina.VATCode
	}{
		{
			"configured code", `[` + purchaseCode + `,"rate":25},{"vat_code":"Z0","rate":0}]`,
			numina.VATCode{
				Code: "I25", Direction: "purchase", Treatment: "standard", AmountBasis: "gross", Rate: "25",
			},
		},
		{"another code", `[{"vat_code":"U25","rate":25}]`, unavailable},
		{"missing rate", `[` + purchaseCode + `}]`, unavailable},
		{
			"missing treatment", `[{"vat_code":"I25","direction":"purchase","treatment":null,` +
				`"amount_basis":"gross","rate":25}]`, unavailable,
		},
		{
			"duplicate code", `[` + purchaseCode + `,"rate":25},{"vat_code":"I25","rate":0}]`,
			unavailable,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			handlers := http.NewServeMux()
			handlers.HandleFunc("GET /v1/company", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, `{"id":%q,"base_currency":"DKK"}`, testCompanyID)
			})
			handlers.HandleFunc(
				"GET /v1/vat-codes",
				func(response http.ResponseWriter, request *http.Request) {
					if request.Header.Get("Authorization") != "Bearer "+postingToken {
						t.Error("VAT catalogue did not use the ledger credential")
						response.WriteHeader(http.StatusUnauthorized)

						return
					}

					_, _ = fmt.Fprintf(response, `{"vat_codes":%s}`, test.codes)
				},
			)
			ledger := openFixtureLedger(t, httptest.NewServer(handlers))

			vat, err := ledger.VAT(t.Context(), "I25")
			if vat != test.want || err != nil {
				t.Fatalf("VAT() = %+v, %v; want %+v", vat, err, test.want)
			}
		})
	}
}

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
