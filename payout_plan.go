package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/devantler-tech/bookkeeper/internal/numina"
	"github.com/devantler-tech/bookkeeper/internal/stripefees"
)

const (
	payoutArrivalDays = 5
	noBankMatch       = -1
	ambiguousMatch    = -2
)

var (
	errPayoutFlags = errors.New(
		"provide separate Stripe and Numina credentials, the payout destination, bank and company IDs, and an arrival window",
	)
	payoutDestinationFormat = regexp.MustCompile(`^ba_[A-Za-z0-9_]{1,80}$`)
)

type payoutPlanOptions struct {
	keyFile, tokenFile string
	company, bank      string
	payouts            stripefees.PayoutFilter
}

type payoutPlanSummary struct {
	Matched   int `json:"matched"`
	Unmatched int `json:"unmatched"`
	Ambiguous int `json:"ambiguous"`
	Deferred  int `json:"deferred"`
}

func runPayoutPlan(
	ctx context.Context,
	args []string,
	output io.Writer,
	client *http.Client,
	log *slog.Logger,
) int {
	opts, err := payoutPlanFlags(args, output)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}

	if err != nil {
		log.Error("payout plan refused", "error", err.Error())

		return 1
	}

	key, err := readSecret(opts.keyFile)
	if err != nil || !matchesStripeMode(key, opts.payouts.Live) {
		log.Error("payout plan refused: use a restricted Stripe key for the selected mode")

		return 1
	}

	token, err := readSecret(opts.tokenFile)
	if err != nil {
		log.Error("payout plan refused: provide a Numina bank-read token")

		return 1
	}

	payouts, err := stripefees.ReadPayouts(ctx, client, key, opts.payouts)
	if err != nil {
		log.Error("payout plan stopped", "error", err.Error())

		return 1
	}

	var deposits []numina.BankDeposit

	if len(payouts.Eligible) != 0 {
		bank := numina.New(numina.DefaultBaseURL, token, client)
		// The last arrival may be on the day before the exclusive end.
		deposits, err = bank.ReadStripeDeposits(
			ctx,
			opts.company,
			opts.bank,
			opts.payouts.Since,
			opts.payouts.Until.AddDate(0, 0, payoutArrivalDays-1),
		)
		if err != nil {
			log.Error("payout plan stopped", "error", err.Error())

			return 1
		}
	}

	log.Info("payout plan finished", "summary", planPayoutMatches(payouts, deposits))

	return 0
}

func payoutPlanFlags(args []string, output io.Writer) (payoutPlanOptions, error) {
	var (
		opts         payoutPlanOptions
		since, until string
	)

	flags := flag.NewFlagSet("plan-stripe-payouts", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(
		&opts.keyFile,
		"stripe-key-file",
		"",
		"file holding a restricted Stripe payout-read key",
	)
	flags.StringVar(
		&opts.tokenFile,
		"numina-token-file",
		"",
		"file holding the Numina bank-read OAuth token",
	)
	flags.StringVar(
		&opts.payouts.Destination,
		"stripe-payout-destination",
		"",
		"Stripe bank account receiving these payouts",
	)
	flags.StringVar(&opts.company, "numina-company-id", "", "expected Numina company ID")
	flags.StringVar(
		&opts.bank,
		"numina-bank-account-id",
		"",
		"Numina bank account receiving these payouts",
	)
	flags.StringVar(&since, "since", "", "first Stripe arrival day, inclusive (YYYY-MM-DD UTC)")
	flags.StringVar(&until, "until", "", "last Stripe arrival day, exclusive (YYYY-MM-DD UTC)")
	flags.BoolVar(&opts.payouts.Live, "live", false, "read live payouts instead of sandbox payouts")

	err := flags.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return opts, flag.ErrHelp
	}

	if err != nil || flags.NArg() != 0 || opts.keyFile == "" || opts.tokenFile == "" ||
		!companyIDFormat.MatchString(opts.company) || !companyIDFormat.MatchString(opts.bank) ||
		!payoutDestinationFormat.MatchString(opts.payouts.Destination) {
		return opts, errPayoutFlags
	}

	opts.payouts.Since, opts.payouts.Until, err = stripeWindow(since, until, 0, time.Time{})
	if err != nil {
		return opts, errPayoutFlags
	}

	opts.payouts.OverlapDays = payoutArrivalDays

	return opts, nil
}

func planPayoutMatches(
	payouts stripefees.Payouts,
	deposits []numina.BankDeposit,
) payoutPlanSummary {
	byAmount := make(map[int64][]int)
	for i, line := range deposits {
		byAmount[line.Amount] = append(byAmount[line.Amount], i)
	}

	uses := make([]int, len(deposits))
	for _, payout := range payouts.OtherPaid {
		preferredBankLine(payout, byAmount[payout.Amount], deposits, uses)
	}

	selected := make([]int, 0, len(payouts.Eligible))
	for _, payout := range payouts.Eligible {
		index := preferredBankLine(payout, byAmount[payout.Amount], deposits, uses)
		selected = append(selected, index)
	}

	result := payoutPlanSummary{Matched: 0, Unmatched: 0, Ambiguous: 0, Deferred: payouts.Deferred}

	for _, index := range selected {
		switch {
		case index == noBankMatch:
			result.Unmatched++
		case index == ambiguousMatch || uses[index] > 1:
			result.Ambiguous++
		default:
			result.Matched++
		}
	}

	return result
}

func preferredBankLine(
	payout stripefees.Payout,
	candidates []int,
	deposits []numina.BankDeposit,
	uses []int,
) int {
	var count, sameDay int

	last, exact := noBankMatch, noBankMatch
	deadline := payout.Arrival.AddDate(0, 0, payoutArrivalDays)

	for _, index := range candidates {
		date := deposits[index].Date
		if date.Before(payout.Arrival) || date.After(deadline) {
			continue
		}

		uses[index]++
		count++
		last = index

		if date.Equal(payout.Arrival) {
			sameDay++
			exact = index
		}
	}

	switch {
	case count <= 1:
		return last
	case sameDay == 1:
		return exact
	default:
		return ambiguousMatch
	}
}
