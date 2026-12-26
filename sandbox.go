package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/devantler-tech/bookkeeper/internal/numina"
)

var errSandbox = errors.New(
	"shared sandbox requires a matching test company, no posting and no live payments",
)

// sandboxPin is the path to the UUID mounted by the test deployment. Numina's
// identity response identifies a company but does not classify it as a sandbox.
type sandboxPin string

func (pin *sandboxPin) register(flags *flag.FlagSet) {
	flags.Func(
		"shared-sandbox-company-file",
		"file holding the approved test company UUID for a shared sandbox key",
		func(path string) error {
			if path == "" || *pin != "" {
				return errSandbox
			}

			*pin = sandboxPin(path)

			return nil
		},
	)
}

func (pin *sandboxPin) validate(companyID string, forbidden bool) error {
	if *pin == "" {
		return nil
	}

	if forbidden || !numinaCompanyIDPattern.MatchString(companyID) {
		return errSandbox
	}

	allowed, err := readSecret(string(*pin))
	if err != nil || !strings.EqualFold(allowed, companyID) {
		return errSandbox
	}

	return nil
}

func (o *options) verifyInbox(ctx context.Context, inbox *numina.Client) error {
	var err error

	switch {
	case o.sandbox != "":
		err = inbox.VerifySharedSandbox(ctx, o.numinaCompanyID)
	case o.numinaCompanyID != "":
		err = inbox.VerifyUploadCompany(ctx, o.numinaCompanyID)
	default:
		err = inbox.VerifyUploadProfile(ctx)
	}

	if err != nil {
		return fmt.Errorf("check receipt profile: %w", err)
	}

	return nil
}
