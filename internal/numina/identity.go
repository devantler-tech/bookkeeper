package numina

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

var (
	errProfileRequest  = errors.New("the Numina credential check could not be built")
	errProfileRefused  = errors.New("numina refused the credential check")
	errProfileMismatch = errors.New("the Numina company or upload permission did not match")
)

// VerifyUploadCompany uses the same API key as subsequent uploads to verify its company and scope.
func (c *Client) VerifyUploadCompany(ctx context.Context, expectedID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/me", nil)
	if err != nil {
		return errProfileRequest
	}

	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return errUnreachable
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w with HTTP status %d", errProfileRefused, resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes+1))
	if err != nil || len(data) > maxAnswerBytes {
		return errUnreadable
	}

	if !matchesUploadProfile(data, expectedID) {
		return errProfileMismatch
	}

	return nil
}

func matchesUploadProfile(data []byte, expectedID string) bool {
	var profile struct {
		Company struct {
			ID string `json:"id"`
		} `json:"company"`
		User     json.RawMessage `json:"user"`
		Scopes   []string        `json:"scopes"`
		AuthType string          `json:"auth_type"` //nolint:tagliatelle // Numina uses auth_type.
	}

	err := json.Unmarshal(data, &profile)

	return err == nil && expectedID != "" && strings.EqualFold(profile.Company.ID, expectedID) &&
		profile.AuthType == "api_key" && string(profile.User) == "null" &&
		slices.Equal(profile.Scopes, []string{"documents:write"})
}
