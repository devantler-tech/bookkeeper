package mail

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	stdmail "net/mail"
	"net/textproto"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-msgauth/dkim"
	"golang.org/x/net/publicsuffix"
)

const (
	maxWireMessage   = 32 << 20
	maxHeaderBytes   = 64 << 10
	maxHeaderFields  = 128
	maxDKIMChecks    = 8
	maxMIMEDepth     = 8
	maxMIMEParts     = 100
	dkimLookupPeriod = 10 * time.Second
	dkimSubdomain    = "._domainkey."
	contentType      = "Content-Type"
	transferEncoding = "Content-Transfer-Encoding"
)

var (
	// ErrUnverifiedSupplier leaves a message in the receipt folder for manual review.
	ErrUnverifiedSupplier = errors.New("the message has no verifiable supplier PDF")

	errSupplierDNS = errors.New("the supplier signature key could not be checked")
	dnsLabel       = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
)

type txtLookup func(context.Context, string) ([]string, error)

// VerifiedPDFs binds receipt bytes to an aligned DKIM signature on the original MIME message.
// The shared folder and any Authentication-Results or filing header do not authorize an upload.
func (c *Client) VerifiedPDFs(
	ctx context.Context,
	message SupplierMessage,
	sender string,
	maxPDF int64,
) (map[[sha256.Size]byte]bool, error) {
	if message.BlobID == "" {
		return nil, errIncompleteMail
	}

	raw, err := c.Download(ctx, Part{
		BlobID: message.BlobID, Type: "message/rfc822", Name: "message.eml", Size: 0,
	}, maxWireMessage)
	if errors.Is(err, errTooLarge) {
		return nil, ErrUnverifiedSupplier
	}

	if err != nil {
		return nil, err
	}

	return supplierPDFs(ctx, raw, sender, maxPDF, net.DefaultResolver.LookupTXT)
}

func supplierPDFs(
	ctx context.Context,
	raw []byte,
	sender string,
	maxPDF int64,
	lookup txtLookup,
) (map[[sha256.Size]byte]bool, error) {
	prefix := raw[:min(len(raw), maxHeaderBytes)]
	if !bytes.Contains(prefix, []byte("\r\n\r\n")) && !bytes.Contains(prefix, []byte("\n\n")) {
		return nil, ErrUnverifiedSupplier
	}

	message, err := stdmail.ReadMessage(bytes.NewReader(raw))
	if err != nil || maxPDF <= 0 {
		return nil, ErrUnverifiedSupplier
	}

	headers := textproto.MIMEHeader(message.Header)

	required := protectedHeaders(headers)
	if required == nil || !sameSender(message.Header, sender) {
		return nil, ErrUnverifiedSupplier
	}

	aligned, err := supplierAlignment(sender)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, dkimLookupPeriod)
	defer cancel()

	err = verifyDKIM(ctx, raw, required, aligned, lookup)
	if err != nil {
		return nil, err
	}

	digests := make(map[[sha256.Size]byte]bool)
	remaining := maxMIMEParts

	if !collectSignedPDFs(headers, message.Body, digests, maxPDF, maxMIMEDepth, &remaining) {
		return nil, ErrUnverifiedSupplier
	}

	return digests, nil
}

// Bound both the header inventory and each signature's signed-header list
// before the DKIM verifier searches for signed header fields.
func supplierHeaderFits(headers textproto.MIMEHeader) bool {
	fields := 0
	for _, values := range headers {
		fields += len(values)
	}

	if fields > maxHeaderFields {
		return false
	}

	for _, signature := range headers.Values("DKIM-Signature") {
		if strings.Count(signature, ":") >= maxHeaderFields {
			return false
		}
	}

	return true
}

// plainHeaderNames accepts only printable ASCII field names without spaces, as RFC 5322 defines
// them. Mail parsers read any other name differently, so such a message is left for review.
func plainHeaderNames(headers textproto.MIMEHeader) bool {
	for name := range headers {
		if name == "" || strings.ContainsFunc(name, outsideHeaderName) {
			return false
		}
	}

	return true
}

func outsideHeaderName(char rune) bool {
	return char <= ' ' || char > '~'
}

func supplierAlignment(sender string) (func(string) bool, error) {
	domain := strings.ToLower(sender[strings.LastIndexByte(sender, '@')+1:])

	organization, err := publicsuffix.EffectiveTLDPlusOne(domain)
	if err != nil {
		return nil, ErrUnverifiedSupplier
	}

	return func(signer string) bool {
		return signer == domain || signer == organization ||
			(strings.HasSuffix(domain, "."+signer) && strings.HasSuffix(signer, "."+organization))
	}, nil
}

func sameSender(header stdmail.Header, sender string) bool {
	from, err := header.AddressList("From")

	return err == nil && len(from) == 1 && strings.EqualFold(from[0].Address, sender)
}

func protectedHeaders(headers textproto.MIMEHeader) []string {
	required := []string{"From", contentType}
	if !supplierHeaderFits(headers) || !plainHeaderNames(headers) ||
		len(headers.Values(required[0])) != 1 ||
		len(headers.Values(contentType)) != 1 {
		return nil
	}

	for _, key := range []string{"MIME-Version", transferEncoding} {
		switch len(headers.Values(key)) {
		case 0:
		case 1:
			required = append(required, key)
		default:
			return nil
		}
	}

	return required
}

func verifyDKIM(
	ctx context.Context,
	raw []byte,
	required []string,
	aligned func(string) bool,
	lookup txtLookup,
) error {
	options := &dkim.VerifyOptions{
		MaxVerifications: maxDKIMChecks,
		LookupTXT: func(query string) ([]string, error) {
			return supplierTXT(ctx, query, aligned, lookup)
		},
	}

	results, err := dkim.VerifyWithOptions(bytes.NewReader(raw), options)
	if err != nil {
		return ErrUnverifiedSupplier
	}

	temporary := false

	for _, result := range results {
		if !aligned(strings.ToLower(result.Domain)) || !coversHeaders(result.HeaderKeys, required) {
			continue
		}

		if result.Err == nil {
			return nil
		}

		temporary = temporary || dkim.IsTempFail(result.Err)
	}

	if temporary || ctx.Err() != nil {
		return errSupplierDNS
	}

	return ErrUnverifiedSupplier
}

func supplierTXT(
	ctx context.Context,
	query string,
	aligned func(string) bool,
	lookup txtLookup,
) ([]string, error) {
	query = strings.TrimSuffix(strings.ToLower(query), ".")

	selector, signer, found := strings.Cut(query, dkimSubdomain)
	if !found || !aligned(signer) || len(query) > 253 || !validSelector(selector) {
		return nil, ErrUnverifiedSupplier
	}

	return lookup(ctx, query+".")
}

func validSelector(selector string) bool {
	for label := range strings.SplitSeq(selector, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}

	return true
}

func coversHeaders(signed, required []string) bool {
	for _, name := range required {
		if !slices.ContainsFunc(
			signed,
			func(key string) bool { return strings.EqualFold(key, name) },
		) {
			return false
		}
	}

	return true
}

func collectSignedPDFs(
	headers textproto.MIMEHeader,
	body io.Reader,
	digests map[[sha256.Size]byte]bool,
	maxPDF int64,
	depth int,
	remaining *int,
) bool {
	if depth <= 0 || *remaining <= 0 {
		return false
	}

	(*remaining)--

	if len(headers.Values(contentType)) > 1 || len(headers.Values(transferEncoding)) > 1 {
		return false
	}

	mediaType, params, err := mime.ParseMediaType(headers.Get(contentType))
	if err != nil && headers.Get(contentType) != "" {
		return false
	}

	if strings.HasPrefix(mediaType, "multipart/") {
		return collectMultipart(params["boundary"], body, digests, maxPDF, depth-1, remaining)
	}

	if pdfEncoding(mediaType, headers.Get(transferEncoding)) {
		addPDFDigest(body, maxPDF, digests)
	}

	return true
}

func addPDFDigest(body io.Reader, maxPDF int64, digests map[[sha256.Size]byte]bool) {
	// Base64 keeps decoded PDF bytes invariant under DKIM body whitespace normalization.
	hash := sha256.New()
	decoded := base64.NewDecoder(base64.StdEncoding.Strict(), body)

	length, err := io.Copy(hash, io.LimitReader(decoded, maxPDF+1))
	if err == nil && length > 0 && length <= maxPDF {
		var digest [sha256.Size]byte

		hash.Sum(digest[:0])
		digests[digest] = true
	}
}

func collectMultipart(
	boundary string,
	body io.Reader,
	digests map[[sha256.Size]byte]bool,
	maxPDF int64,
	depth int,
	remaining *int,
) bool {
	reader := multipart.NewReader(body, boundary)
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			return true
		}

		if err != nil || !collectSignedPDFs(part.Header, part, digests, maxPDF, depth, remaining) {
			return false
		}
	}
}

func pdfEncoding(mediaType, encoding string) bool {
	return (mediaType == "application/pdf" || mediaType == "application/octet-stream") &&
		strings.EqualFold(encoding, "base64")
}
