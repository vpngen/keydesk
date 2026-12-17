package storage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

const testQuota = uint64(100 * 1024 * 1024 * 1024)

// proBrigade - a brigade dir whose one key carries an inflated monthly quota
// (what the retired "unlim" tier used to grant).
func proBrigade(t *testing.T, data *Brigade) *BrigadeStorage {
	t.Helper()

	dir := t.TempDir()

	raw, _ := json.Marshal(data)
	if err := os.WriteFile(filepath.Join(dir, "brigade.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	return &BrigadeStorage{
		BrigadeID:          data.BrigadeID,
		BrigadeFilename:    filepath.Join(dir, "brigade.json"),
		BrigadeSpinlock:    filepath.Join(dir, "brigade.lock"),
		BrigadeStorageOpts: BrigadeStorageOpts{MonthlyQuotaRemaining: int(testQuota)},
	}
}

func TestSetProStateTransitions(t *testing.T) {
	id := uuid.New()
	db := proBrigade(t, &Brigade{BrigadeID: "test", Users: []*User{{UserID: id, Quotas: Quota{LimitMonthlyRemaining: 1 << 50}}}})

	if db.IsPRO() || db.ProStatus().Active || db.ProStatus().State != ProStateNone {
		t.Fatalf("fresh brigade is PRO: %+v", db.ProStatus())
	}

	until := d(2026, time.December, 16)

	if err := db.SetProState("Trial", until); err != nil {
		t.Fatal(err)
	}

	st := db.ProStatus()
	if !db.IsPRO() || !st.Active || st.State != ProStateTrial || !st.Until.Equal(until) || st.Since.IsZero() {
		t.Fatalf("trial: %+v", st)
	}

	f, data, err := db.openWithReading()
	if err != nil {
		t.Fatal(err)
	}

	capped := data.Users[0].Quotas.LimitMonthlyRemaining
	f.Close() // release the brigade lock before the next write

	if capped != testQuota {
		t.Fatalf("quota not capped: %d", capped)
	}

	since := st.Since

	// Trial over: features off, the state and the end date stay visible.
	if err := db.SetProState(ProStateExpired, until); err != nil {
		t.Fatal(err)
	}

	st = db.ProStatus()
	if db.IsPRO() || st.Active || st.State != ProStateExpired || !st.Until.Equal(until) {
		t.Fatalf("expired: %+v", st)
	}

	// Paid after a break: a new anchor, open-ended period.
	time.Sleep(2 * time.Millisecond)

	if err := db.SetProState(ProStatePaid, time.Time{}); err != nil {
		t.Fatal(err)
	}

	st = db.ProStatus()
	if !st.Active || st.State != ProStatePaid || !st.Until.IsZero() || !st.Since.After(since) {
		t.Fatalf("paid: %+v (since was %s)", st, since)
	}

	// Switched off without a trace.
	if err := db.SetPRO(false); err != nil {
		t.Fatal(err)
	}

	st = db.ProStatus()
	if db.IsPRO() || st.Active || st.State != ProStateNone || !st.Until.IsZero() {
		t.Fatalf("off: %+v", st)
	}

	if err := db.SetProState("bogus", time.Time{}); err == nil {
		t.Fatal("bogus state accepted")
	}
}

func TestProStatusLegacyFlag(t *testing.T) {
	// A brigade switched on before states existed: PRO=1 and no state.
	db := proBrigade(t, &Brigade{BrigadeID: "test", PRO: 1})

	st := db.ProStatus()
	if !st.Active || st.State != ProStatePaid {
		t.Fatalf("legacy flag: %+v", st)
	}
}
