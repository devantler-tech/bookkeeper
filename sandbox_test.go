package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	sandboxArg     = "--shared-sandbox-company-file"
	sandboxProfile = `{"auth_type":"api_key","user":null,"company":{"id":"` + fixtureCompanyID +
		`"},"scopes":["journal:write","documents:write","journal:read","contacts:read","bank:read","documents:read"]}`
)

func checkSandboxDraftReplay(t *testing.T, pin, token string) {
	t.Helper()

	fake := newBooks(t, danishInvoice, movement("sale", "charge", recently(), 10000, 330, paidBy))
	fake.profile = sandboxProfile

	code, sum, out := fake.run(t, sandboxArg, pin, "--numina-token-file", token)
	if code != 0 || sum["drafted"] != 1 || fake.documents != 1 {
		t.Fatalf("expected the sandbox draft and its attachment: %d %s", code, out)
	}

	code, sum, out = fake.run(t, sandboxArg, pin, "--numina-token-file", token)
	if code != 0 || sum["existing"] != 1 || len(fake.drafts) != 1 || fake.documents != 1 {
		t.Fatalf("sandbox replay must preserve the draft and attachment: %d %s", code, out)
	}
}

func TestSharedSandboxRehearsesBothJobs(t *testing.T) {
	t.Parallel()

	pin := secret(t, fixtureCompanyID+"\n")
	token := secret(t, fixtureJournalKey)
	checkSandboxDraftReplay(t, pin, token)

	var moved []string

	mailbox := mailServer(t, &moved)
	invoice := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
			if req.Header.Get("Authorization") != "Bearer "+fixtureJournalKey {
				t.Error("the collector must use the same test key")
			}

			switch req.Method + " " + req.URL.Path {
			case "GET /v1/me":
				_, _ = io.WriteString(writer, sandboxProfile)
			case "POST /v1/attachments":
				writer.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(writer, `{"attachment":{"id":"d1"}}`)
			default:
				t.Error("unexpected receipt operation")
				http.NotFound(writer, req)
			}
		}),
	)
	t.Cleanup(invoice.Close)

	cmd := args(mailbox.URL, invoice.URL, secret(t, "fixture-password"), token,
		numinaCompanyArg, fixtureCompanyID, sandboxArg, pin)
	if run(t.Context(), cmd, io.Discard, newHTTPClient()) != 0 || len(moved) != 1 {
		t.Fatal("expected a single receipt to upload and be marked")
	}
}

func TestSharedSandboxRefusesUnexpectedProfiles(t *testing.T) {
	t.Parallel()

	for name, profile := range map[string]string{
		"wrong company": strings.Replace(sandboxProfile, fixtureCompanyID, "another", 1),
		"user session":  strings.Replace(sandboxProfile, "null", `{"id":"someone"}`, 1),
		"oauth":         strings.Replace(sandboxProfile, "api_key", "oauth", 1),
		"missing":       strings.Replace(sandboxProfile, `"documents:read"`, `"other"`, 1),
		"extra":         strings.Replace(sandboxProfile, `"bank:read"`, `"bank:read","bank:write"`, 1),
		"duplicate":     strings.Replace(sandboxProfile, `"bank:read"`, `"bank:read","bank:read"`, 1),
		"posting":       strings.Replace(sandboxProfile, `"journal:read"`, `"journal:read","journal:book"`, 1),
		"receipt only":  fixtureProfile,
		"journal only":  journalProfile,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := newBooks(t, danishInvoice)
			fake.profile = profile

			code, _, out := fake.run(t, sandboxArg, secret(t, fixtureCompanyID))
			if code != 1 || fake.from != "" || !strings.Contains(out, "before reading Stripe") {
				t.Fatal("unexpected profile reached Stripe or failed for another reason")
			}
		})
	}
}

func TestSharedSandboxIsOptIn(t *testing.T) {
	t.Parallel()
	assertCompanyRefusal(t, http.StatusOK, sandboxProfile)
	fake := newBooks(t, danishInvoice)

	fake.profile = sandboxProfile

	code, _, out := fake.run(t)
	if code != 1 || fake.from != "" || !strings.Contains(out, "before reading Stripe") {
		t.Fatal("normal sync must reject shared access")
	}
}

func TestSharedSandboxRequiresAnIndependentPinAndTestMode(t *testing.T) {
	t.Parallel()

	pin := secret(t, fixtureCompanyID)
	for name, extra := range map[string][]string{
		"live":         {sandboxArg, pin, "--live", "--stripe-key-file", secret(t, "rk_live_fixture")},
		"other pin":    {sandboxArg, secret(t, "7e112312-e4e0-49f6-a6f1-ecb6afc0c002")},
		"absent pin":   {sandboxArg, t.TempDir() + "/missing"},
		"invalid pin":  {sandboxArg, secret(t, "invalid")},
		"repeated pin": {sandboxArg, pin, sandboxArg, pin},
		"empty pin":    {sandboxArg, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := newBooks(t, danishInvoice)

			fake.profile = sandboxProfile
			if code, _, _ := fake.run(t, extra...); code != 1 || fake.from != "" {
				t.Fatal("unsafe combination reached Stripe")
			}
		})
	}
}

func TestSharedSandboxCollectorRequiresCompanyAndRefusesPosting(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("unsafe configuration made a request")
	}))
	t.Cleanup(srv.Close)

	for _, extra := range [][]string{
		{},
		{numinaCompanyArg, fixtureCompanyID, "--posting-policy-file", "/unused", "--numina-ledger-token-file", "/unused"},
		{numinaCompanyArg, fixtureCompanyID, "--post-ready-vouchers"},
	} {
		cmd := args(
			srv.URL,
			srv.URL,
			secret(t, "password"),
			secret(t, fixtureJournalKey),
			sandboxArg,
			secret(t, fixtureCompanyID),
		)

		var out bytes.Buffer
		if run(t.Context(), append(cmd, extra...), &out, newHTTPClient()) != 1 ||
			!strings.Contains(out.String(), "shared sandbox") {
			t.Fatalf("expected sandbox refusal, got %s", out.String())
		}
	}
}
