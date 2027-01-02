// Command bookkeeper keeps a Numina company's books moving without AI tokens. Its
// collect-vouchers command sends supplier invoices from a JMAP mailbox to Numina's inbox, and
// sync-stripe drafts the journal entries for payments taken through Stripe.
// verify-sandbox checks the shared test key before either job runs.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/devantler-tech/bookkeeper/internal/mail"
	"github.com/devantler-tech/bookkeeper/internal/numina"
	"github.com/devantler-tech/bookkeeper/internal/posting"
	"github.com/devantler-tech/bookkeeper/internal/vouchers"
)

const (
	maxSecretBytes = 4096
	// defaultLimit, minLimit and maxLimit bound how many mails one run reads.
	defaultLimit = 100
	minLimit     = 1
	maxLimit     = 500
	// httpTimeout bounds one HTTP exchange with the mail server or Numina.
	httpTimeout = 60 * time.Second
	// dayLayout is how --since names a day; it parses to that day's midnight in UTC.
	dayLayout = "2006-01-02"
	// summaryFileMode keeps a newly created summary file to its owner.
	summaryFileMode = 0o600
)

const numinaCompanyFlag = "numina-company-id"

const usage = `Usage: bookkeeper collect-vouchers --mail-url <https://mail.example.com>
	(--mail-user <user> | --mail-user-file <path>) --mail-password-file <path>
	--numina-token-file <path> (--since <YYYY-MM-DD> | --since-file <path>)
	[--numina-company-id <UUID>] [--summary-file <path>] [flags]

Usage: bookkeeper sync-stripe --stripe-key-file <path> [--live]
	--numina-token-file <path> --numina-company-id <UUID> --since <YYYY-MM-DD>
	--balance-account <n> --fee-account <n> --sales-account <n> --eu-sales-account <n>
	--sales-tax-rate <txr_...> [flags]

Usage: bookkeeper verify-sandbox --numina-token-file <path>
	--numina-company-id <UUID> --shared-sandbox-company-file <path>`

var (
	errURLRequired      = errors.New("is required")
	errURLNoHost        = errors.New("must be a full URL such as https://mail.example.com")
	errURLNotHTTPS      = errors.New("must use HTTPS")
	errUserOrLimit      = errors.New("--mail-user is required and --limit must be 1-500")
	errSince            = errors.New("--since is required, as a day such as 2026-01-01")
	errSettingConflict  = errors.New("cannot be used together")
	errNoSecretFile     = errors.New("no file given")
	errSecretUnreadable = errors.New("the file cannot be read")
	errSecretNotOneLine = errors.New("the file must hold exactly one line")
	errUnusableToken    = errors.New("no usable Numina API key")
	errNuminaCompanyID  = errors.New("--numina-company-id must be a UUID")
	errSummaryPosting   = errors.New("--summary-file cannot be used with voucher posting")

	numinaCompanyIDPattern = regexp.MustCompile(
		"^[0-9A-Fa-f]{8}(-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}$",
	)
)

// options are the collect-vouchers flags.
type options struct {
	mailURL          string
	mailUser         string
	mailUserFile     string
	mailPasswordFile string
	numinaURL        string
	numinaTokenFile  string
	numinaCompanyID  string
	sandbox          sandboxPin
	folder           string
	limit            int
	sinceDay         string // calendar day supplied directly or in the file
	sinceFile        string
	summaryFile      string
	since            time.Time // sinceDay's midnight in UTC, set by validate
	posting          postingFlags
}

// credentials are the secrets read from the files the flags name.
type credentials struct {
	mailPassword string
	numinaToken  string
}

const collectVouchersCommand = "collect-vouchers"

func run(ctx context.Context, args []string, output io.Writer, httpClient *http.Client) int {
	log := slog.New(slog.NewJSONHandler(output, nil))

	if len(args) > 0 {
		switch args[0] {
		case verifySandbox:
			return runSandboxCheck(ctx, args[1:], output, httpClient, log)
		case syncStripe:
			return runStripeSync(ctx, args[1:], output, httpClient, log)
		case collectVouchersCommand:
			return runCollectVouchers(ctx, args[1:], output, httpClient, log)
		}
	}

	_, _ = fmt.Fprintln(output, usage)

	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		return 0
	}

	return 1
}

func flagParseExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}

	return 1
}

func runCollectVouchers(
	ctx context.Context,
	args []string,
	output io.Writer,
	httpClient *http.Client,
	log *slog.Logger,
) int {
	opts, err := parseFlags(args, output)
	if err != nil {
		return flagParseExit(err)
	}

	// Empty until this run has counts, so a run that stops early never leaves an earlier result.
	replaceSummary(opts.summaryFile, nil, log)

	err = opts.validate()
	if err != nil {
		log.Error("refused: " + err.Error())

		return 1
	}

	creds, err := readCredentials(opts, log)
	if err != nil {
		return 1
	}

	return collectVouchers(ctx, opts, creds, httpClient, log)
}

func parseFlags(args []string, output io.Writer) (options, error) {
	var opts options

	flags := flag.NewFlagSet(collectVouchersCommand, flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&opts.mailURL, "mail-url", "", "base URL of the JMAP server")
	flags.StringVar(&opts.mailUser, "mail-user", "", "mail account to read")
	flags.StringVar(&opts.mailUserFile, "mail-user-file", "", "file holding the mail account name")
	flags.StringVar(
		&opts.mailPasswordFile,
		"mail-password-file",
		"",
		"file holding the mail account's password",
	)
	numinaFlags(flags, &opts.numinaURL, &opts.numinaTokenFile, &opts.numinaCompanyID)
	opts.sandbox.register(flags)
	flags.StringVar(&opts.folder, "folder", "", "folder to read; empty means the inbox")
	flags.IntVar(&opts.limit, "limit", defaultLimit, "the most mails one run reads (1-500)")
	flags.StringVar(
		&opts.sinceDay,
		"since",
		"",
		"earliest eligible receipt day, as YYYY-MM-DD in UTC",
	)
	opts.posting.register(flags)
	flags.StringVar(
		&opts.sinceFile,
		"since-file",
		"",
		"file holding the first day to collect, as YYYY-MM-DD in UTC",
	)
	flags.StringVar(
		&opts.summaryFile,
		"summary-file",
		"",
		"file to write the run's counts to, such as /dev/termination-log in Kubernetes",
	)

	err := flags.Parse(args)
	if err != nil {
		return opts, fmt.Errorf("parse flags: %w", err)
	}

	provided := make(map[string]bool)

	flags.Visit(func(option *flag.Flag) { provided[option.Name] = true })

	err = opts.validateFlagSelection(provided)
	if err != nil {
		_, _ = fmt.Fprintln(output, "refused:", err)
	}

	return opts, err
}

// numinaFlags adds the settings both daily jobs use to reach the books.
func numinaFlags(flags *flag.FlagSet, address, tokenFile, companyID *string) {
	flags.StringVar(address, "numina-url", numina.DefaultBaseURL, "Numina API base URL")
	flags.StringVar(tokenFile, "numina-token-file", "", "file holding the Numina API key")
	flags.StringVar(companyID, numinaCompanyFlag, "", "expected Numina company UUID")
}

func (o *options) validateFlagSelection(provided map[string]bool) error {
	if provided[numinaCompanyFlag] && !numinaCompanyIDPattern.MatchString(o.numinaCompanyID) {
		return errNuminaCompanyID
	}

	if o.summaryFile != "" && o.posting.configured() {
		return errSummaryPosting
	}

	for _, name := range []string{"mail-user", "since"} {
		if provided[name] && provided[name+"-file"] {
			return fmt.Errorf("--%s and --%s-file %w", name, name, errSettingConflict)
		}
	}

	return nil
}

// validate resolves file-backed settings and checks the collection inputs before
// the caller opens the password and token files.
func (o *options) validate() error {
	err := o.sandbox.validate(o.numinaCompanyID, o.posting.configured())
	if err != nil {
		return err
	}

	err = checkURL(o.mailURL)
	if err != nil {
		return fmt.Errorf("--mail-url %w", err)
	}

	err = checkURL(o.numinaURL)
	if err != nil {
		return fmt.Errorf("--numina-url %w", err)
	}

	if (o.mailUser == "" && o.mailUserFile == "") || o.limit < minLimit || o.limit > maxLimit {
		return errUserOrLimit
	}

	err = o.readFileSettings()
	if err != nil {
		return err
	}

	// Without a first day, a migrated mailbox would send years of old invoices to Numina.
	since, err := time.Parse(dayLayout, o.sinceDay)
	if err != nil {
		return errSince
	}

	o.since = since

	return o.posting.validate()
}

func (o *options) readFileSettings() error {
	settings := []struct {
		flagName string
		path     string
		value    *string
	}{
		{"mail-user-file", o.mailUserFile, &o.mailUser},
		{"since-file", o.sinceFile, &o.sinceDay},
	}
	for _, setting := range settings {
		if setting.path == "" {
			continue
		}

		value, err := readSecret(setting.path)
		if err != nil {
			return fmt.Errorf("--%s: %w", setting.flagName, err)
		}

		*setting.value = value
	}

	return nil
}

// readCredentials reads both secret files, logging why a run is refused when one is unusable.
func readCredentials(opts options, log *slog.Logger) (credentials, error) {
	password, err := readSecret(opts.mailPasswordFile)
	if err != nil {
		log.Error("refused: no usable mail password", "error", err.Error())

		return credentials{}, err
	}

	token, err := readSecret(opts.numinaTokenFile)
	if err != nil || strings.ContainsAny(token, " \t") {
		log.Error("refused: no usable Numina API key")

		return credentials{}, errUnusableToken
	}

	return credentials{mailPassword: password, numinaToken: token}, nil
}

// collectVouchers runs one pass and logs its summary, which holds counts only.
func collectVouchers(
	ctx context.Context,
	opts options,
	creds credentials,
	httpClient *http.Client,
	log *slog.Logger,
) int {
	inbox := numina.New(opts.numinaURL, creds.numinaToken, httpClient)

	if opts.posting.policyPath == "" {
		err := opts.verifyInbox(ctx, inbox)
		if err != nil {
			log.Error("run stopped before reading mail", "error", err.Error())

			return 1
		}
	}

	posting, err := preparePosting(ctx, opts, creds, httpClient, inbox)
	if err != nil {
		log.Error("voucher posting configuration refused", "error", err.Error())

		return 1
	}

	if posting.account != "" {
		log.Warn("only the receipt folder is read; collect other invoices with a separate schedule")

		box := mail.NewShared(
			opts.mailURL, opts.mailUser, creds.mailPassword, posting.account, httpClient,
		)

		err := posting.reconcile(ctx, box, inbox, log)
		if err != nil {
			log.Error("voucher posting run stopped", "error", err.Error())

			return 1
		}

		return 0
	}

	return sendVouchers(
		ctx,
		opts,
		mail.New(opts.mailURL, opts.mailUser, creds.mailPassword, httpClient),
		inbox,
		log,
	)
}

// sendVouchers sends the invoices in box to inbox and reports what it counted.
func sendVouchers(
	ctx context.Context,
	opts options,
	box vouchers.Mailbox,
	inbox vouchers.Inbox,
	log *slog.Logger,
) int {
	sum, err := vouchers.Collect(ctx, box, inbox, vouchers.Options{
		Folder: opts.folder, Limit: opts.limit, Since: opts.since,
		ScanSince: time.Time{}, ReviewBefore: time.Time{},
	}, log)
	writeSummary(opts.summaryFile, sum, err == nil, log)

	if err != nil {
		log.Error("run stopped", "error", err.Error(), "summary", sum)

		return 1
	}

	log.Info("run finished", "summary", sum)

	if sum.Failed > 0 {
		return 1
	}

	return 0
}

// writeSummary leaves the run's counts where the owner can read them without the log.
func writeSummary(path string, sum vouchers.Summary, finished bool, log *slog.Logger) {
	line := fmt.Sprintf(
		`{"finished":%t,"mailsRead":%d,"invoicesSent":%d,"filesUploaded":%d,`+
			`"filesNuminaAlreadyHad":%d,"mailsFailed":%d}`+"\n",
		finished, sum.Mails, sum.Invoices, sum.Uploaded, sum.Duplicates, sum.Failed,
	)
	replaceSummary(path, []byte(line), log)
}

// replaceSummary never fails the run: the mail matters more than its report.
func replaceSummary(path string, content []byte, log *slog.Logger) {
	if path == "" {
		return
	}

	err := os.WriteFile(path, content, summaryFileMode)
	if err != nil {
		log.Warn("the run's counts could not be written to --summary-file")
	}
}

// checkURL accepts HTTPS, and plain HTTP only to this machine for local testing. It compares the
// parsed host, because a prefix such as http://localhost also matches http://localhost.example.
func checkURL(raw string) error {
	if raw == "" {
		return errURLRequired
	}

	target, err := url.Parse(raw)
	if err != nil || target.Host == "" {
		return errURLNoHost
	}

	switch target.Scheme {
	case "https":
		return nil
	case "http":
		if slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, target.Hostname()) {
			return nil
		}
	}

	return errURLNotHTTPS
}

func readSecret(path string) (string, error) {
	if path == "" {
		return "", errNoSecretFile
	}

	data, err := readBoundedFile(path, maxSecretBytes)
	if err != nil {
		return "", err
	}

	secret := strings.TrimRight(string(data), "\r\n")
	if secret == "" || strings.ContainsAny(secret, "\r\n") {
		return "", errSecretNotOneLine
	}

	return secret, nil
}

func readBoundedFile(path string, limit int64) ([]byte, error) {
	file, err := os.OpenInRoot(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return nil, errSecretUnreadable
	}

	// The file is only read, so a failed close loses nothing.
	defer func() { _ = file.Close() }()

	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errSecretUnreadable
	}

	return data, nil
}

func newHTTPClient() *http.Client {
	return &http.Client{
		Transport: nil, // http.DefaultTransport
		Jar:       nil, // no cookies are kept between requests
		Timeout:   httpTimeout,
		// A redirect could carry credentials to another host, so none is followed.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// execute runs the command line with an interrupt or SIGTERM cancelling the run.
func execute(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(args) == 1 {
		switch args[0] {
		case posting.ServeReceiptPDFArg:
			return serveReceiptPDF(ctx)
		case posting.CheckReceiptPDFArg:
			if posting.CheckReceiptPDFSocket(ctx, posting.ReceiptPDFSocketPath) {
				return 0
			}

			return 1
		}
	}

	return run(ctx, args, os.Stdout, newHTTPClient())
}

func serveReceiptPDF(ctx context.Context) int {
	executable, err := os.Executable()
	if err != nil {
		return 1
	}

	err = posting.ServeReceiptPDFSocket(ctx, posting.ReceiptPDFSocketPath, executable)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "receipt PDF worker could not serve requests")

		return 1
	}

	return 0
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == posting.ReceiptPDFWorkerArg {
		if !limitReceiptPDFWorkerMemory() {
			os.Exit(1)
		}

		os.Exit(posting.RunReceiptPDFWorker(os.Stdin, os.Stdout))
	}

	os.Exit(execute(os.Args[1:]))
}
