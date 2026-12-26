package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	numinaCompanyArg      = "--numina-company-id"
	numinaFileArg         = "--numina-token-file"
	numinaURLArg          = "--numina-url"
	sinceArg              = "--since"
	testNuminaProfilePath = "/v1/me"

	fixtureCompanyID = "7e112312-e4e0-49f6-a6f1-ecb6afc0c001"
	fixtureUploadKey = "fixture-upload-key"
	fixtureProfile   = `{"auth_type":"api_key","user":null,` +
		`"company":{"id":"` + fixtureCompanyID + `"},"scopes":["documents:write"]}`
)

func TestCollectVouchersRejectsAnInvalidConfiguredCompanyID(t *testing.T) {
	t.Parallel()

	for _, invalidID := range []string{"", "not-a-company-uuid"} {
		_, err := parseFlags([]string{numinaCompanyArg, invalidID}, io.Discard)
		if !errors.Is(err, errNuminaCompanyID) {
			t.Fatal("an explicit company option must name a UUID")
		}
	}
}

func TestCollectVouchersAcceptsTheConfiguredNuminaCompany(t *testing.T) {
	t.Parallel()

	var uploaded atomic.Bool

	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
			if req.Header.Get("Authorization") != "Bearer "+fixtureUploadKey {
				t.Error("profile and upload must use the same API key")
			}

			switch {
			case req.Method == http.MethodGet && req.URL.Path == testNuminaProfilePath:
				_, _ = io.WriteString(writer, fixtureProfile)
			case req.Method == http.MethodPost && req.URL.Path == "/v1/attachments":
				uploaded.Store(true)
				writer.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(writer, `{"attachment":{"id":"d1"}}`)
			default:
				http.NotFound(writer, req)
			}
		}),
	)
	t.Cleanup(server.Close)

	var (
		moved []string
		out   bytes.Buffer
	)

	mailSrv := mailServer(t, &moved)
	cmd := args(mailSrv.URL, server.URL, secret(t, "fixture-password"), secret(t, fixtureUploadKey),
		numinaCompanyArg, fixtureCompanyID)

	if code := run(context.Background(), cmd, &out, newHTTPClient()); code != 0 ||
		!uploaded.Load() || len(moved) != 1 {
		t.Fatal("the approved company's voucher must upload and mark the mail")
	}
}

func TestCollectVouchersRejectsUnverifiedCompanyBeforeReadingMail(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name    string
		profile string
		status  int
	}{
		{"wrong company", strings.Replace(fixtureProfile, fixtureCompanyID,
			"7e112312-e4e0-49f6-a6f1-ecb6afc0c002", 1), http.StatusOK},
		{"unexpected scope", strings.Replace(fixtureProfile,
			`["documents:write"]`, `["documents:write","journal:book"]`, 1), http.StatusOK},
		{"oauth user", strings.Replace(fixtureProfile, `"api_key"`, `"oauth"`, 1), http.StatusOK},
		{"missing user field", strings.Replace(fixtureProfile, `"user":null,`, "", 1), http.StatusOK},
		{"refused", "private response text", http.StatusUnauthorized},
		{"malformed profile", "private response text", http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assertCompanyRefusal(t, test.status, test.profile)
		})
	}
}

func assertCompanyRefusal(t *testing.T, status int, profile string) {
	t.Helper()
	assertProfileRefusal(t, status, profile, numinaCompanyArg, fixtureCompanyID)
}

func assertProfileRefusal(t *testing.T, status int, profile string, flags ...string) {
	t.Helper()

	var profileCalls atomic.Int32

	mailSrv := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
			t.Error("unverified company must not cause any mailbox request")
			http.NotFound(writer, req)
		}),
	)
	t.Cleanup(mailSrv.Close)

	numinaSrv := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
			if req.Method != http.MethodGet || req.URL.Path != testNuminaProfilePath ||
				req.Header.Get("Authorization") != "Bearer "+fixtureUploadKey {
				t.Error("an unverified run can only check the upload key's profile")
			}

			profileCalls.Add(1)
			writer.WriteHeader(status)
			_, _ = io.WriteString(writer, profile)
		}),
	)
	t.Cleanup(numinaSrv.Close)

	var out bytes.Buffer

	cmd := args(
		mailSrv.URL,
		numinaSrv.URL,
		secret(t, "fixture-password"),
		secret(t, fixtureUploadKey),
		flags...,
	)
	if code := run(context.Background(), cmd, &out, newHTTPClient()); code != 1 ||
		profileCalls.Load() != 1 || !strings.Contains(out.String(), "before reading mail") {
		t.Fatal("the collector must refuse an unverified profile before reading mail or uploading")
	}

	if strings.Contains(out.String(), "private response text") ||
		strings.Contains(out.String(), fixtureUploadKey) {
		t.Fatal("the credential check must suppress the response and API key")
	}
}
