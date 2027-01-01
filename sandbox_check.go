package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/devantler-tech/bookkeeper/internal/numina"
)

const verifySandbox = "verify-sandbox"

type sandboxCheckOptions struct {
	companyID string
	tokenFile string
}

func parseSandboxCheckFlags(args []string, output io.Writer) (sandboxCheckOptions, error) {
	var opts sandboxCheckOptions

	var pin sandboxPin

	flags := flag.NewFlagSet(verifySandbox, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Func(numinaCompanyFlag, "expected test company UUID", setOnce(&opts.companyID))
	flags.Func("numina-token-file", "file holding the test key", setOnce(&opts.tokenFile))
	pin.register(flags)

	err := flags.Parse(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			// Print the declared options while keeping flag errors private.
			flags.SetOutput(output)
			flags.Usage()

			return opts, flag.ErrHelp
		}

		return opts, errSandbox
	}

	if flags.NArg() != 0 || pin == "" || opts.tokenFile == "" ||
		pin.validate(opts.companyID, false) != nil {
		return opts, errSandbox
	}

	return opts, nil
}

// The protected check needs neither job's other credentials. Keep its only
// destination fixed and never forward flag errors or a response to the log.
func runSandboxCheck(
	ctx context.Context,
	args []string,
	output io.Writer,
	client *http.Client,
	log *slog.Logger,
) int {
	opts, err := parseSandboxCheckFlags(args, output)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			log.Error("refused sandbox check settings")
		}

		return flagParseExit(err)
	}

	token, err := readSecret(opts.tokenFile)
	if err != nil || strings.ContainsAny(token, " \t") || strings.EqualFold(token, opts.companyID) {
		log.Error("refused sandbox key file")

		return 1
	}

	books := numina.New(numina.DefaultBaseURL, token, client)
	if books.VerifySharedSandbox(ctx, opts.companyID) != nil {
		log.Error("sandbox profile unverified")

		return 1
	}

	log.Info("sandbox profile verified")

	return 0
}

func setOnce(target *string) func(string) error {
	return func(value string) error {
		if *target != "" || value == "" {
			return errSandbox
		}

		*target = value

		return nil
	}
}
