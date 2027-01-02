package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/bookkeeper/internal/jmaptest"
	"github.com/devantler-tech/bookkeeper/internal/numina"
)

const (
	testMailCapability = "urn:ietf:params:jmap:mail"
	testBlobID         = "blobId"
	testReadOnly       = "isReadOnly"
	testName           = "name"
	testUploadScope    = "documents:write"
)

func mailServer(t *testing.T, moved *[]string) *httptest.Server {
	t.Helper()

	var srv *httptest.Server

	srv = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		switch {
		case req.URL.Path == "/jmap/session":
			jmaptest.WriteJSON(writer, map[string]any{
				"apiUrl":          srv.URL + "/jmap",
				"downloadUrl":     srv.URL + "/dl/{accountId}/{blobId}/{name}",
				"primaryAccounts": map[string]string{testMailCapability: "a"},
				"accounts":        map[string]any{"a": map[string]any{testReadOnly: false}},
			})
		case req.URL.Path == "/jmap":
			method, _ := jmaptest.Call(req)
			result := jmapResult(method, moved)

			jmaptest.WriteJSON(
				writer,
				map[string]any{"methodResponses": []any{[]any{method, result, "c"}}},
			)
		case strings.HasPrefix(req.URL.Path, "/dl/"):
			_, _ = io.WriteString(writer, "%PDF-1.7 abc")
		}
	}))
	t.Cleanup(srv.Close)

	return srv
}

// jmapResult answers one JMAP method about one invoice mail, recording in moved each mail flagged.
func jmapResult(method string, moved *[]string) map[string]any {
	result := map[string]any{}

	switch method {
	case "Mailbox/get":
		result["list"] = []any{
			map[string]any{"id": "in", testName: "Inbox", "role": "inbox"},
		}
	case "Email/query":
		result["ids"] = []string{"e1"}
		if len(*moved) > 0 {
			result["ids"] = []string{}
		}
	case "Email/get":
		result["list"] = []any{
			map[string]any{
				"id":      "e1",
				"subject": "Invoice 42",
				"attachments": []any{
					map[string]any{
						testBlobID: "b",
						"type":     "application/pdf",
						testName:   "invoice.pdf",
						"size":     12,
					},
				},
			},
		}
	case "Email/set":
		*moved = append(*moved, "e1")
		result["updated"] = map[string]any{"e1": nil}
	}

	return result
}

func numinaServer(t *testing.T, status int) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && req.URL.Path == testNuminaProfilePath {
			_, _ = io.WriteString(writer, fixtureProfile)

			return
		}

		writer.WriteHeader(status)
		_, _ = io.WriteString(writer, `{"attachment":{"id":"d1"},"duplicate":false}`)
	}))
	t.Cleanup(srv.Close)

	return srv
}

func secret(t *testing.T, value string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "secret")

	err := os.WriteFile(path, []byte(value), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return path
}

func args(mailURL, numinaURL, password, token string, extra ...string) []string {
	return append([]string{
		collectVouchersCommand,
		"--mail-url",
		mailURL,
		"--mail-user",
		"bilag",
		"--mail-password-file",
		password,
		numinaURLArg,
		numinaURL,
		numinaFileArg,
		token,
		sinceArg,
		"2026-01-01",
	}, extra...)
}

func TestPostingFlagsRequireAnExplicitPolicyAndScopedToken(t *testing.T) {
	t.Parallel()

	const endpoint = "http://localhost"

	for _, postingFlags := range [][]string{
		{"--post-ready-vouchers"},
		{"--posting-policy-file", "/policy.json"},
		{"--numina-ledger-token-file", "/ledger-token"},
		{"--receipt-pdf-sidecar"},
	} {
		var output bytes.Buffer

		status := run(
			t.Context(),
			args(endpoint, endpoint, "", "", postingFlags...),
			&output,
			http.DefaultClient,
		)
		if status == 0 ||
			!strings.Contains(output.String(), "posting policy and a separate ledger key") {
			t.Fatalf("posting flags %v were not refused before reading credentials", postingFlags)
		}
	}
}

type postingIdentityCase struct {
	name, configuredCompany, uploadCompany, ledgerCompany, refusal string
	scopes                                                         []string
	wantProfile, wantLedger                                        int32
}

func TestPostingChecksBothCompaniesBeforeReadingMailOrUploading(t *testing.T) {
	t.Parallel()

	const (
		expected = "00000000-0000-4000-8000-000000000101"
		other    = "00000000-0000-4000-8000-000000000102"
	)

	uploadOnly := []string{testUploadScope}
	for _, test := range []postingIdentityCase{
		{
			name: "configured company differs", configuredCompany: other, uploadCompany: expected,
			ledgerCompany: expected, refusal: "posting policy does not match",
			scopes: uploadOnly, wantProfile: 0, wantLedger: 0,
		},
		{
			name: "upload company differs", configuredCompany: expected, uploadCompany: other,
			ledgerCompany: expected, refusal: "verify voucher upload company",
			scopes: uploadOnly, wantProfile: 1, wantLedger: 0,
		},
		{
			name: "upload key has ledger rights", configuredCompany: expected, uploadCompany: expected,
			ledgerCompany: expected, refusal: "verify voucher upload company",
			scopes: []string{testUploadScope, "journal:book"}, wantProfile: 1, wantLedger: 0,
		},
		{
			name: "ledger company differs", configuredCompany: expected, uploadCompany: expected,
			ledgerCompany: other, refusal: "company or base currency",
			scopes: uploadOnly, wantProfile: 1, wantLedger: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assertPostingIdentityRefusal(t, expected, test)
		})
	}
}

// previewScopes are the permissions a ledger key needs for a preview.
func previewScopes() []string {
	return []string{"bank:read", "documents:read", "journal:read", "setup:read"}
}

func TestPreviewRefusesALedgerKeyBeforeReadingMailOrUploading(t *testing.T) {
	t.Parallel()

	const (
		expected = "00000000-0000-4000-8000-000000000101"
		other    = "00000000-0000-4000-8000-000000000102"
	)

	for _, test := range []struct {
		name, company string
		scopes        []string
	}{
		{"another company", other, previewScopes()},
		{"can write drafts", expected, append(previewScopes(), "journal:write")},
		{"can attach files", expected, append(previewScopes(), testUploadScope)},
		{"can book", expected, append(previewScopes(), "journal:book")},
		{"cannot read vouchers", expected, []string{"bank:read", "journal:read", "setup:read"}},
		{"no permissions", expected, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assertPreviewKeyRefusal(t, expected, test.company, test.scopes)
		})
	}
}

func assertPreviewKeyRefusal(t *testing.T, expected, company string, scopes []string) {
	t.Helper()

	const (
		uploader = "fixture-upload"
		ledger   = "fixture-ledger"
	)

	var checks, unexpected atomic.Int32

	service := httptest.NewServer(
		http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			switch request.Method + " " + request.URL.Path + " " + request.Header.Get(
				"Authorization",
			) {
			case "GET " + testNuminaProfilePath + " Bearer " + uploader:
				writeUploadProfile(response, expected, []string{testUploadScope})
			case "GET " + testNuminaProfilePath + " Bearer " + ledger:
				checks.Add(1)
				writeUploadProfile(response, company, scopes)
			default:
				unexpected.Add(1)
				response.WriteHeader(http.StatusBadRequest)
			}
		}),
	)
	t.Cleanup(service.Close)

	status, output := runPostingFixture(t, service, expected)
	if status == 0 || checks.Load() != 1 || unexpected.Load() != 0 ||
		!strings.Contains(output, "verify voucher preview ledger key") {
		t.Fatalf("exit %d, key checks %d, unexpected requests %d: %s",
			status, checks.Load(), unexpected.Load(), output)
	}

	if strings.Contains(output, ledger) || strings.Contains(output, company) {
		t.Fatalf("the refusal names the key or the company: %s", output)
	}
}

func assertPostingIdentityRefusal(t *testing.T, expected string, test postingIdentityCase) {
	t.Helper()

	const (
		uploader = "fixture-upload"
		ledger   = "fixture-ledger"
	)

	var profiles, ledgers, unexpected atomic.Int32

	service := postingIdentityServer(t, test.uploadCompany, test.ledgerCompany, test.scopes,
		uploader, ledger, &profiles, &ledgers, &unexpected)

	var output bytes.Buffer

	flags := args(
		service.URL, service.URL, secret(t, "fixture-mail"), secret(t, uploader),
		"--numina-company-id", test.configuredCompany,
		"--posting-policy-file", secret(t, testPostingPolicy(expected)),
		"--numina-ledger-token-file", secret(t, ledger),
		"--post-ready-vouchers",
	)

	status := run(t.Context(), flags, &output, service.Client())

	if status == 0 ||
		profiles.Load() != test.wantProfile ||
		ledgers.Load() != test.wantLedger ||
		unexpected.Load() != 0 ||
		!strings.Contains(output.String(), test.refusal) {
		t.Fatalf("exit %d, profiles %d, ledger checks %d, unexpected %d: %s",
			status, profiles.Load(), ledgers.Load(), unexpected.Load(), output.String())
	}
}

func postingIdentityServer(
	t *testing.T,
	uploadCompany, ledgerCompany string,
	scopes []string,
	uploader, ledger string,
	profiles, ledgers, unexpected *atomic.Int32,
) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc(
		"GET "+testNuminaProfilePath,
		func(response http.ResponseWriter, request *http.Request) {
			if request.Header.Get("Authorization") != "Bearer "+uploader {
				unexpected.Add(1)
			}

			profiles.Add(1)
			writeUploadProfile(response, uploadCompany, scopes)
		},
	)
	mux.HandleFunc("GET /v1/company", func(response http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer "+ledger {
			unexpected.Add(1)
		}

		ledgers.Add(1)
		jmaptest.WriteJSON(response, map[string]string{"id": ledgerCompany, "base_currency": "DKK"})
	})
	mux.HandleFunc("/", func(response http.ResponseWriter, _ *http.Request) {
		unexpected.Add(1)
		response.WriteHeader(http.StatusBadRequest)
	})

	service := httptest.NewServer(mux)
	t.Cleanup(service.Close)

	return service
}

func writeUploadProfile(response http.ResponseWriter, company string, scopes []string) {
	jmaptest.WriteJSON(response, map[string]any{
		"auth_type": "api_key",
		"user":      nil,
		"company":   map[string]string{"id": company},
		"scopes":    scopes,
	})
}

// writePostingProfile answers for the upload key or the preview ledger key of the posting fixture.
func writePostingProfile(response http.ResponseWriter, request *http.Request, company string) {
	scopes := []string{testUploadScope}
	if request.Header.Get("Authorization") == "Bearer fixture-ledger" {
		scopes = previewScopes()
	}

	writeUploadProfile(response, company, scopes)
}

func testPostingPolicy(company string) string {
	return `{"companyId":"` + company + `","sourceAccountId":"shared-owner",
"trustedFolder":"Fixture","startsOn":"2026-03-01",
"suppliers":[{"sender":"billing@supplier.example","counterparty":"Fixture","contactId":"a","expenseAccount":"b",
"bankAccountId":"c","vatCode":"","maxAmountMinor":10000,"receipt":{"issuer":"From","recipient":"To",
"reference":"Ref (.+)","issuedDate":"Date (.+)","grossAmount":"Gross (.+)","currency":"Currency (.+)",
"dateLayout":"2006-01-02"}}]}`
}

func TestPostingUsesTheExplicitSinceDay(t *testing.T) {
	t.Parallel()

	const (
		company  = "00000000-0000-4000-8000-000000000101"
		uploader = "fixture-upload"
	)

	var scans, unplanned atomic.Int32

	service := testPostingServer(t, company, true, false, &scans, &unplanned, time.Time{})
	since := time.Now().UTC().Truncate(utcDay).AddDate(0, 0, -1)

	var opts options

	opts.numinaURL, opts.limit, opts.since = service.URL, 20, since
	opts.posting.policyPath = secret(t, testPostingPolicy(company))
	opts.posting.tokenPath = secret(t, "fixture-ledger")

	var creds credentials

	creds.numinaToken = uploader
	inbox := numina.New(service.URL, uploader, service.Client())

	posting, err := preparePosting(t.Context(), opts, creds, service.Client(), inbox)
	if err != nil {
		t.Fatal(err)
	}

	if posting.apply {
		t.Fatal("a run without --post-ready-vouchers would write to the ledger")
	}

	opts.posting.apply = true

	applied, err := preparePosting(t.Context(), opts, creds, service.Client(), inbox)
	if err != nil || !applied.apply {
		t.Fatalf("--post-ready-vouchers was not passed on: %v", err)
	}

	opts.posting.tokenPath = secret(t, uploader)

	_, err = preparePosting(t.Context(), opts, creds, service.Client(), inbox)
	if !errors.Is(err, errPostingToken) {
		t.Fatalf("the upload key was accepted as the ledger key: %v", err)
	}

	start := posting.options.ScanSince
	if !posting.options.Since.Equal(since) || !start.Before(since) || start.IsZero() {
		t.Fatalf(
			"posting eligibility starts at %s, scan starts at %s, want --since %s with older evidence included",
			posting.options.Since,
			start,
			since,
		)
	}
}

func TestPostingOnlyScansTheReadOnlySharedReceiptFolder(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name         string
		readOnly     bool
		secondFolder bool
		wantScans    int32
	}{
		{name: "scans shared receipts", readOnly: true, secondFolder: false, wantScans: 1},
		{name: "refuses writable owner share", readOnly: false, secondFolder: false, wantScans: 0},
		{name: "refuses expanded mailbox share", readOnly: true, secondFolder: true, wantScans: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			const company = "00000000-0000-4000-8000-000000000101"

			var scans, unplanned atomic.Int32

			srv := testPostingServer(
				t,
				company,
				test.readOnly,
				test.secondFolder,
				&scans,
				&unplanned,
				time.Time{},
			)

			status, output := runPostingFixture(t, srv, company)
			if (status == 0) != (test.wantScans > 0) || scans.Load() != test.wantScans ||
				unplanned.Load() != 0 {
				t.Fatalf(
					"exit %d, scans %d, unplanned requests %d: %s",
					status,
					scans.Load(),
					unplanned.Load(),
					output,
				)
			}
		})
	}
}

func TestPostingReportsAnUnreadReceiptBeforeTheWindowAdvances(t *testing.T) {
	t.Parallel()

	const company = "00000000-0000-4000-8000-000000000101"

	var scans, unplanned atomic.Int32

	received := time.Now().UTC().Truncate(utcDay).AddDate(0, 0, -lookbackDays)
	srv := testPostingServer(t, company, true, false, &scans, &unplanned, received)

	status, output := runPostingFixture(t, srv, company)
	if status != 1 || scans.Load() != 1 || unplanned.Load() != 0 {
		t.Fatalf(
			"exit %d, scans %d, unplanned requests %d: %s",
			status,
			scans.Load(),
			unplanned.Load(),
			output,
		)
	}

	if !strings.Contains(output, "voucher review required before the rolling window advances") ||
		!strings.Contains(output, `"mailsWithUnreadReceiptsNearWindowEnd":1`) {
		t.Fatalf("expected the aggregate review reason and count: %s", output)
	}

	if strings.Contains(output, "receipt-fixture.pdf") ||
		strings.Contains(output, "billing@supplier.example") {
		t.Fatalf("review output includes message details: %s", output)
	}
}

func runPostingFixture(t *testing.T, srv *httptest.Server, company string) (int, string) {
	t.Helper()

	var out bytes.Buffer

	status := run(
		t.Context(),
		args(srv.URL, srv.URL, secret(t, "fixture-mail"), secret(t, "fixture-upload"),
			"--posting-policy-file", secret(t, testPostingPolicy(company)),
			"--numina-ledger-token-file", secret(t, "fixture-ledger")),
		&out,
		srv.Client(),
	)

	return status, out.String()
}

func testPostingServer(
	t *testing.T,
	company string,
	readOnly, secondFolder bool,
	scans, unplanned *atomic.Int32,
	received time.Time,
) *httptest.Server {
	t.Helper()

	var srv *httptest.Server

	folders := []any{map[string]any{"id": "receipt", testName: "Fixture"}}
	if secondFolder {
		folders = append(folders, map[string]any{"id": "unrelated", testName: "Private"})
	}

	srv = httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
			switch req.Method + " " + req.URL.Path {
			case "GET " + testNuminaProfilePath:
				writePostingProfile(writer, req, company)
			case "GET /v1/company":
				jmaptest.WriteJSON(
					writer,
					map[string]string{"id": company, "base_currency": "DKK"},
				)
			case "GET /jmap/session":
				jmaptest.WriteJSON(writer, map[string]any{
					"apiUrl":          srv.URL + "/jmap",
					"downloadUrl":     srv.URL + "/dl/{accountId}/{blobId}/{name}",
					"primaryAccounts": map[string]string{testMailCapability: "agent"},
					"accounts": map[string]any{
						"agent": map[string]any{"isPersonal": true, testReadOnly: false},
						"shared-owner": map[string]any{
							"isPersonal": false,
							testReadOnly: readOnly,
							"accountCapabilities": map[string]any{
								testMailCapability: map[string]any{},
							},
						},
					},
				})
			case "POST /jmap":
				testSharedMailbox(writer, req, folders, scans, unplanned, received)
			case "GET /dl/shared-owner/raw-fixture/message.eml":
				if !received.IsZero() {
					_, _ = io.WriteString(writer, "unsigned fixture")
				} else {
					unplanned.Add(1)
					writer.WriteHeader(http.StatusBadRequest)
				}
			default:
				unplanned.Add(1)
				writer.WriteHeader(http.StatusBadRequest)
			}
		}),
	)
	t.Cleanup(srv.Close)

	return srv
}

func testSharedMailbox(
	writer http.ResponseWriter,
	req *http.Request,
	folders []any,
	scans, unplanned *atomic.Int32,
	received time.Time,
) {
	method, call := jmaptest.Call(req)
	if call["accountId"] != "shared-owner" {
		unplanned.Add(1)
	}

	result := map[string]any{"accountId": call["accountId"]}

	switch method {
	case "Mailbox/get":
		result["list"] = folders
	case "Email/query":
		if !queriesReceiptFolder(call) {
			unplanned.Add(1)
		}

		scans.Add(1)

		result["total"], result["ids"] = 0, []string{}
		if !received.IsZero() {
			result["total"], result["ids"] = 1, []string{"mail-fixture"}
		}
	case "Email/get":
		if received.IsZero() {
			unplanned.Add(1)

			break
		}

		result["list"] = []any{map[string]any{
			"id": "mail-fixture", testBlobID: "raw-fixture", "receivedAt": received,
			"from": []map[string]string{{"email": "billing@supplier.example"}},
			"attachments": []any{
				map[string]any{
					testBlobID: "pdf-fixture",
					testName:   "receipt-fixture.pdf",
					"type":     "application/pdf",
					"size":     20,
				},
			},
		}}
	default:
		unplanned.Add(1)
	}

	jmaptest.WriteJSON(writer, map[string]any{"methodResponses": []any{[]any{method, result, "c"}}})
}

func queriesReceiptFolder(call map[string]any) bool {
	filter, _ := call["filter"].(map[string]any)
	conditions, _ := filter["conditions"].([]any)

	return call["calculateTotal"] == true && slices.ContainsFunc(conditions, func(value any) bool {
		condition, _ := value.(map[string]any)

		return condition["inMailbox"] == "receipt"
	})
}

// withoutSince drops --since and its day from a command line.
func withoutSince(cmdline []string) []string {
	at := slices.Index(cmdline, sinceArg)

	return slices.Delete(cmdline, at, at+2)
}

func TestCollectVouchersEndToEnd(t *testing.T) {
	t.Parallel()

	var moved []string

	mailSrv, numinaSrv := mailServer(t, &moved), numinaServer(t, http.StatusCreated)

	var out bytes.Buffer

	code := run(
		context.Background(),
		args(mailSrv.URL, numinaSrv.URL, secret(t, "pw with spaces\n"), secret(t, "numi_key\n")),
		&out,
		newHTTPClient(),
	)
	if code != 0 || len(moved) != 1 || !strings.Contains(out.String(), `"invoicesSent":1`) {
		t.Fatalf("exit %d moved %v\n%s", code, moved, out.String())
	}

	if strings.Contains(out.String(), "invoice.pdf") || strings.Contains(out.String(), "numi_key") {
		t.Fatal("logs must carry neither file names nor credentials")
	}
}

func TestCollectVouchersFailsWhenNuminaRefuses(t *testing.T) {
	t.Parallel()

	var moved []string

	mailSrv, numinaSrv := mailServer(t, &moved), numinaServer(t, http.StatusInternalServerError)

	var out bytes.Buffer
	if code := run(
		context.Background(),
		args(mailSrv.URL, numinaSrv.URL, secret(t, "pw"), secret(t, "k")),
		&out,
		newHTTPClient(),
	); code != 1 ||
		len(moved) != 0 {
		t.Fatalf("exit %d moved %v", code, moved)
	}
}

func TestSummaryFileHoldsOnlyTheCounts(t *testing.T) {
	t.Parallel()

	const counts = `{"finished":true,"mailsRead":1,"invoicesSent":%d,` +
		`"filesUploaded":%d,"filesNuminaAlreadyHad":0,"mailsFailed":%d}` + "\n"

	tests := map[string]struct {
		status, sent, failed, exit int
	}{
		"sent":    {status: http.StatusCreated, sent: 1, failed: 0, exit: 0},
		"refused": {status: http.StatusInternalServerError, sent: 0, failed: 1, exit: 1},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var moved []string

			mailSrv, numinaSrv := mailServer(t, &moved), numinaServer(t, test.status)
			path := secret(t, "left over from an earlier run, and longer than the counts are\n"+
				strings.Repeat("x", maxSecretBytes))

			code := run(
				t.Context(),
				args(mailSrv.URL, numinaSrv.URL, secret(t, "pw"), secret(t, "k"),
					"--limit=1", "--summary-file", path),
				io.Discard,
				newHTTPClient(),
			)
			if code != test.exit {
				t.Fatalf("exit %d, want %d", code, test.exit)
			}

			got, err := os.ReadFile(path) //nolint:gosec // The test created this file.
			if err != nil {
				t.Fatal(err)
			}

			if want := fmt.Sprintf(counts, test.sent, test.sent, test.failed); string(got) != want {
				t.Fatalf("summary file holds %q, want %q", got, want)
			}
		})
	}
}

func TestUnwritableSummaryFileDoesNotFailAFinishedRun(t *testing.T) {
	t.Parallel()

	var (
		moved []string
		out   bytes.Buffer
	)

	mailSrv, numinaSrv := mailServer(t, &moved), numinaServer(t, http.StatusCreated)

	code := run(
		t.Context(),
		args(mailSrv.URL, numinaSrv.URL, secret(t, "pw"), secret(t, "k"),
			"--summary-file", filepath.Join(t.TempDir(), "missing", "summary")),
		&out,
		newHTTPClient(),
	)
	if code != 0 || len(moved) != 1 || !strings.Contains(out.String(), "--summary-file") {
		t.Fatalf("exit %d moved %v\n%s", code, moved, out.String())
	}
}

func TestARunThatStopsEarlyLeavesNoEarlierCounts(t *testing.T) {
	t.Parallel()

	refusing := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(refusing.Close)

	for name, password := range map[string]string{
		"Numina check": secret(t, "pw"),
		"credentials":  filepath.Join(t.TempDir(), "missing"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := secret(t, `{"finished":true,"mailsRead":7}`)

			code := run(
				t.Context(),
				args(refusing.URL, refusing.URL, password, secret(t, "k"), "--summary-file", path),
				io.Discard,
				newHTTPClient(),
			)

			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}

			if code != 1 || info.Size() != 0 {
				t.Fatalf("exit %d, %d bytes of an earlier run left", code, info.Size())
			}
		})
	}
}

func TestSummaryFileIsRefusedWithPosting(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	code := run(
		t.Context(),
		args("https://m", "https://n", "password", "token",
			"--summary-file", "summary", "--posting-policy-file", "policy"),
		&out,
		newHTTPClient(),
	)
	if code != 1 || !strings.Contains(out.String(), errSummaryPosting.Error()) {
		t.Fatalf("exit %d\n%s", code, out.String())
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()

	password, token := secret(t, "pw"), secret(t, "k")

	cases := map[string][]string{
		"no command":      {},
		"unknown command": {"book"},
		"plain HTTP": args(
			"http://mail.example.com",
			"https://api.numina.app",
			password,
			token,
		),
		"no mail URL":      args("", "https://api.numina.app", password, token),
		"limit too high":   args("https://m", "https://n", password, token, "--limit", "501"),
		"two-line secret":  args("https://m", "https://n", secret(t, "a\nb\n"), token),
		"token with space": args("https://m", "https://n", password, secret(t, "a b")),
		"missing file":     args("https://m", "https://n", "/nonexistent", token),
		"no since":         withoutSince(args("https://m", "https://n", password, token)),
		"since not a day":  args("https://m", "https://n", password, token, "--since=2026-13-01"),
	}
	// Plain HTTP to a host that only starts like this machine, or a URL with no host.
	for _, bad := range []string{
		"http://localhost.attacker.example",
		"http://127.0.0.1.attacker.example",
		"http://localhost@attacker.example",
		"mail.example.com",
	} {
		cases["mail URL "+bad] = args(bad, "https://n", password, token)
		cases["Numina URL "+bad] = args("https://m", bad, password, token)
	}

	for name, cmdline := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// A refused run says so before it reaches any server.
			var out bytes.Buffer

			code := run(context.Background(), cmdline, &out, newHTTPClient())
			refused := strings.Contains(out.String(), "refused") ||
				strings.Contains(out.String(), "Usage")

			if code != 1 || !refused {
				t.Fatalf("exit %d\n%s", code, out.String())
			}
		})
	}
}

func TestSinceMustBeADay(t *testing.T) {
	t.Parallel()

	for day, want := range map[string]error{
		"2026-01-01":           nil,
		"":                     errSince,
		"2026-13-01":           errSince,
		"2026-02-30":           errSince,
		"2026-1-1":             errSince,
		"01-02-2026":           errSince,
		"2026-01-01T00:00:00Z": errSince,
	} {
		cmdline := args("https://m", "https://n", "p", "t", sinceArg, day)

		opts, err := parseFlags(cmdline[1:], io.Discard)
		if err == nil {
			err = opts.validate()
		}

		if !errors.Is(err, want) {
			t.Errorf("--since %q: %v, want %v", day, err, want)
		}
	}

	// A valid day passes through as its midnight in UTC.
	opts, _ := parseFlags(withoutSince(args("https://m", "https://n", "p", "t"))[1:], io.Discard)
	opts.sinceDay = "2026-03-31"

	err := opts.validate()
	if err != nil || !opts.since.Equal(time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC)) ||
		opts.since.Location() != time.UTC {
		t.Fatalf("since %v (%v)", opts.since, err)
	}
}

func TestFileBackedCollectorSettings(t *testing.T) {
	t.Parallel()

	cmdline := withoutSince(args("https://m", "https://n", "password", "token"))
	at := slices.Index(cmdline, "--mail-user")
	cmdline = slices.Delete(cmdline, at, at+2)
	cmdline = append(cmdline, "--mail-user-file", secret(t, "private-mailbox\n"))
	cmdline = append(cmdline, "--since-file", secret(t, "2026-03-31\n"))

	opts, err := parseFlags(cmdline[1:], io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	err = opts.validate()
	if err != nil {
		t.Fatal(err)
	}

	if opts.mailUser != "private-mailbox" ||
		opts.since != time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC) {
		t.Fatal("the collector did not load both settings from files")
	}
}

func TestRefusesConflictingFileBackedSettings(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"mail-user", "since"} {
		cmdline := args(
			"https://m",
			"https://n",
			"password",
			"token",
			"--"+name+"=",
			"--"+name+"-file",
			secret(t, "private-value"),
		)

		var out bytes.Buffer
		if code := run(t.Context(), cmdline, &out, newHTTPClient()); code != 1 ||
			!strings.Contains(
				out.String(),
				"--"+name+" and --"+name+"-file cannot be used together",
			) ||
			strings.Contains(out.String(), "private-value") {
			t.Fatalf("the CLI did not refuse both forms of --%s with a safe diagnostic", name)
		}
	}
}

func TestRefusesInvalidFileBackedStartDate(t *testing.T) {
	t.Parallel()

	cmdline := withoutSince(args("https://m", "https://n", "password", "token"))
	cmdline = append(cmdline, "--since-file", secret(t, "private-invalid-date\n"))

	var out bytes.Buffer
	if code := run(t.Context(), cmdline, &out, newHTTPClient()); code != 1 ||
		!strings.Contains(
			out.String(),
			errSince.Error(),
		) || strings.Contains(out.String(), "private-invalid-date") {
		t.Fatal("the CLI did not refuse the invalid start date with a safe diagnostic")
	}
}

func TestCheckURLAllowsHTTPOnlyToThisMachine(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]error{
		"https://mail.example.com":          nil,
		"http://localhost:8080":             nil,
		"http://127.0.0.1:8080":             nil,
		"http://[::1]:8080":                 nil,
		"http://localhost.attacker.example": errURLNotHTTPS,
		"http://127.0.0.1.attacker.example": errURLNotHTTPS,
		"ftp://localhost":                   errURLNotHTTPS,
		"https://":                          errURLNoHost,
		"https://%zz":                       errURLNoHost,
	} {
		got := checkURL(raw)
		if !errors.Is(got, want) {
			t.Errorf("checkURL(%q) = %v, want %v", raw, got, want)
		}
	}
}

// Kubernetes mounts a Secret as links: key -> ..data/key, and ..data -> a dated folder.
func TestReadSecretFollowsAKubernetesMountButNotALinkOutOfIt(t *testing.T) {
	t.Parallel()

	mount := t.TempDir()
	outside := secret(t, "outside")

	err := errors.Join(
		os.Mkdir(filepath.Join(mount, "..2027_01_01"), 0o700),
		os.WriteFile(filepath.Join(mount, "..2027_01_01", "key"), []byte("fixture\n"), 0o600),
		os.Symlink("..2027_01_01", filepath.Join(mount, "..data")),
		os.Symlink(filepath.Join("..data", "key"), filepath.Join(mount, "key")),
		os.Symlink(outside, filepath.Join(mount, "escape")),
	)
	if err != nil {
		t.Fatal(err)
	}

	got, err := readSecret(filepath.Join(mount, "key"))
	if err != nil || got != "fixture" {
		t.Fatalf("a mounted Secret must be readable: %v", err)
	}

	_, err = readSecret(filepath.Join(mount, "escape"))
	if !errors.Is(err, errSecretUnreadable) {
		t.Fatalf("a link out of the folder must be refused: %v", err)
	}
}
