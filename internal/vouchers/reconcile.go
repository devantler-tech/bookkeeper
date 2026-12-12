package vouchers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devantler-tech/bookkeeper/internal/mail"
	"github.com/devantler-tech/bookkeeper/internal/numina"
	"github.com/devantler-tech/bookkeeper/internal/posting"
)

const utcDay = 24 * time.Hour

var (
	errPostingSource = errors.New(
		"posting requires a named receipt folder, start date and unique supplier rules",
	)
	errVoucherChanged = errors.New("voucher changed after it was examined")
)

// PostingSource is the approved sender, document format and ledger policy for one supplier.
type PostingSource struct {
	Sender   string
	Template *posting.ReceiptTemplate
	Policy   posting.SupplierPolicy
}

// PostingMailbox reads mail from the supplier intake folder without changing the mailbox.
type PostingMailbox interface {
	Connect(ctx context.Context) error
	Mailboxes(ctx context.Context) ([]mail.Mailbox, error)
	PostingCandidates(
		ctx context.Context,
		mailboxID string,
		since time.Time,
		limit int,
	) ([]mail.SupplierMessage, error)
	VerifiedPDFs(
		ctx context.Context,
		message mail.SupplierMessage,
		sender string,
		maxPDF int64,
	) (map[[sha256.Size]byte]bool, error)
	Download(ctx context.Context, part mail.Part, limit int64) ([]byte, error)
}

// PostingSummary contains counts only. Unrecognized or conflicting files remain available for review.
type PostingSummary struct {
	Mails         int `json:"mailsExamined"`
	Pending       int `json:"vouchersPending"`
	Ambiguous     int `json:"vouchersAmbiguous"`
	Eligible      int `json:"vouchersEligible"`
	Attached      int `json:"vouchersAttachedAwaitingApproval"`
	Posted        int `json:"vouchersPosted"`
	AlreadyPosted int `json:"vouchersAlreadyPosted"`
}

type purchaseKey struct {
	evidence posting.Voucher
	policy   posting.SupplierPolicy
}

type purchase struct {
	purchaseKey

	part        mail.Part
	eligible    bool
	conflicting bool
}

// Reconcile re-reads the bounded voucher window on every run. This allows a previously uploaded
// file to be matched when the corresponding bank line or draft appears later. Numina's
// content-based upload deduplication retains one voucher across repeats.
func Reconcile(
	ctx context.Context,
	box PostingMailbox,
	inbox Inbox,
	ledger posting.Ledger,
	options Options,
	sources []PostingSource,
	allowPosting bool,
) (PostingSummary, error) {
	var summary PostingSummary

	if options.Folder == "" || options.Since.IsZero() || options.Limit <= 0 {
		return summary, errPostingSource
	}

	profiles, err := sourceBySender(sources)
	if err != nil {
		return summary, err
	}

	messages, err := readPostingMail(ctx, box, options)
	if err != nil {
		return summary, err
	}

	summary.Mails = len(messages)

	purchases, err := scanPurchases(ctx, box, messages, profiles, options.Since)
	if err != nil {
		return summary, err
	}

	return reconcilePurchases(ctx, box, inbox, ledger, purchases, summary, allowPosting)
}

func sourceBySender(sources []PostingSource) (map[string]PostingSource, error) {
	if len(sources) == 0 {
		return nil, errPostingSource
	}

	profiles := make(map[string]PostingSource, len(sources))
	for _, source := range sources {
		sender := strings.ToLower(source.Sender)
		if sender == "" || profiles[sender].Template != nil || source.Template == nil {
			return nil, errPostingSource
		}

		profiles[sender] = source
	}

	return profiles, nil
}

func readPostingMail(
	ctx context.Context,
	box PostingMailbox,
	options Options,
) ([]mail.SupplierMessage, error) {
	err := box.Connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("connect to the supplier mailbox: %w", err)
	}

	folders, err := box.Mailboxes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list folders for posting: %w", err)
	}

	folder, err := findFolder(folders, options.Folder)
	if err != nil {
		return nil, err
	}

	// Match on calendar dates, allowing for supplier dates ahead of UTC.
	firstDay := options.Since
	if !options.ScanSince.IsZero() && options.ScanSince.Before(firstDay) {
		firstDay = options.ScanSince
	}

	firstDay = firstDay.UTC().Truncate(utcDay)
	evidenceStart := firstDay.AddDate(0, 0, -1).Add(-posting.MaxPaymentDelay)

	messages, err := box.PostingCandidates(ctx, folder, evidenceStart, options.Limit)
	if err != nil {
		return nil, fmt.Errorf("read the complete voucher window: %w", err)
	}

	return messages, nil
}

func scanPurchases(
	ctx context.Context,
	box PostingMailbox,
	messages []mail.SupplierMessage,
	profiles map[string]PostingSource,
	since time.Time,
) (map[purchaseKey]purchase, error) {
	purchases := make(map[purchaseKey]purchase)

	for _, message := range messages {
		if len(message.From) != 1 {
			continue
		}

		profile, ok := profiles[strings.ToLower(message.From[0].Email)]
		if !ok {
			continue
		}

		digests, err := box.VerifiedPDFs(ctx, message, profile.Sender, MaxBytes)
		if errors.Is(err, mail.ErrUnverifiedSupplier) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("verify supplier message: %w", err)
		}

		if len(digests) == 0 {
			continue
		}

		err = examineAttachments(
			ctx,
			box,
			message,
			digests,
			profile,
			since,
			purchases,
		)
		if err != nil {
			return nil, err
		}
	}

	return purchases, nil
}

func examineAttachments(
	ctx context.Context,
	box PostingMailbox,
	message mail.SupplierMessage,
	digests map[[sha256.Size]byte]bool,
	profile PostingSource,
	since time.Time,
	purchases map[purchaseKey]purchase,
) error {
	eligibleDate := since.UTC().Format(time.DateOnly)
	eligibleMail := !message.ReceivedAt.Before(since)

	for _, part := range message.Attachments {
		contentType, accepted := voucherType(part)
		if !accepted || contentType != typePDF {
			continue
		}

		data, err := box.Download(ctx, part, MaxBytes)
		if err != nil {
			return fmt.Errorf("download voucher for matching: %w", err)
		}

		if !digests[sha256.Sum256(data)] {
			continue
		}

		evidence, ok := profile.Template.ReadPDF(ctx, data)
		if !ok {
			continue
		}

		eligible := eligibleMail && evidence.Date >= eligibleDate

		key := purchaseKey{
			evidence: evidence,
			policy:   profile.Policy,
		}
		if existing, found := purchases[key]; found {
			// A repeated copy can qualify for posting after an older copy supplied evidence.
			existing.eligible = existing.eligible || eligible
			purchases[key] = existing

			continue
		}

		current := purchase{
			purchaseKey: key,
			part:        part,
			eligible:    eligible,
			conflicting: false,
		}
		markConflicts(purchases, &current)
		purchases[key] = current
	}

	return nil
}

func markConflicts(purchases map[purchaseKey]purchase, current *purchase) {
	for key, existing := range purchases {
		sameDocument := existing.evidence.SHA256 == current.evidence.SHA256
		sameReference := existing.policy.BankAccountID == current.policy.BankAccountID &&
			existing.evidence.PaymentRef == current.evidence.PaymentRef &&
			existing.policy.Counterparty == current.policy.Counterparty
		sharedCardMatch := posting.CouldShareBankLine(
			existing.evidence,
			existing.policy,
			current.evidence,
			current.policy,
		)

		if !sameDocument && !sameReference && !sharedCardMatch {
			continue
		}

		existing.conflicting = true
		purchases[key] = existing
		current.conflicting = true
	}
}

func reconcilePurchases(
	ctx context.Context,
	box PostingMailbox,
	inbox Inbox,
	ledger posting.Ledger,
	purchases map[purchaseKey]purchase,
	summary PostingSummary,
	allowPosting bool,
) (PostingSummary, error) {
	var revisionErr error

	ambiguous := make(map[string]bool)

	for _, candidate := range purchases {
		if !candidate.eligible {
			continue
		}

		if candidate.conflicting {
			digest := candidate.evidence.SHA256
			if !ambiguous[digest] {
				summary.Ambiguous++
				ambiguous[digest] = true
			}

			continue
		}

		err := reconcilePurchase(ctx, box, inbox, ledger, candidate, allowPosting, &summary)
		if errors.Is(err, numina.ErrDraftRevisionUnavailable) {
			// Report the missing write precondition after processing the other vouchers.
			summary.Pending++
			revisionErr = err

			continue
		}

		if err != nil {
			return summary, err
		}
	}

	return summary, revisionErr
}

func reconcilePurchase(
	ctx context.Context,
	box PostingMailbox,
	inbox Inbox,
	ledger posting.Ledger,
	candidate purchase,
	allowPosting bool,
	summary *PostingSummary,
) error {
	data, err := box.Download(ctx, candidate.part, MaxBytes)
	if err != nil {
		return fmt.Errorf("read exact voucher for upload: %w", err)
	}

	hash := sha256.Sum256(data)
	if hex.EncodeToString(hash[:]) != candidate.evidence.SHA256 {
		return errVoucherChanged
	}

	uploaded, err := inbox.UploadToInbox(ctx, fileName(candidate.part.Name, typePDF), typePDF, data)
	if err != nil {
		return fmt.Errorf("identify voucher in Numina: %w", err)
	}

	candidate.evidence.AttachmentID = uploaded.AttachmentID

	if !allowPosting {
		return previewPurchase(ctx, ledger, candidate, summary)
	}

	outcome, err := posting.Advance(ctx, ledger, candidate.evidence, candidate.policy)
	if err != nil {
		return fmt.Errorf("advance ready voucher: %w", err)
	}

	switch outcome {
	case posting.Posted:
		summary.Posted++
	case posting.Attached:
		summary.Attached++
	case posting.AlreadyPosted:
		summary.AlreadyPosted++
	case posting.Deferred:
		summary.Pending++
	}

	return nil
}

func previewPurchase(
	ctx context.Context,
	ledger posting.Ledger,
	candidate purchase,
	summary *PostingSummary,
) error {
	current, err := ledger.Current(ctx, candidate.evidence, candidate.policy)
	if err != nil {
		return fmt.Errorf("preview voucher: %w", err)
	}

	if posting.ReadyToPost(current) {
		summary.Eligible++
	} else {
		summary.Pending++
	}

	return nil
}
