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

// The protected check needs neither job's other credentials. Keep its only
// destination fixed and never forward flag errors or a response to the log.
func runSandboxCheck(
	ctx context.Context,
	args []string,
	output io.Writer,
	client *http.Client,
	log *slog.Logger,
) int {
	var (
		companyID, tokenFile string
		pin                  sandboxPin
	)

	flags := flag.NewFlagSet(verifySandbox, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Func(numinaCompanyFlag, "expected test company UUID", setOnce(&companyID))
	flags.Func("numina-token-file", "file holding the test key", setOnce(&tokenFile))
	pin.register(flags)

	err := flags.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		// Print the declared options while keeping flag errors private.
		flags.SetOutput(output)
		flags.Usage()

		return 0
	}

	if err != nil || flags.NArg() != 0 || pin == "" || tokenFile == "" ||
		pin.validate(companyID, false) != nil {
		log.Error("refused sandbox check settings")

		return 1
	}

	token, err := readSecret(tokenFile)
	if err != nil || strings.ContainsAny(token, " \t") || strings.EqualFold(token, companyID) {
		log.Error("refused sandbox key file")

		return 1
	}

	books := numina.New(numina.DefaultBaseURL, token, client)
	if books.VerifySharedSandbox(ctx, companyID) != nil {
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
