// Package mail reads mail over JMAP (RFC 8620 and RFC 8621). A Client can query and read mail,
// download attachments and set a keyword on a mail. It never moves, changes or deletes mail.
package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	capabilityCore = "urn:ietf:params:jmap:core"
	capabilityMail = "urn:ietf:params:jmap:mail"

	// maxSessionBytes caps the JMAP session document.
	maxSessionBytes = 1 << 20
	// maxAnswerBytes caps one JMAP method answer.
	maxAnswerBytes = 16 << 20
	// methodResponseParts is the length of a JMAP invocation: name, arguments and call ID.
	methodResponseParts = 3
	// fixedConditions counts a query's conditions besides its keywords: the mailbox and the time.
	fixedConditions = 2
	queryIDs        = "ids"
	jmapName        = "name"
	jmapProperties  = "properties"
	jmapBlobID      = "blobId"
)

var (
	errSessionInvalid = errors.New("the mail session is not valid JSON")
	errNoMailAccount  = errors.New("the mail session has no mail account")
	errReadOnly       = errors.New("the mail account is read-only, so mail cannot be filed")
	errSharedAccount  = errors.New("posting needs an explicitly shared, read-only mail account")
	errSharedFolder   = errors.New("posting needs exactly one shared receipt folder")
	errForeignSession = errors.New("the mail session points outside the configured server")
	errNotAllowed     = errors.New("is not allowed")
	errCreateDestroy  = errors.New("refusing to create or destroy mail")
	errEncodeCall     = errors.New("could not be encoded")
	errUnexpected     = errors.New("returned an unexpected answer")
	errMethodFailed   = errors.New("failed")
	errNotFlagged     = errors.New("the mail server did not flag the mail")
	errBadRequest     = errors.New("the mail request could not be built")
	errUnreachable    = errors.New("the mail server could not be reached")
	errStatus         = errors.New("the mail server answered")
	errUnreadable     = errors.New("the mail server's answer could not be read")
	errTooLarge       = errors.New("the mail server's answer is too large")
	errIncompleteMail = errors.New("posting requires the complete mail search window")
)

// Mailbox is a JMAP mailbox, which a mail program shows as a folder.
type Mailbox struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	ParentID *string `json:"parentId"`
	Role     *string `json:"role"`
}

// Part is one attachment of a mail.
type Part struct {
	BlobID string `json:"blobId"`
	Type   string `json:"type"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
}

// Email is a mail with the properties this program reads.
type Email struct {
	ID          string `json:"id"`
	Subject     string `json:"subject"`
	Attachments []Part `json:"attachments"`
}

// SupplierMessage includes the sender and delivery time used for voucher posting.
type SupplierMessage struct {
	Email

	From       []Address `json:"from"`
	BlobID     string    `json:"blobId"`
	ReceivedAt time.Time `json:"receivedAt"`
}

// Address is the machine-readable email address provided by JMAP.
type Address struct {
	Email string `json:"email"`
}

// Client talks to one JMAP server as one user.
type Client struct {
	base        string
	user        string
	password    string
	http        *http.Client
	shared      *string
	accountID   string
	apiURL      string
	downloadURL string
	// maxObjectsInGet is the most mails the server returns from one Email/get; 0 means unknown.
	maxObjectsInGet int
}

// New returns a Client for the JMAP server at base, for example https://mail.example.com.
// The HTTP client should refuse redirects, so the password cannot follow one.
func New(base, user, password string, httpClient *http.Client) *Client {
	return &Client{
		base:     strings.TrimRight(base, "/"),
		user:     user,
		password: password,
		http:     httpClient,
		shared:   nil,
		// Connect fills these in from the JMAP session.
		accountID:       "",
		apiURL:          "",
		downloadURL:     "",
		maxObjectsInGet: 0,
	}
}

// NewShared reads a receipt folder shared by another account. The share must be read-only.
func NewShared(base, user, password, account string, httpClient *http.Client) *Client {
	client := New(base, user, password, httpClient)
	client.shared = &account

	return client
}

type sessionAccount struct {
	IsReadOnly   bool                       `json:"isReadOnly"`
	IsPersonal   *bool                      `json:"isPersonal"`
	Capabilities map[string]json.RawMessage `json:"accountCapabilities"`
}

// Connect reads the JMAP session and selects the configured account.
func (c *Client) Connect(ctx context.Context) error {
	data, err := c.send(ctx, http.MethodGet, c.base+"/jmap/session", "", nil, maxSessionBytes)
	if err != nil {
		return err
	}

	var session struct {
		Capabilities    map[string]json.RawMessage `json:"capabilities"`
		APIURL          string                     `json:"apiUrl"`
		DownloadURL     string                     `json:"downloadUrl"`
		PrimaryAccounts map[string]string          `json:"primaryAccounts"`
		Accounts        map[string]sessionAccount  `json:"accounts"`
	}

	err = json.Unmarshal(data, &session)
	if err != nil {
		return errSessionInvalid
	}

	account, err := c.selectAccount(session.PrimaryAccounts[capabilityMail], session.Accounts)
	if err != nil {
		return err
	}

	if !sameOrigin(c.base, session.APIURL) || !sameOrigin(c.base, session.DownloadURL) {
		return errForeignSession
	}

	c.accountID, c.apiURL, c.downloadURL = account, session.APIURL, session.DownloadURL
	c.maxObjectsInGet = maxObjectsInGet(session.Capabilities[capabilityCore])

	return nil
}

// Mailboxes lists every mailbox of the account.
func (c *Client) Mailboxes(ctx context.Context) ([]Mailbox, error) {
	var out struct {
		List []Mailbox `json:"list"`
	}

	err := c.call(
		ctx,
		"Mailbox/get",
		map[string]any{queryIDs: nil, jmapProperties: []string{"id", jmapName, "parentId", "role"}},
		&out,
	)
	if err == nil && c.shared != nil && (len(out.List) != 1 || out.List[0].ID == "") {
		return nil, errSharedFolder
	}

	return out.List, err
}

// Query returns the IDs of the oldest mails in a mailbox that were received at or after since,
// have attachments and carry none of skipKeywords: at most limit of them, and never more than one
// Email/get can read. A zero since reads mail of any age.
func (c *Client) Query(
	ctx context.Context,
	mailboxID string,
	since time.Time,
	skipKeywords []string,
	limit int,
) ([]string, error) {
	out, err := queryMail(ctx, c, mailboxID, since, skipKeywords, limit, false)

	return out.IDs, err
}

type queryResult struct {
	IDs   []string `json:"ids"`
	Total *int     `json:"total"`
}

func queryMail(
	ctx context.Context,
	client *Client,
	mailboxID string,
	since time.Time,
	skipKeywords []string,
	limit int,
	calculateTotal bool,
) (queryResult, error) {
	var out queryResult

	if client.maxObjectsInGet > 0 {
		limit = min(limit, client.maxObjectsInGet)
	}

	// One condition holds one notKeyword, so an AND operator joins them (RFC 8620 section 5.5).
	conditions := make([]any, 0, fixedConditions+len(skipKeywords))

	conditions = append(conditions, map[string]any{"inMailbox": mailboxID, "hasAttachment": true})
	if !since.IsZero() {
		// after matches a receivedAt equal to or later than this UTCDate (RFC 8621 section 4.4.1).
		conditions = append(conditions, map[string]any{"after": since.UTC().Format(time.RFC3339)})
	}

	for _, keyword := range skipKeywords {
		conditions = append(conditions, map[string]any{"notKeyword": keyword})
	}

	args := map[string]any{
		"filter": map[string]any{"operator": "AND", "conditions": conditions},
		"sort":   []any{map[string]any{"property": "receivedAt", "isAscending": true}},
		"limit":  limit,
	}

	if calculateTotal {
		args["calculateTotal"] = true
	}

	err := client.call(ctx, "Email/query", args, &out)

	return out, err
}

// PostingCandidates reads every message with an attachment in the configured time window.
// The caller selects the receipt intake folder. Partial results
// cannot establish whether a second voucher conflicts with the first.
func (c *Client) PostingCandidates(
	ctx context.Context,
	mailboxID string,
	since time.Time,
	limit int,
) ([]SupplierMessage, error) {
	result, err := queryMail(ctx, c, mailboxID, since, nil, limit, true)
	if err != nil {
		return nil, err
	}

	if result.Total == nil || *result.Total != len(result.IDs) || len(result.IDs) > limit {
		return nil, errIncompleteMail
	}

	if len(result.IDs) == 0 {
		return nil, nil
	}

	var out struct {
		List []SupplierMessage `json:"list"`
	}

	err = c.call(ctx, "Email/get", map[string]any{
		queryIDs:         result.IDs,
		jmapProperties:   []string{"id", jmapBlobID, "from", "receivedAt", "attachments"},
		"bodyProperties": []string{jmapBlobID, "type", jmapName, "size"},
	}, &out)
	if err != nil {
		return nil, err
	}

	if !completeMessages(result.IDs, out.List) {
		return nil, errIncompleteMail
	}

	return out.List, nil
}

func completeMessages(ids []string, messages []SupplierMessage) bool {
	if len(ids) != len(messages) {
		return false
	}

	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || wanted[id] {
			return false
		}

		wanted[id] = true
	}

	for _, message := range messages {
		if !wanted[message.ID] || message.ReceivedAt.IsZero() {
			return false
		}

		delete(wanted, message.ID)
	}

	return len(wanted) == 0
}

// Flag sets a keyword on one mail. Nothing else about the mail changes.
func (c *Client) Flag(ctx context.Context, emailID, keyword string) error {
	var out struct {
		Updated map[string]any `json:"updated"`
	}

	err := c.call(
		ctx,
		"Email/set",
		map[string]any{
			"update": map[string]any{emailID: map[string]any{"keywords/" + keyword: true}},
		},
		&out,
	)
	if err != nil {
		return err
	}

	if _, ok := out.Updated[emailID]; !ok {
		return errNotFlagged
	}

	return nil
}

// Emails reads the subject and attachments of the given mails.
func (c *Client) Emails(ctx context.Context, ids []string) ([]Email, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	var out struct {
		List []Email `json:"list"`
	}

	err := c.call(ctx, "Email/get", map[string]any{
		queryIDs:         ids,
		jmapProperties:   []string{"id", "subject", "attachments"},
		"bodyProperties": []string{jmapBlobID, "type", jmapName, "size"},
	}, &out)

	return out.List, err
}

// Download returns an attachment's bytes, refusing one larger than limit.
func (c *Client) Download(ctx context.Context, part Part, limit int64) ([]byte, error) {
	target := strings.NewReplacer(
		"{accountId}", url.PathEscape(c.accountID),
		"{blobId}", url.PathEscape(part.BlobID),
		"{name}", url.PathEscape(part.Name),
		"{type}", url.QueryEscape(part.Type),
	).Replace(c.downloadURL)

	return c.send(ctx, http.MethodGet, target, "", nil, limit)
}

func (c *Client) selectAccount(primary string, accounts map[string]sessionAccount) (string, error) {
	if c.shared != nil {
		account := *c.shared
		entry := accounts[account]

		_, canReadMail := entry.Capabilities[capabilityMail]
		if account == primary || !entry.IsReadOnly || entry.IsPersonal == nil ||
			*entry.IsPersonal || !canReadMail {
			return "", errSharedAccount
		}

		return account, nil
	}

	entry, ok := accounts[primary]
	if primary == "" || !ok {
		return "", errNoMailAccount
	}

	if entry.IsReadOnly {
		return "", errReadOnly
	}

	return primary, nil
}

// call runs one JMAP method on the selected account and decodes its arguments into out.
func (c *Client) call(ctx context.Context, method string, args map[string]any, out any) error {
	if c.shared != nil && method == "Email/set" {
		return errReadOnly
	}

	err := checkCall(method, args)
	if err != nil {
		return err
	}

	args["accountId"] = c.accountID

	body, err := json.Marshal(map[string]any{
		"using":       []string{capabilityCore, capabilityMail},
		"methodCalls": []any{[]any{method, args, "c"}},
	})
	if err != nil {
		// The encoder's message can quote an argument, such as a mail ID, so it never reaches the log.
		return fmt.Errorf("JMAP %s %w", method, errEncodeCall)
	}

	data, err := c.send(ctx, http.MethodPost, c.apiURL, "application/json", body, maxAnswerBytes)
	if err != nil {
		return err
	}

	return decodeAnswer(method, data, out)
}

func (c *Client) send(
	ctx context.Context,
	method, target, contentType string,
	body []byte,
	limit int64,
) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		// The URL names the attachment file, so it never reaches the log.
		return nil, errBadRequest
	}

	req.SetBasicAuth(c.user, c.password)

	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, errUnreachable
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w %d", errStatus, resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, errUnreadable
	}

	if int64(len(data)) > limit {
		return nil, errTooLarge
	}

	return data, nil
}

// maxObjectsInGet reads the core capability's maxObjectsInGet, returning 0 when it is missing or
// not a positive whole number.
func maxObjectsInGet(core json.RawMessage) int {
	var capability struct {
		MaxObjectsInGet int `json:"maxObjectsInGet"`
	}

	err := json.Unmarshal(core, &capability)
	if err != nil || capability.MaxObjectsInGet < 1 {
		return 0
	}

	return capability.MaxObjectsInGet
}

// sameOrigin keeps the password on the configured server even if a session names another host.
func sameOrigin(base, target string) bool {
	baseURL, baseErr := url.Parse(base)
	targetURL, targetErr := url.Parse(
		strings.NewReplacer("{accountId}", "a", "{blobId}", "b", "{name}", "n", "{type}", "t").
			Replace(target),
	)

	return baseErr == nil && targetErr == nil &&
		targetURL.Scheme == baseURL.Scheme && targetURL.Host == baseURL.Host
}

// allowedMethod names the only JMAP methods a Client calls: reads, and Email/set for flags.
func allowedMethod(method string) bool {
	switch method {
	case "Mailbox/get", "Email/query", "Email/get", "Email/set":
		return true
	default:
		return false
	}
}

// checkCall refuses any method outside allowedMethod and any create or destroy argument.
func checkCall(method string, args map[string]any) error {
	if !allowedMethod(method) {
		return fmt.Errorf("JMAP method %s %w", method, errNotAllowed)
	}

	for _, key := range []string{"create", "destroy"} {
		if _, ok := args[key]; ok {
			return errCreateDestroy
		}
	}

	return nil
}

// decodeAnswer checks a JMAP answer holds exactly one response to method and decodes it into out.
func decodeAnswer(method string, data []byte, out any) error {
	var envelope struct {
		MethodResponses [][]json.RawMessage `json:"methodResponses"`
	}

	err := json.Unmarshal(data, &envelope)
	if err != nil || len(envelope.MethodResponses) != 1 ||
		len(envelope.MethodResponses[0]) != methodResponseParts {
		return fmt.Errorf("JMAP %s %w", method, errUnexpected)
	}

	var name string

	err = json.Unmarshal(envelope.MethodResponses[0][0], &name)
	if err != nil || name != method {
		return fmt.Errorf("JMAP %s %w", method, errMethodFailed)
	}

	err = json.Unmarshal(envelope.MethodResponses[0][1], out)
	if err != nil {
		// The decoder's message can quote a value from the answer, so it never reaches the log.
		return fmt.Errorf("JMAP %s %w", method, errUnexpected)
	}

	return nil
}
