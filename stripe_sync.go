package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	_ "time/tzdata" // the books' time zone, also in an image without zone files

	"github.com/devantler-tech/bookkeeper/internal/numina"
	"github.com/devantler-tech/bookkeeper/internal/stripe"
	"github.com/devantler-tech/bookkeeper/internal/stripesync"
)

const syncStripe = "sync-stripe"

var (
	errStripeKey = errors.New(
		"the Stripe key must be a restricted key for the chosen mode (rk_test_, or rk_live_ with --live)",
	)
	errStripeAccounts = errors.New(
		"--balance-account, --fee-account, --sales-account and --eu-sales-account must name " +
			"accounts, and the balance account must differ from the others",
	)
	errStripeSince = errors.New("--since is required, as the first day to book, such as 2027-01-01")
	errVATCodes    = errors.New("--sales-vat-code and --eu-sales-vat-code cannot be empty")
	errSalesRate   = errors.New("--sales-tax-rate must be the ID of a Stripe tax rate (txr_...)")
	errExtraInput  = errors.New("unexpected argument")
)

type stripeOptions struct {
	stripeURL, stripeKeyFile, numinaURL, numinaTokenFile, numinaCompanyID, since string
	sandbox                                                                      sandboxPin

	live bool
	sync stripesync.Options
}

func runStripeSync(
	ctx context.Context,
	args []string,
	output io.Writer,
	httpClient *http.Client,
	log *slog.Logger,
) int {
	opts, err := parseStripeFlags(args, output)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}

	if err != nil {
		return 1
	}

	err = opts.validate()
	if err != nil {
		log.Error("refused: " + err.Error())

		return 1
	}

	key, token, err := opts.readKeys()
	if err != nil {
		log.Error("refused: " + err.Error())

		return 1
	}

	books := numina.New(opts.numinaURL, token, httpClient)

	verify := books.VerifyJournalCompany
	if opts.sandbox != "" {
		verify = books.VerifySharedSandbox
	}

	err = verify(ctx, opts.numinaCompanyID)
	if err != nil {
		log.Error("run stopped before reading Stripe", "error", err.Error())

		return 1
	}

	payments := stripe.New(opts.stripeURL, key, opts.live, httpClient)

	sum, err := stripesync.Sync(ctx, payments, books, opts.sync, log)
	if err != nil {
		log.Error("run stopped", "error", err.Error(), "summary", sum)

		return 1
	}

	if sum.Review > 0 {
		log.Warn("book the movements under review yourself in Numina", "review", sum.Review)
	}

	log.Info("run finished", "summary", sum)

	if sum.Failed > 0 || sum.New > 0 {
		return 1
	}

	return 0
}

func parseStripeFlags(args []string, output io.Writer) (stripeOptions, error) {
	var opts stripeOptions

	accounts := &opts.sync.Accounts
	flags := flag.NewFlagSet(syncStripe, flag.ContinueOnError)
	flags.SetOutput(output)

	flags.StringVar(&opts.stripeURL, "stripe-url", stripe.DefaultBaseURL, "Stripe API base URL")
	flags.StringVar(
		&opts.stripeKeyFile,
		"stripe-key-file",
		"",
		"file holding a restricted Stripe key",
	)
	flags.BoolVar(&opts.live, "live", false, "read live payments instead of test payments")
	numinaFlags(flags, &opts.numinaURL, &opts.numinaTokenFile, &opts.numinaCompanyID)
	opts.sandbox.register(flags)
	flags.StringVar(&opts.since, "since", "", "first day to book, as YYYY-MM-DD in Danish time")
	flags.IntVar(&accounts.Balance, "balance-account", 0, "account for the money Stripe holds")
	flags.IntVar(&accounts.Fees, "fee-account", 0, "account for Stripe's fees")
	flags.IntVar(&accounts.Sales, "sales-account", 0, "account for sales with Danish VAT")
	flags.IntVar(
		&accounts.EUSales,
		"eu-sales-account",
		0,
		"account for EU sales with reverse charge",
	)
	flags.StringVar(&accounts.SalesVAT, "sales-vat-code", "U25", "VAT code for sales with 25% VAT")
	flags.StringVar(
		&accounts.SalesRate,
		"sales-tax-rate",
		"",
		"ID of the Stripe tax rate for 25% Danish VAT (txr_...)",
	)
	flags.StringVar(
		&accounts.EUSalesVAT,
		"eu-sales-vat-code",
		"UEUY",
		"VAT code for services sold with reverse charge in the EU",
	)
	flags.StringVar(
		&accounts.FeeVAT,
		"service-fee-vat-code",
		"",
		"VAT code for Stripe's own services; empty leaves those fees for review",
	)

	err := flags.Parse(args)
	if err == nil && flags.NArg() > 0 {
		err = errExtraInput
		_, _ = io.WriteString(output, "refused: "+err.Error()+"\n")
	}

	return opts, err
}

func (o *stripeOptions) validate() error {
	err := o.sandbox.validate(o.numinaCompanyID, o.live)
	if err != nil {
		return err
	}

	for _, address := range []string{o.stripeURL, o.numinaURL} {
		err = checkURL(address)
		if err != nil {
			return err
		}
	}

	if !numinaCompanyIDPattern.MatchString(o.numinaCompanyID) {
		return errNuminaCompanyID
	}

	err = checkAccounts(o.sync.Accounts)
	if err != nil {
		return err
	}

	zone, err := time.LoadLocation("Europe/Copenhagen")
	if err != nil {
		return errStripeSince
	}

	since, err := time.ParseInLocation(dayLayout, o.since, zone)
	if err != nil {
		return errStripeSince
	}

	o.sync.Zone, o.sync.Since, o.sync.Now = zone, since, time.Now()

	return nil
}

func (o *stripeOptions) acceptsKey(key string) bool {
	prefix := "rk_test_"
	if o.live {
		prefix = "rk_live_"
	}

	return len(key) > len(prefix) && strings.HasPrefix(key, prefix) &&
		!strings.ContainsAny(key, " \t")
}

// checkAccounts refuses settings that would book on the wrong account or without VAT.
func checkAccounts(books stripesync.Accounts) error {
	for _, account := range []int{books.Fees, books.Sales, books.EUSales} {
		if books.Balance <= 0 || account <= 0 || account == books.Balance {
			return errStripeAccounts
		}
	}

	if books.SalesVAT == "" || books.EUSalesVAT == "" {
		return errVATCodes
	}

	if !strings.HasPrefix(books.SalesRate, "txr_") {
		return errSalesRate
	}

	return nil
}

// readKeys reads both key files and refuses a Stripe key for the other mode.
func (o *stripeOptions) readKeys() (string, string, error) {
	key, err := readSecret(o.stripeKeyFile)
	if err != nil || !o.acceptsKey(key) {
		return "", "", errStripeKey
	}

	token, err := readSecret(o.numinaTokenFile)
	if err != nil || strings.ContainsAny(token, " \t") {
		return "", "", errUnusableToken
	}

	return key, token, nil
}
