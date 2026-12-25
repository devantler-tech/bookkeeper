package mail_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/bookkeeper/internal/mail"
	"github.com/emersion/go-msgauth/dkim"
)

const (
	fixtureSender = "billing@invoices.supplier.example"
	fixtureDomain = "supplier.example"
	headerFrom    = "From"
	fixturePDF    = "%PDF-1.7 fixture body"
)

func TestSupplierPDFsRequireSignedSenderAndMIME(t *testing.T) {
	t.Parallel()

	private := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))

	publicKey, ok := private.Public().(ed25519.PublicKey)
	if !ok {
		t.Fatal("fixture key must be Ed25519")
	}

	public := base64.StdEncoding.EncodeToString(publicKey)
	unsigned := fixtureMessage()
	signed := signedFixture(t, unsigned, fixtureDomain, private, nil)
	missingType := signedFixture(t, unsigned, fixtureDomain, private, []string{headerFrom})
	otherDomain := signedFixture(t, unsigned, "other.example", private, nil)

	for _, test := range []struct {
		name  string
		raw   []byte
		valid bool
	}{
		{name: "aligned parent domain", raw: signed, valid: true},
		{name: "unsigned message with a verification marker", raw: unsigned, valid: false},
		{name: "signature from a different domain", raw: otherDomain, valid: false},
		{name: "unsigned MIME type", raw: missingType, valid: false},
		{name: "duplicate MIME type", raw: append([]byte("Content-Type: text/plain\r\n"), signed...), valid: false},
		{name: "changed attachment bytes", raw: changedFixturePDF(signed), valid: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			lookup := func(_ context.Context, name string) ([]string, error) {
				if name != "test._domainkey."+fixtureDomain+"." {
					t.Errorf("unexpected DNS query %s", name)
				}

				return []string{"v=DKIM1; k=ed25519; p=" + public}, nil
			}

			digests, err := mail.SupplierPDFsForTest(
				t.Context(),
				test.raw,
				fixtureSender,
				1024,
				lookup,
			)
			if err != nil && (test.valid || !errors.Is(err, mail.ErrUnverifiedSupplier)) {
				t.Fatal(err)
			}

			digest := sha256.Sum256([]byte(fixturePDF))
			if digests[digest] != test.valid || (!test.valid && len(digests) != 0) {
				t.Fatalf(
					"got %d PDF hashes, expected fixture verified = %t",
					len(digests),
					test.valid,
				)
			}
		})
	}
}

func TestSupplierPDFsLeaveUnusualHeaderNamesForReview(t *testing.T) {
	t.Parallel()

	private := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	signed := signedFixture(t, fixtureMessage(), fixtureDomain, private, nil)

	for name, value := range map[string]string{
		headerFrom: fixtureSender, "Content-Type": "multipart/mixed; boundary=fixture",
	} {
		raw := bytes.Replace(signed, []byte(name+": "), []byte(name+" : "), 1)
		raw = append([]byte(name+": "+value+"\r\n"), raw...)
		lookup := func(context.Context, string) ([]string, error) {
			t.Errorf("a message with an unusual %s header reached signature checks", name)

			return nil, nil
		}

		digests, err := mail.SupplierPDFsForTest(t.Context(), raw, fixtureSender, 1024, lookup)
		if !errors.Is(err, mail.ErrUnverifiedSupplier) || len(digests) != 0 {
			t.Errorf("unusual %s header: %d PDF hashes, error %v", name, len(digests), err)
		}
	}
}

func TestSupplierPDFsDoNotProceedWhenTheSigningKeyCannotBeChecked(t *testing.T) {
	t.Parallel()

	private := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	signed := signedFixture(t, fixtureMessage(), fixtureDomain, private, nil)
	lookup := func(context.Context, string) ([]string, error) {
		return nil, &net.DNSError{
			UnwrapErr: nil, Err: "fixture DNS timeout", Name: "", Server: "",
			IsTimeout: true, IsTemporary: true, IsNotFound: false,
		}
	}

	digests, err := mail.SupplierPDFsForTest(t.Context(), signed, fixtureSender, 1024, lookup)
	if err == nil || errors.Is(err, mail.ErrUnverifiedSupplier) || len(digests) != 0 {
		t.Fatalf("unavailable signing key produced %d PDF hashes, error %v", len(digests), err)
	}
}

func TestSupplierPDFsLeaveExcessiveMailMetadataForReview(t *testing.T) {
	t.Parallel()

	private := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	raw := []byte(strings.Repeat("X-Fixture-Audit: archived\r\n", 128))
	raw = append(raw, fixtureMessage()...)
	signed := signedFixture(
		t, raw, fixtureDomain, private, []string{headerFrom, "MIME-Version", "Content-Type"},
	)
	lookups := 0
	lookup := func(context.Context, string) ([]string, error) {
		lookups++

		return nil, nil
	}

	digests, err := mail.SupplierPDFsForTest(t.Context(), signed, fixtureSender, 1024, lookup)
	if !errors.Is(err, mail.ErrUnverifiedSupplier) || len(digests) != 0 || lookups != 0 {
		t.Fatalf(
			"metadata before review: DNS lookups=%d, PDF count=%d, error=%v",
			lookups,
			len(digests),
			err,
		)
	}
}

func fixtureMessage() []byte {
	return []byte(strings.Join([]string{
		"From: " + fixtureSender,
		"X-Fixture-Verified-Supplier: supplier.example",
		"MIME-Version: 1.0",
		"Content-Type: multipart/mixed; boundary=fixture",
		"", "--fixture", "Content-Type: application/pdf", "Content-Transfer-Encoding: base64", "",
		base64.StdEncoding.EncodeToString([]byte(fixturePDF)), "--fixture--", "",
	}, "\r\n"))
}

func signedFixture(
	t *testing.T,
	data []byte,
	domain string,
	key ed25519.PrivateKey,
	headers []string,
) []byte {
	t.Helper()

	var result bytes.Buffer

	err := dkim.Sign(&result, bytes.NewReader(data), &dkim.SignOptions{
		Domain:                 domain,
		Selector:               "test",
		Identifier:             "",
		Signer:                 key,
		HeaderKeys:             headers,
		Hash:                   crypto.SHA256,
		HeaderCanonicalization: dkim.CanonicalizationRelaxed,
		BodyCanonicalization:   dkim.CanonicalizationRelaxed,
		Expiration:             time.Time{},
		QueryMethods:           nil,
	})
	if err != nil {
		t.Fatal(err)
	}

	return result.Bytes()
}

func changedFixturePDF(signed []byte) []byte {
	original := base64.StdEncoding.EncodeToString([]byte(fixturePDF))
	changed := base64.StdEncoding.EncodeToString([]byte("%PDF-1.7 changed body"))

	return bytes.Replace(signed, []byte(original), []byte(changed), 1)
}
