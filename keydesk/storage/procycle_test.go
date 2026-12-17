package storage

import (
	"testing"
	"time"
)

func d(y int, m time.Month, day int) time.Time { return time.Date(y, m, day, 12, 0, 0, 0, time.UTC) }

func TestAddMonthsClamped(t *testing.T) {
	if got := addMonthsClamped(d(2026, time.January, 31), 1); got.Month() != time.February || got.Day() != 28 {
		t.Fatalf("Jan 31 + 1 month = %s", got)
	}

	if got := addMonthsClamped(d(2026, time.September, 21), 2); got.Month() != time.November || got.Day() != 21 {
		t.Fatalf("Sep 21 + 2 months = %s", got)
	}
}

func TestProCycleAt(t *testing.T) {
	since := d(2026, time.September, 21)

	cases := []struct {
		now   time.Time
		index int
		end   time.Time
	}{
		{d(2026, time.October, 5), 0, d(2026, time.October, 21)},
		{d(2026, time.October, 21), 1, d(2026, time.November, 21)},
		{d(2026, time.November, 25), 2, d(2026, time.December, 21)},
	}

	for _, c := range cases {
		got := ProCycleAt(since, c.now)
		if got.Index != c.index || !got.End.Equal(c.end) {
			t.Fatalf("cycle at %s: got %+v, want index %d end %s", c.now, got, c.index, c.end)
		}
	}
}
