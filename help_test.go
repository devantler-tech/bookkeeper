package main

import (
	"bytes"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestCLIHelp(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		command []string
		usage   []string
	}{
		{
			command: nil,
			usage: []string{
				"Usage: bookkeeper collect-vouchers --mail-url",
				"Usage: bookkeeper sync-stripe --stripe-key-file",
				"Usage: bookkeeper verify-sandbox --numina-token-file",
			},
		},
		{
			command: []string{collectVouchersCommand},
			usage:   []string{"Usage of collect-vouchers:", "-mail-url"},
		},
		{
			command: []string{syncStripe},
			usage:   []string{"Usage of sync-stripe:", "-stripe-key-file"},
		},
		{
			command: []string{verifySandbox},
			usage:   []string{"Usage of verify-sandbox:", "-numina-token-file"},
		},
	} {
		for _, option := range []string{"-h", "--help"} {
			cmdline := slices.Concat(test.command, []string{option})
			t.Run(strings.Join(cmdline, " "), func(t *testing.T) {
				t.Parallel()

				code, out := runCLIWithoutHTTP(t, cmdline)
				if code != 0 {
					t.Fatalf("exit %d, want 0\n%s", code, out)
				}

				for _, want := range test.usage {
					if !strings.Contains(out, want) {
						t.Errorf("missing %q in help output\n%s", want, out)
					}
				}
			})
		}
	}
}

func TestCLIRefusesUnknownFlags(t *testing.T) {
	t.Parallel()

	const (
		unknown = "unrecognized-option"
		detail  = "flag provided but not defined: -" + unknown
	)

	for _, test := range []struct {
		command, diagnostic string
	}{
		{collectVouchersCommand, detail},
		{syncStripe, detail},
		{verifySandbox, `"msg":"refused sandbox check settings"`},
	} {
		t.Run(test.command, func(t *testing.T) {
			t.Parallel()

			code, out := runCLIWithoutHTTP(t, []string{test.command, "--" + unknown})
			if code != 1 || !strings.Contains(out, test.diagnostic) {
				t.Fatalf("exit %d, want 1 with %q\n%s", code, test.diagnostic, out)
			}

			if test.command == verifySandbox &&
				(strings.Contains(out, unknown) || strings.Contains(out, "Usage of")) {
				t.Fatal("sandbox refusal exposed flag diagnostics")
			}
		})
	}
}

func runCLIWithoutHTTP(t *testing.T, cmdline []string) (int, string) {
	t.Helper()

	var out bytes.Buffer

	client := newHTTPClient()
	client.Transport = unexpectedCLIRequest{t: t}
	code := run(t.Context(), cmdline, &out, client)

	return code, out.String()
}

type unexpectedCLIRequest struct {
	t *testing.T
}

func (transport unexpectedCLIRequest) RoundTrip(*http.Request) (*http.Response, error) {
	transport.t.Error("CLI argument handling attempted an HTTP request")

	return nil, io.ErrUnexpectedEOF
}
