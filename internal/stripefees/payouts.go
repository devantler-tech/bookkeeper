package stripefees

import (
	"context"
	"net/http"
	"regexp"
	"time"
)

const (
	payoutsURL = "https://api.stripe.com/v1/payouts"
	utcDay     = 24 * time.Hour
)

var validPayoutID = regexp.MustCompile(`^po_[A-Za-z0-9_]{1,80}$`)

// Payout is a paid DKK payout, with the amount in øre.
type Payout struct {
	Arrival time.Time
	Amount  int64
}

// Payouts contains eligible payouts and counts records that need manual review.
type Payouts struct {
	Eligible  []Payout
	OtherPaid []Payout // Excluded paid payouts can still compete for a bank line.
	Deferred  int
}

// PayoutFilter limits results to one destination and arrival window. Nearby
// payouts are used only to detect competing matches.
type PayoutFilter struct {
	Destination string
	Since       time.Time
	Until       time.Time
	OverlapDays int
	Live        bool
}

//nolint:tagliatelle // The field names are defined by Stripe's API.
type payout struct {
	ID          string  `json:"id"`
	Destination string  `json:"destination"`
	Amount      int64   `json:"amount"`
	Arrival     int64   `json:"arrival_date"`
	Currency    string  `json:"currency"`
	Status      string  `json:"status"`
	Automatic   *bool   `json:"automatic"`
	Live        *bool   `json:"livemode"`
	ReversedBy  *string `json:"reversed_by"`
	Original    *string `json:"original_payout"`
}

// ReadPayouts rejects mixed-mode and wrong-destination responses.
func ReadPayouts(
	ctx context.Context,
	client *http.Client,
	key string,
	filter PayoutFilter,
) (Payouts, error) {
	var result Payouts

	start := filter.Since.AddDate(0, 0, -filter.OverlapDays)
	end := filter.Until.AddDate(0, 0, filter.OverlapDays)
	startUnix, endUnix := start.Unix(), end.Unix()
	selectedStart, selectedEnd := filter.Since.Unix(), filter.Until.Unix()
	cursor := ""
	seen := make(map[string]bool)

	for range maxPages {
		query := windowQuery("arrival_date", start, end, cursor)
		query.Set("destination", filter.Destination)

		page, err := readPage[payout](ctx, client, key, payoutsURL, query)
		if err != nil {
			return Payouts{}, err
		}

		for _, row := range page.Data {
			if seen[row.ID] || !row.matchesQuery(filter, startUnix, endUnix) {
				return Payouts{}, errPage
			}

			seen[row.ID], cursor = true, row.ID
			result.record(row, row.Arrival >= selectedStart && row.Arrival < selectedEnd)
		}

		if !*page.HasMore {
			return result, nil
		}
	}

	return Payouts{}, errLimit
}

func (row payout) matchesQuery(filter PayoutFilter, start, end int64) bool {
	return validPayoutID.MatchString(row.ID) && row.Live != nil && *row.Live == filter.Live &&
		row.Destination == filter.Destination && row.Arrival >= start && row.Arrival < end
}

func (result *Payouts) record(row payout, selected bool) {
	if row.Status == "paid" && row.Currency == dkk && row.Amount > 0 && row.Original == nil {
		value := Payout{
			Arrival: time.Unix(row.Arrival, 0).UTC().Truncate(utcDay),
			Amount:  row.Amount,
		}
		if selected && row.Automatic != nil && *row.Automatic && row.ReversedBy == nil {
			result.Eligible = append(result.Eligible, value)

			return
		}

		result.OtherPaid = append(result.OtherPaid, value)
	}

	if selected {
		result.Deferred++
	}
}
