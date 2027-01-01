package numina

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

var (
	errProfileRefused  = errors.New("numina refused the credential check")
	errProfileMismatch = errors.New("the Numina company or upload permission did not match")
	errSandboxMismatch = errors.New("the shared sandbox company or permissions did not match")
	errPreviewKey      = errors.New(
		"the Numina company or the read-only preview permissions did not match",
	)
)

// VerifyUploadProfile checks the receipt-only profile for collectors without a company pin.
func (c *Client) VerifyUploadProfile(ctx context.Context) error {
	_, err := c.companyForScopes(ctx, errProfileMismatch, "documents:write")

	return err
}

// VerifyUploadCompany uses the same API key as subsequent uploads to verify its company and scope.
func (c *Client) VerifyUploadCompany(ctx context.Context, expectedID string) error {
	return c.verifyCompany(ctx, expectedID, errProfileMismatch, "documents:write")
}

// VerifySharedSandbox checks the exact combined profile after the caller
// has matched the expected ID to an independently provisioned test company.
func (c *Client) VerifySharedSandbox(ctx context.Context, expectedID string) error {
	return c.verifyCompany(
		ctx,
		expectedID,
		errSandboxMismatch,
		"bank:read",
		"contacts:read",
		"documents:read",
		"documents:write",
		"journal:read",
		"journal:write",
	)
}

// VerifyPreviewCompany checks the separate ledger key of a run that only previews. The key belongs to
// the company, reads everything the posting rules compare and cannot write or book anything.
func (c *Client) VerifyPreviewCompany(ctx context.Context, expectedID string) error {
	companyID, held, err := c.companyProfile(ctx, errPreviewKey)
	if err != nil {
		return err
	}

	for _, scope := range held {
		if !strings.HasSuffix(scope, ":read") {
			return errPreviewKey
		}
	}

	for _, needed := range []string{"bank:read", "documents:read", "journal:read", "setup:read"} {
		if !slices.Contains(held, needed) {
			return errPreviewKey
		}
	}

	if expectedID == "" || !strings.EqualFold(companyID, expectedID) {
		return errPreviewKey
	}

	return nil
}

// verifyCompany checks the key's company and that it holds exactly these scopes, in sorted order.
func (c *Client) verifyCompany(
	ctx context.Context,
	expectedID string,
	mismatch error,
	scopes ...string,
) error {
	id, err := c.companyForScopes(ctx, mismatch, scopes...)
	if err != nil {
		return err
	}

	if expectedID == "" || !strings.EqualFold(id, expectedID) {
		return mismatch
	}

	return nil
}

func (c *Client) companyForScopes(
	ctx context.Context,
	mismatch error,
	scopes ...string,
) (string, error) {
	companyID, held, err := c.companyProfile(ctx, mismatch)
	if err != nil {
		return "", err
	}

	if !slices.Equal(slices.Sorted(slices.Values(held)), scopes) {
		return "", mismatch
	}

	return companyID, nil
}

// companyProfile returns the company and permissions of an API key, and refuses any other login.
func (c *Client) companyProfile(
	ctx context.Context,
	mismatch error,
) (string, []string, error) {
	got, err := c.send(ctx, get("/v1/me"))
	if err != nil {
		return "", nil, err
	}

	if got.status != http.StatusOK {
		return "", nil, fmt.Errorf("%w with HTTP status %d", errProfileRefused, got.status)
	}

	var profile struct {
		Company struct {
			ID string `json:"id"`
		} `json:"company"`
		User     json.RawMessage `json:"user"`
		Scopes   []string        `json:"scopes"`
		AuthType string          `json:"auth_type"`
	}

	err = json.Unmarshal(got.body, &profile)
	if err != nil || strings.TrimSpace(profile.Company.ID) == "" ||
		profile.AuthType != "api_key" || string(profile.User) != "null" {
		return "", nil, mismatch
	}

	return profile.Company.ID, profile.Scopes, nil
}
