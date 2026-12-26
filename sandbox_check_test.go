package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

const verifyCommand = "verify-sandbox"

type identityTransport struct {
	t       *testing.T
	status  int
	profile string
	calls   int
}

func (tr *identityTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tr.calls++
	if tr.calls != 1 || req.Method != http.MethodGet ||
		req.URL.String() != "https://api.numina.app/v1/me" || req.ContentLength != 0 ||
		req.Header.Get("Authorization") != "Bearer "+fixtureSharedKey {
		tr.t.Fatal("verification must only read the profile with the staged key")
	}

	if tr.status == 0 {
		return nil, io.ErrUnexpectedEOF
	}

	answer := httptest.NewRecorder()
	answer.Header().Set("Location", "https://redirect.invalid/")
	answer.WriteHeader(tr.status)
	_, _ = answer.WriteString(tr.profile)

	return answer.Result(), nil
}

func verifyArgs(t *testing.T) []string {
	t.Helper()

	return []string{
		verifyCommand,
		numinaCompanyArg,
		fixtureCompanyID,
		sandboxArg,
		secret(t, fixtureCompanyID+"\n"),
		numinaFileArg,
		secret(t, fixtureSharedKey),
	}
}

func (tr *identityTransport) check(args []string, wantCode, wantCalls int) {
	tr.t.Helper()

	client := newHTTPClient()
	client.Transport = tr

	var out bytes.Buffer

	code := run(tr.t.Context(), args, &out, client)
	if code != wantCode || tr.calls != wantCalls {
		tr.t.Fatalf(
			"got code %d and %d requests, want %d and %d",
			code,
			tr.calls,
			wantCode,
			wantCalls,
		)
	}

	for _, private := range []string{fixtureCompanyID, fixtureSharedKey, tr.t.Name(), "sensitive-detail"} {
		if strings.Contains(out.String(), private) {
			tr.t.Fatal("private details in command output")
		}
	}
}

func TestVerifySharedSandbox(t *testing.T) {
	t.Parallel()

	transport := identityTransport{t: t, status: http.StatusOK, profile: sandboxProfile, calls: 0}
	transport.check(verifyArgs(t), 0, 1)

	// Match the single-argument form used by the scheduled jobs' manifests.
	mounted := []string{
		verifyCommand,
		numinaCompanyArg + "=" + fixtureCompanyID,
		sandboxArg + "=" + secret(t, fixtureCompanyID),
		numinaFileArg + "=" + secret(t, fixtureSharedKey),
	}
	transport.calls = 0
	transport.check(mounted, 0, 1)
}

func TestVerifySharedSandboxRefusesUnsafeArguments(t *testing.T) {
	t.Parallel()

	token := secret(t, fixtureSharedKey)
	pin := secret(t, fixtureCompanyID)
	company := []string{numinaCompanyArg, fixtureCompanyID}
	files := []string{sandboxArg, pin, numinaFileArg, token}
	valid := slices.Clip(slices.Concat(company, files))
	other := secret(t, "7e112312-e4e0-49f6-a6f1-ecb6afc0c003")

	for name, args := range map[string][]string{
		"no pin":           {numinaCompanyArg, fixtureCompanyID, numinaFileArg, token},
		"no company":       files,
		"no token":         {numinaCompanyArg, fixtureCompanyID, sandboxArg, pin},
		"mismatched pin":   {numinaCompanyArg, fixtureCompanyID, sandboxArg, other, numinaFileArg, token},
		"missing file":     {numinaCompanyArg, fixtureCompanyID, sandboxArg, t.TempDir() + "/missing", numinaFileArg, token},
		"invalid UUID":     {numinaCompanyArg, "invalid", sandboxArg, secret(t, "invalid"), numinaFileArg, token},
		"pin as key":       {numinaCompanyArg, fixtureCompanyID, sandboxArg, pin, numinaFileArg, pin},
		"duplicate pin":    append(valid, sandboxArg, pin),
		"replaced key":     append(valid, numinaFileArg, token),
		"repeated company": append(valid, company...),
		"invalid key":      {numinaCompanyArg, fixtureCompanyID, sandboxArg, pin, numinaFileArg, secret(t, "one two")},
		"multiline":        {numinaCompanyArg, fixtureCompanyID, sandboxArg, pin, numinaFileArg, secret(t, "one\ntwo")},
		"redirect API":     append(valid, numinaURLArg, "https://redirect.invalid"),
		"mail":             append(valid, "--mail-user", "sensitive-detail"),
		"stripe":           append(valid, "--stripe-key-file", token),
		"live":             append(valid, "--live"),
		"posting":          append(valid, "--post-ready-vouchers"),
		"operand":          append(valid, "sensitive-detail"),
		"unknown option":   append(valid, "--sensitive-detail"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tr := identityTransport{t: t, status: http.StatusOK, profile: sandboxProfile, calls: 0}
			tr.check(append([]string{verifyCommand}, args...), 1, 0)
		})
	}
}

func TestVerifySharedSandboxRefusesUnverifiedIdentity(t *testing.T) {
	t.Parallel()

	for name, profile := range map[string]string{
		"another company":    strings.Replace(sandboxProfile, fixtureCompanyID, "7e112312-e4e0-49f6-a6f1-ecb6afc0c002", 1),
		"session":            strings.Replace(sandboxProfile, "null", `{"id":"sensitive-detail"}`, 1),
		"oauth":              strings.Replace(sandboxProfile, "api_key", "oauth", 1),
		"receipt only":       fixtureProfile,
		"draft only":         journalProfile,
		"more permissions":   strings.Replace(sandboxProfile, `"bank:read"`, `"bank:read","bank:write"`, 1),
		"missing permission": strings.Replace(sandboxProfile, `"bank:read",`, "", 1),
		"malformed":          "sensitive-detail",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tr := identityTransport{t: t, status: http.StatusOK, profile: profile, calls: 0}
			tr.check(verifyArgs(t), 1, 1)
		})
	}
}

func TestVerifySharedSandboxRefusesUnavailableProfile(t *testing.T) {
	t.Parallel()

	for _, status := range []int{0, http.StatusFound, http.StatusForbidden, http.StatusServiceUnavailable} {
		tr := identityTransport{t: t, status: status, profile: sandboxProfile, calls: 0}
		tr.check(verifyArgs(t), 1, 1)
	}
}
