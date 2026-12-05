package mail

import (
	"context"
	"crypto/sha256"
)

// CapabilityMail exposes the JMAP mail capability to the external tests.
const CapabilityMail = capabilityMail

// SupplierPDFsForTest verifies raw mail with a synthetic DNS resolver.
func SupplierPDFsForTest(
	ctx context.Context,
	raw []byte,
	sender string,
	maxPDF int64,
	lookup func(context.Context, string) ([]string, error),
) (map[[sha256.Size]byte]bool, error) {
	return supplierPDFs(ctx, raw, sender, maxPDF, lookup)
}

// AccountID exposes the account Connect selected to the external tests.
func (c *Client) AccountID() string {
	return c.accountID
}

// Call exposes the guarded JMAP method call to the external tests.
func (c *Client) Call(ctx context.Context, method string, args map[string]any, out any) error {
	return c.call(ctx, method, args, out)
}
