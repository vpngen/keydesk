package storage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

// analyticsBrigade - a brigade dir with brigade.json and a ledger.
func analyticsBrigade(t *testing.T, data *Brigade, events []ProLedgerEvent) *BrigadeStorage {
	t.Helper()

	dir := t.TempDir()

	raw, _ := json.Marshal(data)
	if err := os.WriteFile(filepath.Join(dir, "brigade.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	db := &BrigadeStorage{
		BrigadeFilename:    filepath.Join(dir, "brigade.json"),
		BrigadeSpinlock:    filepath.Join(dir, "brigade.lock"),
		BrigadeStorageOpts: BrigadeStorageOpts{MonthlyQuotaRemaining: 100 * 1024 * 1024 * 1024},
	}

	if err := db.AppendProLedger(events...); err != nil {
		t.Fatal(err)
	}

	return db
}

func TestProAnalyticsPeriodNumbers(t *testing.T) {
	since := d(2026, time.August, 4)
	now := d(2026, time.September, 20) // period 1: Sep 4 .. Oct 4

	a, b, c, dd := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	users := []*User{
		{UserID: uuid.New(), IsBrigadier: true},
		// A: priced 300 since Aug 10, active yesterday.
		{UserID: a, ProSoldFor: 300, CreatedAt: d(2026, time.August, 10), Quotas: Quota{LastActivity: LastActivityPoints{Total: d(2026, time.September, 19)}}},
		// B: priced 600 in August, price cleared on Sep 10 (stopped paying).
		{UserID: b, CreatedAt: d(2026, time.August, 15)},
		// C: created and priced 400 on Sep 12 (new this period), never connected yet.
		{UserID: c, ProSoldFor: 400, CreatedAt: d(2026, time.September, 12)},
		// D: priced 500 on Sep 1 (before the period), last seen Sep 1 (inactive).
		{UserID: dd, ProSoldFor: 500, CreatedAt: d(2026, time.August, 20), Quotas: Quota{LastActivity: LastActivityPoints{Total: d(2026, time.September, 1)}}},
	}

	ev := func(at time.Time, typ, id string, cents int64, backfilled bool) ProLedgerEvent {
		return ProLedgerEvent{At: at, Type: typ, UserID: id, Cents: cents, Backfilled: backfilled}
	}

	events := []ProLedgerEvent{
		ev(d(2026, time.August, 10), ProEvKeyCreated, a.String(), 0, true),
		ev(d(2026, time.August, 10), ProEvPriceSet, a.String(), 300, true),
		ev(d(2026, time.August, 15), ProEvKeyCreated, b.String(), 0, true),
		ev(d(2026, time.August, 15), ProEvPriceSet, b.String(), 600, true),
		ev(d(2026, time.August, 20), ProEvKeyCreated, dd.String(), 0, true),
		ev(d(2026, time.September, 1), ProEvPriceSet, dd.String(), 500, false),
		ev(d(2026, time.September, 10), ProEvPriceCleared, b.String(), 0, false),
		ev(d(2026, time.September, 12), ProEvKeyCreated, c.String(), 0, false),
		ev(d(2026, time.September, 12), ProEvPriceSet, c.String(), 400, false),
	}

	db := analyticsBrigade(t, &Brigade{PRO: 1, ProState: ProStatePaid, ProSince: since, Users: users}, events)

	res, err := db.ProAnalytics(now, DefaultProAnalyticsConfig())
	if err != nil {
		t.Fatal(err)
	}

	if res.Period.Index != 1 || !res.Period.Start.Equal(d(2026, time.September, 4)) || !res.Period.End.Equal(d(2026, time.October, 4)) {
		t.Fatalf("period %+v", res.Period)
	}

	// Paying now: A, C, D. New: C. Stopped: B. Average (300+400+500)/3.
	p := res.PaidUsers
	if p.Active != 3 || p.New != 1 || p.StoppedPaying != 1 || p.NetGrowth != 0 || p.AverageSellingCents != 400 {
		t.Fatalf("paid users %+v", p)
	}

	if res.Economics.ExpectedRevenueCents != 1200 {
		t.Fatalf("economics %+v", res.Economics)
	}

	// Paying at the period start (Sep 4): A, B, D. Still paying: A, D.
	r := res.Renewals
	if r.Status != ProRenewalsFinal || r.Eligible != 3 || r.Renewed != 2 || r.RatePct != 67 || r.Good || r.ChangePp != nil {
		t.Fatalf("renewals %+v", r)
	}

	rc := res.Recommendations
	if rc.NotRenewed.Count != 1 || rc.NotRenewed.IDs[0] != b.String() {
		t.Fatalf("not renewed %+v", rc.NotRenewed)
	}

	if rc.InactivePaid.Count != 1 || rc.InactivePaid.IDs[0] != dd.String() {
		t.Fatalf("inactive %+v", rc.InactivePaid)
	}

	if len(res.Months) != proAnalyticsMonths {
		t.Fatalf("months %d", len(res.Months))
	}

	byMonth := map[string]ProMonthPoint{}
	for _, m := range res.Months {
		byMonth[m.Month] = m
	}

	// July: nothing known. August: A 300 + B 600 at month end, fully before
	// the live ledger. September: as of now.
	if byMonth["2026-07"].Available {
		t.Fatalf("july %+v", byMonth["2026-07"])
	}

	if aug := byMonth["2026-08"]; !aug.Available || !aug.Reconstructed || aug.ExpectedCents != 900 {
		t.Fatalf("august %+v", aug)
	}

	if sep := byMonth["2026-09"]; !sep.Available || sep.Reconstructed || sep.ExpectedCents != 1200 {
		t.Fatalf("september %+v", sep)
	}
}

func TestProAnalyticsRenewalStates(t *testing.T) {
	id := uuid.New()
	user := &User{UserID: id, ProSoldFor: 300, CreatedAt: d(2026, time.September, 15), Quotas: Quota{LastActivity: LastActivityPoints{Total: d(2026, time.October, 19)}}}
	events := []ProLedgerEvent{
		{At: d(2026, time.September, 15), Type: ProEvKeyCreated, UserID: id.String()},
		{At: d(2026, time.September, 15), Type: ProEvPriceSet, UserID: id.String(), Cents: 300},
	}

	// First period: nothing to renew yet.
	db := analyticsBrigade(t, &Brigade{PRO: 1, ProSince: d(2026, time.September, 15), Users: []*User{user}}, events)

	res, err := db.ProAnalytics(d(2026, time.September, 20), DefaultProAnalyticsConfig())
	if err != nil || res.Renewals.Status != ProRenewalsNoData || res.PaidUsers.New != 1 {
		t.Fatalf("first period: %+v err %v", res.Renewals, err)
	}

	// Second period: the key kept its price, so it renewed.
	res, err = db.ProAnalytics(d(2026, time.October, 20), DefaultProAnalyticsConfig())
	if err != nil || res.Renewals.Status != ProRenewalsFinal || res.Renewals.Eligible != 1 || res.Renewals.RatePct != 100 || !res.Renewals.Good {
		t.Fatalf("final: %+v err %v", res.Renewals, err)
	}

	if res.PaidUsers.New != 0 || res.Recommendations.InactivePaid.Count != 0 {
		t.Fatalf("second period: %+v %+v", res.PaidUsers, res.Recommendations)
	}
}

func TestProAnalyticsConfigFromEnv(t *testing.T) {
	env := map[string]string{ProAnalyticsEnvInactive: "30", ProAnalyticsEnvGoodRenewal: "0"}

	cfg := ProAnalyticsConfigFromEnv(func(k string) string { return env[k] })
	if cfg.InactiveDays != 30 || cfg.GoodRenewalPct != 75 {
		t.Fatalf("config %+v", cfg)
	}
}
