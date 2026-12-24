package keydesk

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/vpngen/keydesk/keydesk/storage"
	jwtsvc "github.com/vpngen/keydesk/pkg/jwt"
)

func TestProPricesFromEnv(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }

	if got := ProPricesFromEnv(getenv); got != DefaultProPrices() {
		t.Fatalf("defaults: %+v", got)
	}

	env[ProPriceEnvSubscription] = "2500"
	env[ProPriceEnvFirstMonth] = " 0 "
	env[ProPriceEnvExtraBasic] = "250"
	env[ProPriceEnvExtraUnlim] = "-5" // ignored
	env[ProPriceEnvIncludedKeys] = "5"
	env[ProPriceEnvCurrency] = "usd"

	got := ProPricesFromEnv(getenv)
	want := ProPrices{SubscriptionCents: 2500, FirstMonthCents: 0, ExtraBasicCents: 250, ExtraUnlimCents: 400, IncludedKeys: 5, Currency: "USD"}

	if got != want {
		t.Fatalf("env: got %+v want %+v", got, want)
	}
}

func TestBuildProInvoicePreview(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	prices := DefaultProPrices()
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	iso := func(tm time.Time) string { return tm.Format(time.RFC3339) }

	// Three keys taken on the 5th of December (included), one on the 15th (extra),
	// and the partner's VIP key (kind vip), which takes no slot and gets no line.
	keys := []SocketKey{
		{ID: "k4", Kind: "unlim", ExpiresAt: iso(day(2027, 1, 15)), Label: "Петя"},
		{ID: "k1", Kind: "basic", ExpiresAt: iso(day(2027, 1, 5))},
		{ID: "k2", Kind: "basic", ExpiresAt: iso(day(2027, 1, 5))},
		{ID: "k3", Kind: "unlim", ExpiresAt: iso(day(2027, 1, 5))},
		{ID: "v1", Kind: ProKeyKindVIP, ExpiresAt: iso(day(2026, 12, 28))},
	}

	t.Run("vip keys alone are not billed", func(t *testing.T) {
		status := storage.ProStatus{Active: true, State: storage.ProStatePaid, Until: day(2027, 1, 10), Since: day(2026, 11, 10)}
		vips := []SocketKey{{ID: "v1", Kind: ProKeyKindVIP}, {ID: "v2", Kind: ProKeyKindVIP, ExpiresAt: iso(day(2027, 1, 2))}, {ID: "v3", Kind: ProKeyKindVIP}, {ID: "v4", Kind: ProKeyKindVIP}}
		got := BuildProInvoicePreview(now, status, vips, prices)

		if got == nil || len(got.Lines) != 1 || got.ExtraKeys != 0 || got.TotalCents != 2000 {
			t.Fatalf("vip only: %+v", got)
		}
	})

	t.Run("inactive", func(t *testing.T) {
		if got := BuildProInvoicePreview(now, storage.ProStatus{State: storage.ProStateExpired}, keys, prices); got != nil {
			t.Fatalf("inactive: %+v", got)
		}
	})

	t.Run("paid month with one extra key", func(t *testing.T) {
		status := storage.ProStatus{Active: true, State: storage.ProStatePaid, Until: day(2027, 1, 10), Since: day(2026, 11, 10)}
		got := BuildProInvoicePreview(now, status, keys, prices)

		if got.State != "paid" || got.Date != iso(day(2027, 1, 10)) || got.PeriodFrom != iso(day(2026, 12, 10)) {
			t.Fatalf("period: %+v", got)
		}

		if len(got.Lines) != 2 || got.IncludedKeys != 3 || got.ExtraKeys != 1 {
			t.Fatalf("lines: %+v", got)
		}

		if got.Lines[0].Kind != ProInvoiceLineSubscription || got.Lines[0].Variant != ProInvoiceMonth || got.Lines[0].AmountCents != 2000 || got.Lines[0].AccruedCents != 0 {
			t.Fatalf("subscription: %+v", got.Lines[0])
		}

		// 15.12 .. 10.01 = 26 of the 31 days of the month ending 10.01; k4 is Unlim: 400 * 26 / 31 = 335.5 -> 335.
		key := got.Lines[1]
		if key.Kind != ProInvoiceLineKey || key.KeyID != "k4" || key.Variant != "unlim" || key.Label != "Петя" {
			t.Fatalf("key line: %+v", key)
		}

		if key.Days != 26 || key.PeriodDays != 31 || key.AmountCents != 335 {
			t.Fatalf("proration: %+v", key)
		}

		if got.TotalCents != 2335 {
			t.Fatalf("total: %d", got.TotalCents)
		}

		// Accrued by 21.12 noon: 15.12 .. 21.12 12:00 = 6.5 -> 7 days, 400 * 7 / 31 = 90.3 -> 90.
		if key.AccruedDays != 7 || key.AccruedCents != 90 || got.AccruedCents != 90 || got.AccruedAt != iso(now) {
			t.Fatalf("accrued: %+v / %s %d", key, got.AccruedAt, got.AccruedCents)
		}
	})

	t.Run("accrued never exceeds the billed days", func(t *testing.T) {
		// Looking back from after the period: the key lived all its 26 days, nothing more.
		status := storage.ProStatus{Active: true, State: storage.ProStatePaid, Until: day(2027, 1, 10), Since: day(2026, 11, 10)}
		got := BuildProInvoicePreview(day(2027, 1, 9).Add(23*time.Hour), status, keys, prices)

		if key := got.Lines[1]; key.Days != 26 || key.AccruedDays != 26 || key.AccruedCents != key.AmountCents {
			t.Fatalf("late: %+v", key)
		}
	})

	t.Run("trial first invoice", func(t *testing.T) {
		status := storage.ProStatus{Active: true, State: storage.ProStateTrial, Since: day(2026, 12, 21), Until: day(2027, 1, 4)}
		got := BuildProInvoicePreview(now, status, keys[1:], prices)

		if got.State != "trial" || got.PeriodFrom != iso(day(2026, 12, 21)) || got.Date != iso(day(2027, 1, 4)) {
			t.Fatalf("period: %+v", got)
		}

		if len(got.Lines) != 1 || got.Lines[0].Variant != ProInvoiceFirstMonth || got.TotalCents != 1000 || got.ExtraKeys != 0 {
			t.Fatalf("trial lines: %+v", got)
		}
	})

	t.Run("trial extra keys are free", func(t *testing.T) {
		// decision 39: the fourth key is listed with zero amounts until PRO is paid
		status := storage.ProStatus{Active: true, State: storage.ProStateTrial, Since: day(2026, 12, 21), Until: day(2027, 1, 4)}
		got := BuildProInvoicePreview(now, status, keys, prices)

		if len(got.Lines) != 2 || got.ExtraKeys != 1 || got.TotalCents != 1000 || got.AccruedCents != 0 {
			t.Fatalf("trial with an extra key: %+v", got)
		}

		if key := got.Lines[1]; !key.Free || key.AmountCents != 0 || key.AccruedCents != 0 || key.KeyID != "k4" || key.Variant != "unlim" {
			t.Fatalf("free line: %+v", key)
		}
	})

	t.Run("open-ended paid without dates", func(t *testing.T) {
		status := storage.ProStatus{Active: true, State: storage.ProStatePaid}
		got := BuildProInvoicePreview(now, status, nil, prices)

		if got.Date != iso(day(2027, 1, 1)) || got.PeriodFrom != iso(day(2026, 12, 1)) || got.TotalCents != 2000 {
			t.Fatalf("calendar month: %+v", got)
		}
	})

	t.Run("anniversary of pro_since", func(t *testing.T) {
		status := storage.ProStatus{Active: true, State: storage.ProStatePaid, Since: day(2026, 3, 25)}
		got := BuildProInvoicePreview(now, status, nil, prices)

		if got.Date != iso(day(2026, 12, 25)) || got.PeriodFrom != iso(day(2026, 11, 25)) {
			t.Fatalf("anniversary: %+v", got)
		}
	})

	t.Run("key without expiry is billed for the full month", func(t *testing.T) {
		status := storage.ProStatus{Active: true, State: storage.ProStatePaid, Until: day(2027, 1, 10)}
		more := append([]SocketKey{{ID: "k0", Kind: "basic"}}, keys...)
		got := BuildProInvoicePreview(now, status, more, prices)

		// The key without a date counts as the oldest: it is included, the two newest are extra.
		if got.ExtraKeys != 2 || got.Lines[1].KeyID != "k3" || got.Lines[2].KeyID != "k4" {
			t.Fatalf("order: %+v", got.Lines)
		}

		// k3 (Unlim) started before the period: billed from 10.12, 400 * 26 / 31 = 335; lived 10.12 .. 21.12 12:00 = 12 days so far, 400 * 12 / 31 = 154.8 -> 155.
		if got.Lines[1].Days != 26 || got.Lines[1].AmountCents != 335 || got.Lines[1].AccruedDays != 12 || got.Lines[1].AccruedCents != 155 {
			t.Fatalf("k3: %+v", got.Lines[1])
		}
	})
}

// The handler: bearer only, PRO only, and a partner outage leaves the
// subscription line in place with keys_known false.
// Decision 39, 2026-12-22: a key the brigadier switched off is billed up to
// its switch-off day; once the partner drops it, the node's meta keeps it on
// the estimate.
func TestBuildProInvoicePreviewSwitchedOff(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	prices := DefaultProPrices()
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	iso := func(tm time.Time) string { return tm.Format(time.RFC3339) }
	status := storage.ProStatus{Active: true, State: storage.ProStatePaid, Until: day(2027, 1, 10), Since: day(2026, 11, 10)}

	keys := []SocketKey{
		{ID: "k4", Kind: "unlim", ExpiresAt: iso(day(2027, 1, 15)), Label: "Петя"},
		{ID: "k1", Kind: "basic", ExpiresAt: iso(day(2027, 1, 5))},
		{ID: "k2", Kind: "basic", ExpiresAt: iso(day(2027, 1, 5))},
		{ID: "k3", Kind: "unlim", ExpiresAt: iso(day(2027, 1, 5))},
	}

	// k4 was taken on the 15th and switched off on the 18th: three days, all lived.
	meta := map[string]storage.ProNetworkKeyMeta{"k4": {Kind: "unlim", ExpiresAt: iso(day(2027, 1, 15)), RevokeRequestedAt: iso(day(2026, 12, 18))}}

	check := func(t *testing.T, got *ProInvoicePreview) {
		t.Helper()

		if got == nil || len(got.Lines) != 2 || got.ExtraKeys != 1 {
			t.Fatalf("lines: %+v", got)
		}

		line := got.Lines[1]
		if line.KeyID != "k4" || line.Days != 3 || line.AccruedDays != 3 || line.EndedAt != iso(day(2026, 12, 18)) {
			t.Fatalf("switched-off line: %+v", line)
		}

		want := prorate(prices.ExtraUnlimCents, 3, 31)
		if line.AmountCents != want || line.AccruedCents != want {
			t.Fatalf("amount %d accrued %d, want %d", line.AmountCents, line.AccruedCents, want)
		}
	}

	t.Run("still listed", func(t *testing.T) {
		check(t, BuildProInvoicePreviewWithMeta(now, status, keys, meta, prices))
	})

	t.Run("dropped by the partner", func(t *testing.T) {
		check(t, BuildProInvoicePreviewWithMeta(now, status, keys[1:], meta, prices))
	})

	t.Run("switched off before the period", func(t *testing.T) {
		early := map[string]storage.ProNetworkKeyMeta{"k4": {Kind: "unlim", ExpiresAt: iso(day(2027, 1, 15)), RevokeRequestedAt: iso(day(2026, 12, 9))}}

		got := BuildProInvoicePreviewWithMeta(now, status, keys, early, prices)
		if got == nil || len(got.Lines) != 1 || got.ExtraKeys != 0 {
			t.Fatalf("lines: %+v", got)
		}
	})

	t.Run("without meta nothing changes", func(t *testing.T) {
		got := BuildProInvoicePreviewWithMeta(now, status, keys, nil, prices)
		if got == nil || len(got.Lines) != 2 || got.Lines[1].Days != 26 || got.Lines[1].EndedAt != "" {
			t.Fatalf("lines: %+v", got)
		}
	})
}

func TestProInvoicesHandler(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	subject := "cd786657-0ba6-4ca8-bca9-4040b6788228"
	expiry := time.Now().UTC().Add(20 * 24 * time.Hour).Format(time.RFC3339)

	partner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"result":"success","data":[
		 {"user_id":"` + subject + `","good_id":"k1","good_content":"a","good_expiry_datetime":"` + expiry + `","product_id":"6483dac0-72a3-43b5-9e9b-85e55ed19bdb"},
		 {"user_id":"` + subject + `","good_id":"k2","good_content":"b","good_expiry_datetime":"` + expiry + `","product_id":"6483dac0-72a3-43b5-9e9b-85e55ed19bdb"},
		 {"user_id":"` + subject + `","good_id":"k3","good_content":"c","good_expiry_datetime":"` + expiry + `","product_id":"6483dac0-72a3-43b5-9e9b-85e55ed19bdb"},
		 {"user_id":"` + subject + `","good_id":"k4","good_content":"d","good_expiry_datetime":"` + expiry + `","product_id":"ad5de1de-b48f-474a-9987-7bb567f38418"}]}`))
	}))
	defer partner.Close()

	opts := jwtsvc.KeydeskTokenOptions{Issuer: "keydesk", Subject: subject, Audience: []string{"keydesk", "socket"},
		SigningMethod: jwt.SigningMethodHS256, VipURL: "vip.example"}
	issuer := jwtsvc.NewKeydeskTokenIssuer(secret, "random", opts)
	authorizer := jwtsvc.NewKeydeskTokenAuthorizer(secret, opts)

	t.Setenv("PRO_PRODUCT_BASIC", "")
	t.Setenv("PRO_PRODUCT_UNLIM", "")

	status := storage.ProStatus{Active: true, State: storage.ProStatePaid, Until: time.Now().UTC().Add(10 * 24 * time.Hour)}
	meta := &fakeNetworkMeta{labels: map[string]storage.ProNetworkKeyMeta{"k4": {Label: "Четвёртый"}}}

	src := NewSocketKeysSource(issuer, ProKeyProductsFromEnv(), partner.URL, partner.Client())
	h := ProInvoicesMiddleware(ProInvoicesHandler(src, authorizer, func() storage.ProStatus { return status }, meta, DefaultProPrices()))(http.NotFoundHandler())

	browserToken, err := issuer.Sign(issuer.CreateToken(time.Minute, false))
	if err != nil {
		t.Fatal(err)
	}

	call := func(h http.Handler, method, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, ProInvoicesPath, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		return rec
	}

	if rec := call(h, http.MethodGet, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no bearer: %d", rec.Code)
	}

	if rec := call(h, http.MethodPost, browserToken); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("post: %d", rec.Code)
	}

	rec := call(h, http.MethodGet, browserToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("get: %d %s", rec.Code, rec.Body.String())
	}

	var answer struct {
		Preliminary bool               `json:"preliminary"`
		KeysKnown   bool               `json:"keys_known"`
		Prices      ProPrices          `json:"prices"`
		Next        *ProInvoicePreview `json:"next"`
		History     []json.RawMessage  `json:"history"`
	}

	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}

	if !answer.Preliminary || !answer.KeysKnown || answer.Prices != DefaultProPrices() || answer.History == nil {
		t.Fatalf("answer: %s", rec.Body.String())
	}

	if answer.Next == nil || answer.Next.ExtraKeys != 1 || len(answer.Next.Lines) != 2 || answer.Next.Lines[1].Label != "Четвёртый" {
		t.Fatalf("next: %s", rec.Body.String())
	}

	if answer.Next.AccruedAt == "" || answer.Next.Lines[1].AccruedDays < 1 {
		t.Fatalf("accrued: %s", rec.Body.String())
	}

	status.Active = false
	if rec := call(h, http.MethodGet, browserToken); rec.Code != http.StatusForbidden {
		t.Fatalf("not pro: %d", rec.Code)
	}

	status.Active = true

	// Partner down: the subscription line stays, keys are reported unknown.
	dead := NewSocketKeysSource(issuer, ProKeyProductsFromEnv(), "http://127.0.0.1:1", &http.Client{Timeout: time.Second})
	hDead := ProInvoicesMiddleware(ProInvoicesHandler(dead, authorizer, func() storage.ProStatus { return status }, meta, DefaultProPrices()))(http.NotFoundHandler())

	rec = call(hDead, http.MethodGet, browserToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("partner down: %d", rec.Code)
	}

	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}

	if answer.KeysKnown || answer.Next == nil || len(answer.Next.Lines) != 1 || answer.Next.TotalCents != 2000 {
		t.Fatalf("partner down answer: %s", rec.Body.String())
	}
}
