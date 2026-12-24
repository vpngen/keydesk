package keydesk

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vpngen/keydesk/keydesk/storage"
	jwtsvc "github.com/vpngen/keydesk/pkg/jwt"
)

// ProInvoicesPath - GET: a preliminary estimate of the brigade's next PRO
// invoice, computed on the node from what it knows (subscription period,
// the partner's key list, the price knobs). The real invoice and its payment
// live in the ministry and the bot; the answer says so with "preliminary".
const ProInvoicesPath = "/pro/invoices"

// Price knobs (env, cents). The defaults are the decided prices of
// PRO_STATE_TRIAL.md decision 24 and the PRO guide (Nataliia, confirmed by
// Yusup 2026-12-22): a key beyond the included three costs 2 EUR a month
// when Basic and 4 EUR when Unlim.
const (
	ProPriceEnvSubscription = "PRO_SUBSCRIPTION_CENTS"
	ProPriceEnvFirstMonth   = "PRO_FIRST_MONTH_CENTS"
	ProPriceEnvExtraBasic   = "PRO_EXTRA_BASIC_CENTS"
	ProPriceEnvExtraUnlim   = "PRO_EXTRA_UNLIM_CENTS"
	ProPriceEnvIncludedKeys = "PRO_INCLUDED_KEYS"
	ProPriceEnvCurrency     = "PRO_CURRENCY"

	proTrialFallbackDays = 14 // trial without pro_until: assume the standard length
	proKeyLifeMonths     = 1  // a partner key lives one month from issue (Debit products)
)

// ProPrices - what one month of PRO costs, in cents of Currency.
type ProPrices struct {
	SubscriptionCents int64  `json:"subscription_cents"` // every month after the first
	FirstMonthCents   int64  `json:"first_month_cents"`  // the first paid month (discount)
	ExtraBasicCents   int64  `json:"extra_basic_cents"`  // a Basic key beyond IncludedKeys, full month
	ExtraUnlimCents   int64  `json:"extra_unlim_cents"`  // an Unlim key beyond IncludedKeys, full month
	IncludedKeys      int    `json:"included_keys"`      // keys covered by the subscription
	Currency          string `json:"currency"`
}

// DefaultProPrices - decision 24 and the PRO guide: 20 EUR a month, 10 EUR
// the first month, three keys included, 2 EUR a month for a further Basic
// key and 4 EUR for a further Unlim one.
func DefaultProPrices() ProPrices {
	return ProPrices{SubscriptionCents: 2000, FirstMonthCents: 1000, ExtraBasicCents: 200, ExtraUnlimCents: 400, IncludedKeys: 3, Currency: "EUR"}
}

// ExtraCents - the monthly price of one key beyond the included set by its
// kind; a kind this build does not know is priced as Basic.
func (p ProPrices) ExtraCents(kind string) int64 {
	if kind == ProKeyKindUnlim {
		return p.ExtraUnlimCents
	}

	return p.ExtraBasicCents
}

// ProPricesFromEnv - the defaults overridden by the env (getenv is os.Getenv
// in production, a map lookup in tests); out-of-range values are ignored.
func ProPricesFromEnv(getenv func(string) string) ProPrices {
	prices := DefaultProPrices()

	readCents := func(name string, dst *int64) {
		if v, err := strconv.ParseInt(strings.TrimSpace(getenv(name)), 10, 64); err == nil && v >= 0 && v <= MaxNetworkKeySoldCents {
			*dst = v
		}
	}

	readCents(ProPriceEnvSubscription, &prices.SubscriptionCents)
	readCents(ProPriceEnvFirstMonth, &prices.FirstMonthCents)
	readCents(ProPriceEnvExtraBasic, &prices.ExtraBasicCents)
	readCents(ProPriceEnvExtraUnlim, &prices.ExtraUnlimCents)

	if v, err := strconv.Atoi(strings.TrimSpace(getenv(ProPriceEnvIncludedKeys))); err == nil && v >= 0 && v <= 1000 {
		prices.IncludedKeys = v
	}

	if c := strings.ToUpper(strings.TrimSpace(getenv(ProPriceEnvCurrency))); len(c) == 3 {
		prices.Currency = c
	}

	return prices
}

// Invoice line kinds and variants; the web turns them into words.
const (
	ProInvoiceLineSubscription = "subscription"
	ProInvoiceLineKey          = "key"
	ProInvoiceFirstMonth       = "first_month"
	ProInvoiceMonth            = "month"
)

// ProInvoiceLine - one line of the estimate.
type ProInvoiceLine struct {
	Kind        string `json:"kind"`                  // subscription | key
	Variant     string `json:"variant,omitempty"`     // subscription: first_month | month; key: basic | unlim
	KeyID       string `json:"key_id,omitempty"`      // key: the partner's good id
	Label       string `json:"label,omitempty"`       // key: the brigadier's own name, when set
	Days        int    `json:"days,omitempty"`        // key: billed days within the period
	PeriodDays  int    `json:"period_days,omitempty"` // key: days of the month the full price covers
	AmountCents int64  `json:"amount_cents"`
	// Accrued so far: the days of Days already lived as of the request and
	// what they cost. The subscription accrues nothing: it is billed in full
	// on the invoice date (decision 36).
	AccruedDays  int   `json:"accrued_days,omitempty"`
	AccruedCents int64 `json:"accrued_cents"`
	Free         bool  `json:"free,omitempty"` // trial: the key costs nothing until PRO is paid (decision 39)
	// EndedAt - the brigadier switched the key off on this day (RFC 3339):
	// billed up to it, the lived days stay (decision 39, 2026-12-22).
	EndedAt string `json:"ended_at,omitempty"`
}

// ProInvoicePreview - the next invoice as the node expects it.
type ProInvoicePreview struct {
	State        string           `json:"state"`       // trial | paid
	Date         string           `json:"date"`        // RFC 3339: when the invoice is due to appear
	PeriodFrom   string           `json:"period_from"` // RFC 3339
	PeriodTo     string           `json:"period_to"`   // RFC 3339, equals Date
	Lines        []ProInvoiceLine `json:"lines"`
	TotalCents   int64            `json:"total_cents"`
	IncludedKeys int              `json:"included_keys"` // allowance of the subscription
	ExtraKeys    int              `json:"extra_keys"`    // keys billed on top of it
	AccruedAt    string           `json:"accrued_at"`    // RFC 3339: the moment the accrued figures refer to
	AccruedCents int64            `json:"accrued_cents"` // what the extra keys have cost so far, as of AccruedAt
}

type proInvoicesAnswer struct {
	Preliminary bool                `json:"preliminary"` // always true: the node estimates, the ministry bills
	Prices      ProPrices           `json:"prices"`
	Next        *ProInvoicePreview  `json:"next"`       // nil when PRO is not active
	KeysKnown   bool                `json:"keys_known"` // false: the partner list was unavailable, no key lines
	History     []ProInvoicePreview `json:"history"`    // empty until the ministry hands invoices to the node
}

// ceilDays - whole days in d, rounded up; nothing for the past.
func ceilDays(d time.Duration) int {
	if d <= 0 {
		return 0
	}

	return int((d + 24*time.Hour - 1) / (24 * time.Hour))
}

// prorate - cents for days out of periodDays, rounded to the nearest cent.
func prorate(cents int64, days, periodDays int) int64 {
	if periodDays <= 0 || days <= 0 {
		return 0
	}

	if days >= periodDays {
		return cents
	}

	return (cents*int64(days) + int64(periodDays)/2) / int64(periodDays)
}

// proInvoicePeriod - the period the next invoice covers. Paid: the month that
// ends at pro_until (without it: the next monthly anniversary of pro_since,
// else the calendar month). Trial: from pro_since to pro_until, the first
// invoice comes when the trial ends.
func proInvoicePeriod(now time.Time, status storage.ProStatus) (time.Time, time.Time) {
	var to time.Time

	switch {
	case !status.Until.IsZero():
		to = status.Until.UTC()
	case status.State == storage.ProStateTrial:
		to = now.Add(proTrialFallbackDays * 24 * time.Hour)
	case !status.Since.IsZero():
		to = status.Since.UTC()
		for i := 0; i < 1200 && !to.After(now); i++ {
			to = to.AddDate(0, 1, 0)
		}
	default:
		to = time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	}

	if status.State == storage.ProStateTrial {
		from := to.AddDate(0, 0, -proTrialFallbackDays)
		if !status.Since.IsZero() && status.Since.Before(to) {
			from = status.Since.UTC()
		}

		return from, to
	}

	return to.AddDate(0, -1, 0), to
}

// endedAt - the switch-off day of a life as the line carries it ("" = alive).
func endedAt(life proKeyLife) string {
	if life.ended.IsZero() {
		return ""
	}

	return life.ended.UTC().Format(time.RFC3339)
}

type proKeyLife struct {
	key    SocketKey
	issue  time.Time
	expiry time.Time
	known  bool      // the partner gave an expiry
	ended  time.Time // switched off by the brigadier (zero = alive)
}

// proKeyLives - the keys in issue order: the partner's feed has no issue date,
// but a key lives proKeyLifeMonths from issue, so issue = expiry - that.
// Keys without an expiry are treated as the oldest.
func proKeyLives(keys []SocketKey, ended map[string]time.Time) []proKeyLife {
	lives := make([]proKeyLife, 0, len(keys))

	for _, k := range keys {
		life := proKeyLife{key: k, ended: ended[k.ID]}
		if exp, err := time.Parse(time.RFC3339, k.ExpiresAt); err == nil {
			life.expiry = exp.UTC()
			life.issue = life.expiry.AddDate(0, -proKeyLifeMonths, 0)
			life.known = true
		}

		lives = append(lives, life)
	}

	sort.SliceStable(lives, func(i, j int) bool {
		a, b := lives[i], lives[j]
		if a.known != b.known {
			return !a.known
		}

		if !a.issue.Equal(b.issue) {
			return a.issue.Before(b.issue)
		}

		return a.key.ID < b.key.ID
	})

	return lives
}

// BuildProInvoicePreview - the estimate: the subscription line (first month
// in trial, the full month when paid) plus one line per key beyond the
// included ones, each billed for the days it lives inside the period, out of
// the days of the month ending at the invoice date (a key taken on the 10th
// of December appears on the 10th of January as 31 of 31 days, one taken on
// the 20th as 21). Every key line also carries what has accrued so far: the
// days from its start to now, at the same day price (decision 36: the day
// price is the monthly price over the days of the month, the issue day
// counts). Nil when PRO is not active.
func BuildProInvoicePreview(now time.Time, status storage.ProStatus, keys []SocketKey, prices ProPrices) *ProInvoicePreview {
	return BuildProInvoicePreviewWithMeta(now, status, keys, nil, prices)
}

// BuildProInvoicePreviewWithMeta is BuildProInvoicePreview that also knows
// the node's key meta: a key the brigadier switched off (revoke_requested_at)
// is billed up to that day, and once the partner has dropped it from the
// list it still appears from the meta (kind and expiry kept there), so the
// days it lived stay on the estimate (decision 39, 2026-12-22).
func BuildProInvoicePreviewWithMeta(now time.Time, status storage.ProStatus, keys []SocketKey, meta map[string]storage.ProNetworkKeyMeta, prices ProPrices) *ProInvoicePreview {
	if !status.Active {
		return nil
	}

	keys = billableSocketKeys(keys)

	ended := map[string]time.Time{}
	listed := map[string]bool{}

	for _, k := range keys {
		listed[k.ID] = true
	}

	for id, m := range meta {
		if m.RevokeRequestedAt == "" {
			continue
		}

		at, err := time.Parse(time.RFC3339, m.RevokeRequestedAt)
		if err != nil {
			continue
		}

		ended[id] = at.UTC()

		if !listed[id] && m.Kind != "" {
			keys = append(keys, SocketKey{ID: id, Kind: m.Kind, ExpiresAt: m.ExpiresAt, Label: m.Label, RevokeRequestedAt: m.RevokeRequestedAt})
		}
	}

	now = now.UTC()
	from, to := proInvoicePeriod(now, status)

	monthDays := ceilDays(to.Sub(to.AddDate(0, -1, 0)))
	if monthDays < 1 {
		monthDays = 30
	}

	state := storage.ProStatePaid
	if status.State == storage.ProStateTrial {
		state = storage.ProStateTrial
	}

	preview := &ProInvoicePreview{
		State:        state,
		Date:         to.Format(time.RFC3339),
		PeriodFrom:   from.Format(time.RFC3339),
		PeriodTo:     to.Format(time.RFC3339),
		IncludedKeys: prices.IncludedKeys,
		AccruedAt:    now.Format(time.RFC3339),
	}

	subscription := ProInvoiceLine{Kind: ProInvoiceLineSubscription, Variant: ProInvoiceMonth, AmountCents: prices.SubscriptionCents}
	if state == storage.ProStateTrial {
		subscription.Variant, subscription.AmountCents = ProInvoiceFirstMonth, prices.FirstMonthCents
	}

	preview.Lines = []ProInvoiceLine{subscription}

	for i, life := range proKeyLives(keys, ended) {
		if i < prices.IncludedKeys {
			continue
		}

		// A key without dates is billed for the whole month; so far it has
		// lived the elapsed part of the period. A switched-off key ends on
		// its switch-off day instead.
		days, soFar := monthDays, ceilDays(now.Sub(from))

		start, end := from, to
		if life.known {
			start, end = life.issue, life.expiry
			if start.Before(from) {
				start = from
			}

			if end.After(to) {
				end = to
			}
		}

		if !life.ended.IsZero() && life.ended.Before(end) {
			end = life.ended
		}

		if life.known || !life.ended.IsZero() {
			days = ceilDays(end.Sub(start))
			if days > monthDays {
				days = monthDays
			}

			lived := end
			if lived.After(now) {
				lived = now
			}

			soFar = ceilDays(lived.Sub(start))
		}

		if days <= 0 {
			continue
		}

		if soFar > days {
			soFar = days
		}

		preview.Lines = append(preview.Lines, ProInvoiceLine{
			Kind:         ProInvoiceLineKey,
			Variant:      life.key.Kind,
			KeyID:        life.key.ID,
			Label:        life.key.Label,
			Days:         days,
			PeriodDays:   monthDays,
			AmountCents:  prorate(prices.ExtraCents(life.key.Kind), days, monthDays),
			AccruedDays:  soFar,
			AccruedCents: prorate(prices.ExtraCents(life.key.Kind), soFar, monthDays),
			EndedAt:      endedAt(life),
		})
		// Decision 39: extra keys are free in the trial; the line stays so the
		// brigadier sees what starts costing from the paid start.
		if state == storage.ProStateTrial {
			line := &preview.Lines[len(preview.Lines)-1]
			line.AmountCents, line.AccruedCents, line.Free = 0, 0, true
		}

		preview.ExtraKeys++
	}

	for _, line := range preview.Lines {
		preview.TotalCents += line.AmountCents
		preview.AccruedCents += line.AccruedCents
	}

	return preview
}

// billableSocketKeys - the keys the PRO subscription pays for: the PRO kinds
// only. A vip key (ProKeyKindVIP) is the partner's own good the brigadier
// pays the partner for; it takes no included slot and gets no line.
func billableSocketKeys(keys []SocketKey) []SocketKey {
	out := make([]SocketKey, 0, len(keys))

	for _, k := range keys {
		if k.Kind == ProKeyKindVIP {
			continue
		}

		out = append(out, k)
	}

	return out
}

// ProInvoicesHandler serves ProInvoicesPath: GET with a valid keydesk bearer
// while PRO is active. The partner being down is not an error here: the
// subscription line is still known, the answer says the keys are not.
func ProInvoicesHandler(src *SocketKeysSource, authorizer jwtsvc.KeydeskTokenAuthorizer, status func() storage.ProStatus, meta NetworkKeyMetaStore, prices ProPrices) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)

			return
		}

		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			http.Error(w, "missing bearer", http.StatusUnauthorized)

			return
		}

		if _, err := authorizer.Validate(strings.TrimPrefix(auth, "Bearer ")); err != nil {
			http.Error(w, "invalid token", http.StatusUnauthorized)

			return
		}

		current := status()
		if !current.Active {
			http.Error(w, "invoices are a PRO feature", http.StatusForbidden)

			return
		}

		answer := proInvoicesAnswer{Preliminary: true, Prices: prices, History: []ProInvoicePreview{}}

		keys, err := src.Keys(r.Context())
		if err != nil {
			fmt.Fprintf(os.Stderr, "pro invoices: keys: %s\n", err)
			keys = nil
		} else {
			answer.KeysKnown = true
			keys = append([]SocketKey(nil), keys...) // the source hands out its cache
		}

		var labels map[string]storage.ProNetworkKeyMeta

		if meta != nil {
			var err error

			labels, err = meta.ProNetworkKeysMeta()
			if err != nil {
				fmt.Fprintf(os.Stderr, "pro invoices: meta: %s\n", err)
			}

			for i := range keys {
				keys[i].Label = labels[keys[i].ID].Label
				keys[i].RevokeRequestedAt = labels[keys[i].ID].RevokeRequestedAt
			}
		}

		answer.Next = BuildProInvoicePreviewWithMeta(time.Now(), current, keys, labels, prices)

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")

		if err := json.NewEncoder(w).Encode(answer); err != nil {
			fmt.Fprintf(os.Stderr, "pro invoices: encode: %s\n", err)
		}
	})
}

// ProInvoicesMiddleware routes ProInvoicesPath to h and everything else on.
func ProInvoicesMiddleware(h http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == ProInvoicesPath {
				h.ServeHTTP(w, r)

				return
			}

			next.ServeHTTP(w, r)
		})
	}
}
