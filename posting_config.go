package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	address "net/mail"
	"os"
	"strings"
	"time"

	"github.com/devantler-tech/bookkeeper/internal/numina"
	"github.com/devantler-tech/bookkeeper/internal/posting"
	"github.com/devantler-tech/bookkeeper/internal/vouchers"
)

const (
	maxPostingPolicyBytes = 64 << 10
	lookbackDays          = 35
	utcDay                = 24 * time.Hour
)

var (
	errPostingFlags  = errors.New("posting requires a posting policy and a separate ledger key")
	errPostingFile   = errors.New("posting policy file cannot be read or is invalid")
	errPostingPolicy = errors.New(
		"posting policy is missing a company, shared mail account, trusted folder, start date or supplier rule",
	)
	errPostingToken   = errors.New("posting requires a separate valid Numina ledger key")
	errPostingCompany = errors.New("posting policy does not match the configured Numina company")
)

type postingFlags struct {
	policyPath     string
	tokenPath      string
	apply          bool
	receiptSidecar bool
}

func (p *postingFlags) register(flags *flag.FlagSet) {
	flags.StringVar(
		&p.policyPath,
		"posting-policy-file",
		"",
		"reviewed supplier posting policy JSON",
	)
	flags.StringVar(
		&p.tokenPath,
		"numina-ledger-token-file",
		"",
		"file holding a separate Numina ledger key",
	)
	flags.BoolVar(
		&p.apply,
		"post-ready-vouchers",
		false,
		"attach and book vouchers that pass the posting policy",
	)
	flags.BoolVar(
		&p.receiptSidecar,
		"receipt-pdf-sidecar",
		false,
		"extract PDF text through the local receipt worker container",
	)
}

func (p *postingFlags) configured() bool {
	return p.policyPath != "" || p.tokenPath != "" || p.apply || p.receiptSidecar
}

func (p *postingFlags) validate() error {
	if !p.configured() {
		return nil
	}

	if p.policyPath == "" || p.tokenPath == "" {
		return errPostingFlags
	}

	return nil
}

type policyFile struct {
	CompanyID       string         `json:"companyId"`
	SourceAccountID string         `json:"sourceAccountId"`
	TrustedFolder   string         `json:"trustedFolder"`
	StartsOn        string         `json:"startsOn"`
	Suppliers       []supplierRule `json:"suppliers"`
}

type supplierRule struct {
	Sender         string                `json:"sender"`
	Counterparty   string                `json:"counterparty"`
	ContactID      string                `json:"contactId"`
	ExpenseAccount string                `json:"expenseAccount"`
	VATCode        *string               `json:"vatCode"`
	BankAccountID  string                `json:"bankAccountId"`
	MaxAmountMinor int64                 `json:"maxAmountMinor"`
	AllowCardMatch bool                  `json:"allowCardMatch"`
	Receipt        posting.ReceiptFields `json:"receipt"`
}

type postingRun struct {
	account string
	ledger  posting.NuminaLedger
	options vouchers.Options
	sources []vouchers.PostingSource
	apply   bool
}

func preparePosting(
	ctx context.Context,
	opts options,
	creds credentials,
	httpClient *http.Client,
	inbox *numina.Client,
) (postingRun, error) {
	var disabled postingRun

	if opts.posting.policyPath == "" {
		return disabled, nil
	}

	policy, err := readPostingPolicy(opts.posting.policyPath, opts.numinaCompanyID)
	if err != nil {
		return disabled, err
	}

	config, sources, err := policy.prepare(opts.limit, time.Now(), opts.since)
	if err != nil {
		return disabled, err
	}

	err = configureReceiptPDFWorkers(sources, opts.posting.receiptSidecar)
	if err != nil {
		return disabled, err
	}

	token, err := readSecret(opts.posting.tokenPath)
	if err != nil || token == creds.numinaToken || strings.ContainsAny(token, " \t") {
		return disabled, errPostingToken
	}

	err = inbox.VerifyUploadCompany(ctx, policy.CompanyID)
	if err != nil {
		return disabled, fmt.Errorf("verify voucher upload company: %w", err)
	}

	client, err := openLedger(ctx, opts, token, policy.CompanyID, httpClient)
	if err != nil {
		return disabled, err
	}

	return postingRun{
		account: policy.SourceAccountID,
		ledger:  posting.NuminaLedger{Ledger: client},
		options: config,
		sources: sources,
		apply:   opts.posting.apply,
	}, nil
}

// openLedger opens the ledger, and for a preview only with a key that cannot change anything in it.
func openLedger(
	ctx context.Context,
	opts options,
	token, companyID string,
	httpClient *http.Client,
) (*numina.Ledger, error) {
	if !opts.posting.apply {
		err := numina.New(opts.numinaURL, token, httpClient).VerifyPreviewCompany(ctx, companyID)
		if err != nil {
			return nil, fmt.Errorf("verify voucher preview ledger key: %w", err)
		}
	}

	ledger, err := numina.OpenLedger(ctx, opts.numinaURL, token, companyID, httpClient)
	if err != nil {
		return nil, fmt.Errorf("open the configured ledger: %w", err)
	}

	return ledger, nil
}

func configureReceiptPDFWorkers(sources []vouchers.PostingSource, useSidecar bool) error {
	if useSidecar {
		for _, source := range sources {
			source.Template.UsePDFSocket(posting.ReceiptPDFSocketPath)
		}

		return nil
	}

	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate the receipt PDF worker: %w", err)
	}

	for _, source := range sources {
		source.Template.UsePDFWorker(executable)
	}

	return nil
}

func (p *postingRun) reconcile(
	ctx context.Context,
	box vouchers.PostingMailbox,
	inbox vouchers.Inbox,
	log *slog.Logger,
) error {
	summary, err := vouchers.Reconcile(ctx, box, inbox, p.ledger, p.options, p.sources, p.apply)

	log.Info("voucher posting run", "applied", p.apply, "summary", summary)

	if err != nil {
		return fmt.Errorf("reconcile emailed vouchers: %w", err)
	}

	return nil
}

func readPostingPolicy(path, expectedCompany string) (policyFile, error) {
	var policy policyFile

	data, err := readBoundedFile(path, maxPostingPolicyBytes)
	if err != nil {
		return policy, errPostingFile
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()

	err = decoder.Decode(&policy)
	if err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return policy, errPostingFile
	}

	if expectedCompany != "" && !strings.EqualFold(expectedCompany, policy.CompanyID) {
		return policy, errPostingCompany
	}

	return policy, nil
}

func (p policyFile) prepare(
	limit int,
	now, since time.Time,
) (vouchers.Options, []vouchers.PostingSource, error) {
	var opts vouchers.Options

	start, err := time.Parse(dayLayout, p.StartsOn)
	if err != nil || p.CompanyID == "" || strings.TrimSpace(p.SourceAccountID) == "" ||
		len(p.Suppliers) == 0 ||
		strings.TrimSpace(p.TrustedFolder) == "" {
		return opts, nil, errPostingPolicy
	}

	// Match a complete recent window while allowing a bank transaction to arrive after the email.
	recent := now.UTC().Truncate(utcDay).AddDate(0, 0, -lookbackDays)
	if start.Before(recent) {
		start = recent
	}

	eligible := start
	if since.After(eligible) {
		eligible = since
	}

	opts = vouchers.Options{
		Folder: p.TrustedFolder, Since: eligible, ScanSince: start, Limit: limit,
		// Tomorrow's rolling cutoff makes this the final eligible UTC day for older vouchers.
		ReviewBefore: recent.AddDate(0, 0, 1),
	}
	sources := make([]vouchers.PostingSource, 0, len(p.Suppliers))

	for _, rule := range p.Suppliers {
		source, err := rule.source()
		if err != nil {
			return opts, nil, err
		}

		sources = append(sources, source)
	}

	return opts, sources, nil
}

func (rule supplierRule) source() (vouchers.PostingSource, error) {
	var source vouchers.PostingSource

	sender, err := address.ParseAddress(rule.Sender)
	if err != nil || sender.Address != rule.Sender || rule.ContactID == "" ||
		rule.Counterparty == "" {
		return source, errPostingPolicy
	}

	if rule.BankAccountID == "" || rule.ExpenseAccount == "" || rule.VATCode == nil ||
		rule.MaxAmountMinor <= 0 {
		return source, errPostingPolicy
	}

	template, err := posting.NewReceiptTemplate(rule.Receipt)
	if err != nil {
		return source, fmt.Errorf("compile the approved receipt format: %w", err)
	}

	source.Sender, source.Template = rule.Sender, template
	source.Policy = posting.SupplierPolicy{
		ContactID:      rule.ContactID,
		Counterparty:   rule.Counterparty,
		ExpenseAccount: rule.ExpenseAccount,
		ExpenseVAT:     *rule.VATCode,
		BankAccountID:  rule.BankAccountID,
		MaxAmountMinor: rule.MaxAmountMinor,
		AllowCardMatch: rule.AllowCardMatch,
	}

	return source, nil
}
