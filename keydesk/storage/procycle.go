package storage

import "time"

// Monthly period of a PRO brigade, anchored at the first activation
// (Brigade.ProSince): period k runs from since+k months to since+k+1 months,
// on the same day of month (clamped to shorter months). The analytics page
// computes its KPIs per period; billing itself lives in the ministry.

// ProCycle - one monthly period.
type ProCycle struct {
	Index int
	Start time.Time
	End   time.Time
}

// addMonthsClamped - t + n months keeping the day of month, clamped to the
// last day of the target month (31 Jan + 1 month = 28/29 Feb, not 3 Mar).
func addMonthsClamped(t time.Time, n int) time.Time {
	t = t.UTC()
	first := time.Date(t.Year(), t.Month()+time.Month(n), 1, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
	last := first.AddDate(0, 1, -1).Day()

	day := t.Day()
	if day > last {
		day = last
	}

	return time.Date(first.Year(), first.Month(), day, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

// ProCycleAt - the period that contains now.
func ProCycleAt(since, now time.Time) ProCycle {
	since = since.UTC()
	now = now.UTC()

	if now.Before(since) {
		return ProCycle{Index: 0, Start: since, End: addMonthsClamped(since, 1)}
	}

	k := (now.Year()-since.Year())*12 + int(now.Month()-since.Month())
	if k < 0 {
		k = 0
	}

	for addMonthsClamped(since, k+1).Before(now) || addMonthsClamped(since, k+1).Equal(now) {
		k++
	}

	for k > 0 && addMonthsClamped(since, k).After(now) {
		k--
	}

	return ProCycle{Index: k, Start: addMonthsClamped(since, k), End: addMonthsClamped(since, k+1)}
}
