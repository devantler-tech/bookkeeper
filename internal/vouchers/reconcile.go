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
	// ErrWindowReview reports unresolved vouchers on their final eligible day.
	ErrWindowReview = errors.New("voucher review required before the rolling window advances")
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

// PostingSummary contains counts only. Unread or conflicting files remain available for review.
type PostingSummary struct {
	Mails           int `json:"mailsExamined"`
	Unread          int `json:"mailsWithUnreadReceipts"`
	Pending         int `json:"vouchersPending"`
	Ambiguous       int `json:"vouchersAmbiguous"`
	Eligible        int `json:"vouchersEligible"`
	Attached        int `json:"vouchersAttachedAwaitingApproval"`
	Posted          int `json:"vouchersPosted"`
	AlreadyPosted   int `json:"vouchersAlreadyPosted"`
	PendingReview   int `json:"vouchersAwaitingReconciliationNearWindowEnd"`
	AmbiguousReview int `json:"vouchersAmbiguousNearWindowEnd"`
	UnreadReview    int `json:"mailsWithUnreadReceiptsNearWindowEnd"`
}

type purchaseKey struct {
	evidence posting.Voucher
	policy   posting.SupplierPolicy
}

type purchase struct {
	purchaseKey

	part               mail.Part
	eligibleReceivedAt time.Time // the latest eligible copy keeps a repeated voucher in the window
	conflicting        bool
}

func (candidate purchase) nearWindowEnd(cutoff time.Time) bool {
	return !cutoff.IsZero() && (candidate.eligibleReceivedAt.Before(cutoff) ||
		candidate.evidence.Date < cutoff.UTC().Format(time.DateOnly))
}

// unreadReceipt is a mail with a PDF whose purchase facts are unknown.
type unreadReceipt struct {
	received time.Time
	policy   posting.SupplierPolicy
}

// purchaseScan collects the purchases in the bounded voucher window.
type purchaseScan struct {
	since     time.Time
	purchases map[purchaseKey]purchase
	unread    []unreadReceipt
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

	scan := purchaseScan{
		since:     options.Since,
		purchases: make(map[purchaseKey]purchase),
		unread:    nil,
	}

	err = scan.readMessages(ctx, box, messages, profiles)
	if err != nil {
		return summary, err
	}

	scan.holdUnread(&summary, options.ReviewBefore)

	summary, err = reconcilePurchases(
		ctx, box, inbox, ledger, scan.purchases, options.ReviewBefore, summary, allowPosting,
	)
	if summary.PendingReview > 0 || summary.AmbiguousReview > 0 || summary.UnreadReview > 0 {
		return summary, errors.Join(err, ErrWindowReview)
	}

	return summary, err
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

func (scan *purchaseScan) readMessages(
	ctx context.Context,
	box PostingMailbox,
	messages []mail.SupplierMessage,
	profiles map[string]PostingSource,
) error {
	for _, message := range messages {
		if len(message.From) != 1 {
			continue
		}

		profile, ok := profiles[strings.ToLower(message.From[0].Email)]
		if !ok {
			continue
		}

		digests, err := box.VerifiedPDFs(ctx, message, profile.Sender, MaxBytes)
		if err != nil && !errors.Is(err, mail.ErrUnverifiedSupplier) {
			return fmt.Errorf("verify supplier message: %w", err)
		}

		err = scan.examineAttachments(ctx, box, message, digests, profile)
		if err != nil {
			return err
		}
	}

	return nil
}

func (scan *purchaseScan) examineAttachments(
	ctx context.Context,
	box PostingMailbox,
	message mail.SupplierMessage,
	digests map[[sha256.Size]byte]bool,
	profile PostingSource,
) error {
	var found receiptsFound

	for _, part := range message.Attachments {
		contentType, accepted := voucherType(part)
		if !accepted || contentType != typePDF {
			continue
		}

		evidence, err := readReceipt(ctx, box, part, digests, profile.Template)

		switch {
		case err == nil:
			found.recognized = true

			scan.add(message, part, evidence, profile.Policy)
		case errors.Is(err, posting.ErrReceiptUnreadable):
			found.unreadable = true

			if evidence.PaymentRef != "" {
				// A credit note with a verified purchase reference can still hold its receipt.
				scan.add(message, part, evidence, profile.Policy)
			}
		case errors.Is(err, posting.ErrReceiptLayout):
			found.otherLayout = true
		default:
			return err
		}
	}

	if found.missedPurchase() {
		scan.unread = append(
			scan.unread,
			unreadReceipt{received: message.ReceivedAt, policy: profile.Policy},
		)
	}

	return nil
}

// receiptsFound describes the PDFs of one mail.
type receiptsFound struct {
	recognized, unreadable, otherLayout bool
}

// missedPurchase reports whether the mail may hold a purchase that was not read. Suppliers often
// send the invoice next to the receipt, so a PDF in another layout only counts when the mail holds
// no receipt.
func (found receiptsFound) missedPurchase() bool {
	return found.unreadable || (found.otherLayout && !found.recognized)
}

// readReceipt reads a PDF only when its exact bytes belong to the signed message. An unsigned PDF
// is never matched, but it may still be a real receipt, so it counts as unread.
func readReceipt(
	ctx context.Context,
	box PostingMailbox,
	part mail.Part,
	digests map[[sha256.Size]byte]bool,
	template *posting.ReceiptTemplate,
) (posting.Voucher, error) {
	var unread posting.Voucher

	if len(digests) == 0 {
		return unread, posting.ErrReceiptUnreadable
	}

	data, err := box.Download(ctx, part, MaxBytes)
	if err != nil {
		return unread, fmt.Errorf("download voucher for matching: %w", err)
	}

	if !digests[sha256.Sum256(data)] {
		return unread, posting.ErrReceiptUnreadable
	}

	evidence, err := template.ReadPDF(ctx, data)
	if err != nil {
		return evidence, fmt.Errorf("read supplier receipt: %w", err)
	}

	return evidence, nil
}

func (scan *purchaseScan) add(
	message mail.SupplierMessage,
	part mail.Part,
	evidence posting.Voucher,
	policy posting.SupplierPolicy,
) {
	var received time.Time

	if !message.ReceivedAt.Before(scan.since) &&
		evidence.Date >= scan.since.UTC().Format(time.DateOnly) {
		received = message.ReceivedAt
	}

	key := purchaseKey{evidence: evidence, policy: policy}
	if existing, found := scan.purchases[key]; found {
		if received.After(existing.eligibleReceivedAt) {
			existing.eligibleReceivedAt = received
			scan.purchases[key] = existing
		}

		return
	}

	current := purchase{
		purchaseKey:        key,
		part:               part,
		eligibleReceivedAt: received,
		conflicting:        evidence.Held,
	}
	markConflicts(scan.purchases, &current)
	scan.purchases[key] = current
}

// holdUnread keeps a voucher for review when an unread receipt could belong to the same card
// payment and counts unread mail that arrived since the start date.
func (scan *purchaseScan) holdUnread(summary *PostingSummary, reviewBefore time.Time) {
	for _, receipt := range scan.unread {
		if !receipt.received.Before(scan.since) {
			summary.Unread++
			if !reviewBefore.IsZero() && receipt.received.Before(reviewBefore) {
				summary.UnreadReview++
			}
		}

		for key, known := range scan.purchases {
			if posting.CouldHideBankLine(
				receipt.received, receipt.policy, known.evidence, known.policy,
			) {
				known.conflicting = true
				scan.purchases[key] = known
			}
		}
	}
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
	reviewBefore time.Time,
	summary PostingSummary,
	allowPosting bool,
) (PostingSummary, error) {
	var revisionErr error

	ambiguous := make(map[string]bool)

	for _, candidate := range purchases {
		if candidate.eligibleReceivedAt.IsZero() {
			continue
		}

		review := candidate.nearWindowEnd(reviewBefore)
		if candidate.conflicting {
			summary.countAmbiguous(ambiguous, candidate.evidence.SHA256, review)

			continue
		}

		unresolved, err := reconcilePurchase(
			ctx,
			box,
			inbox,
			ledger,
			candidate,
			allowPosting,
			&summary,
		)
		if errors.Is(err, numina.ErrDraftRevisionUnavailable) {
			// Report the missing write precondition after processing the other vouchers.
			summary.Pending++
			revisionErr = err
			unresolved = true
		} else if err != nil {
			return summary, err
		}

		if review && unresolved {
			summary.PendingReview++
		}
	}

	return summary, revisionErr
}

func (summary *PostingSummary) countAmbiguous(seen map[string]bool, digest string, review bool) {
	reviewCounted, counted := seen[digest]
	if !counted {
		summary.Ambiguous++
	}

	if review && !reviewCounted {
		summary.AmbiguousReview++
	}

	seen[digest] = reviewCounted || review
}

// reconcilePurchase reports whether the voucher still awaits reconciliation.
func reconcilePurchase(
	ctx context.Context,
	box PostingMailbox,
	inbox Inbox,
	ledger posting.Ledger,
	candidate purchase,
	allowPosting bool,
	summary *PostingSummary,
) (bool, error) {
	data, err := box.Download(ctx, candidate.part, MaxBytes)
	if err != nil {
		return false, fmt.Errorf("read exact voucher for upload: %w", err)
	}

	hash := sha256.Sum256(data)
	if hex.EncodeToString(hash[:]) != candidate.evidence.SHA256 {
		return false, errVoucherChanged
	}

	uploaded, err := inbox.UploadToInbox(ctx, fileName(candidate.part.Name, typePDF), typePDF, data)
	if err != nil {
		return false, fmt.Errorf("identify voucher in Numina: %w", err)
	}

	candidate.evidence.AttachmentID = uploaded.AttachmentID

	if !allowPosting {
		return previewPurchase(ctx, ledger, candidate, summary)
	}

	outcome, err := posting.Advance(ctx, ledger, candidate.evidence, candidate.policy)
	if err != nil {
		return false, fmt.Errorf("advance ready voucher: %w", err)
	}

	switch outcome {
	case posting.Posted:
		summary.Posted++
	case posting.Attached:
		summary.Attached++

		return true, nil
	case posting.AlreadyPosted:
		summary.AlreadyPosted++
	case posting.Deferred:
		summary.Pending++

		return true, nil
	}

	return false, nil
}

func previewPurchase(
	ctx context.Context,
	ledger posting.Ledger,
	candidate purchase,
	summary *PostingSummary,
) (bool, error) {
	current, err := ledger.Current(ctx, candidate.evidence, candidate.policy)
	if err != nil {
		return false, fmt.Errorf("preview voucher: %w", err)
	}

	switch {
	case posting.BookingConfirmed(current):
		summary.AlreadyPosted++
	case posting.ReadyToPost(current):
		summary.Eligible++
	default:
		summary.Pending++

		return true, nil
	}

	return false, nil
}
