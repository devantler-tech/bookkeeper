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
)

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

// verifyCompany checks the key's company and that it holds exactly these scopes, in sorted order.
func (c *Client) verifyCompany(
	ctx context.Context,
	expectedID string,
	mismatch error,
	scopes ...string,
) error {
	got, err := c.send(ctx, get("/v1/me"))
	if err != nil {
		return err
	}

	if got.status != http.StatusOK {
		return fmt.Errorf("%w with HTTP status %d", errProfileRefused, got.status)
	}

	if !matchesProfile(got.body, expectedID, scopes) {
		return mismatch
	}

	return nil
}

func matchesProfile(data []byte, expectedID string, scopes []string) bool {
	var profile struct {
		Company struct {
			ID string `json:"id"`
		} `json:"company"`
		User     json.RawMessage `json:"user"`
		Scopes   []string        `json:"scopes"`
		AuthType string          `json:"auth_type"`
	}

	err := json.Unmarshal(data, &profile)

	return err == nil && expectedID != "" && strings.EqualFold(profile.Company.ID, expectedID) &&
		profile.AuthType == "api_key" && string(profile.User) == "null" &&
		slices.Equal(slices.Sorted(slices.Values(profile.Scopes)), scopes)
}
