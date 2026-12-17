package main

import (
	"testing"
	"time"

	"github.com/vpngen/keydesk/keydesk/storage"
)

func TestNewAction(t *testing.T) {
	cases := []struct {
		on    bool
		state string
		until string
		want  string
		ok    bool
	}{
		{true, "", "", storage.ProStatePaid, true},
		{true, "trial", "2026-12-16", storage.ProStateTrial, true},
		{true, "Paid", "2026-12-16T10:00:00Z", storage.ProStatePaid, true},
		{true, "expired", "", "", false},
		{false, "", "", storage.ProStateNone, true},
		{false, "expired", "2026-12-16", storage.ProStateExpired, true},
		{false, "cancelled", "", storage.ProStateCancelled, true},
		{false, "trial", "", "", false},
		{true, "bogus", "", "", false},
		{true, "trial", "16.12.2026", "", false},
	}

	for _, c := range cases {
		act, err := newAction(c.on, c.state, c.until)
		if (err == nil) != c.ok {
			t.Fatalf("on=%t state=%q until=%q: err %v, want ok=%t", c.on, c.state, c.until, err, c.ok)
		}

		if err != nil {
			continue
		}

		if act.state != c.want {
			t.Fatalf("on=%t state=%q: got %q, want %q", c.on, c.state, act.state, c.want)
		}

		if c.until != "" && act.until.IsZero() {
			t.Fatalf("until %q not parsed", c.until)
		}
	}

	act, _ := newAction(true, "trial", "2026-12-16")
	if !act.until.Equal(time.Date(2026, time.December, 16, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("date-only until: %s", act.until)
	}
}
