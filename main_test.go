package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/bookkeeper/internal/jmaptest"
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
				"primaryAccounts": map[string]string{"urn:ietf:params:jmap:mail": "a"},
				"accounts":        map[string]any{"a": map[string]any{"isReadOnly": false}},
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
			map[string]any{"id": "in", "name": "Inbox", "role": "inbox"},
		}
	case "Email/query":
		result["ids"] = []string{"e1"}
	case "Email/get":
		result["list"] = []any{
			map[string]any{
				"id":      "e1",
				"subject": "Invoice 42",
				"attachments": []any{
					map[string]any{
						"blobId": "b",
						"type":   "application/pdf",
						"name":   "invoice.pdf",
						"size":   12,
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

	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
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
		"collect-vouchers",
		"--mail-url",
		mailURL,
		"--mail-user",
		"bilag",
		"--mail-password-file",
		password,
		numinaURLArg,
		numinaURL,
		"--numina-token-file",
		token,
		sinceArg,
		"2026-01-01",
	}, extra...)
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
