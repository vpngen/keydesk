package main

import (
	"testing"
	"time"

	"github.com/vpngen/keydesk/keydesk/storage"
)

func TestProInitial(t *testing.T) {
	t.Parallel()

	state, until, err := proInitial("", "")
	if err != nil || state != storage.ProStatePaid || !until.IsZero() {
		t.Fatalf("default: %q %v %v, want paid, zero, nil", state, until, err)
	}

	state, until, err = proInitial(" Trial ", "2026-12-31T10:00:00+03:00")
	if err != nil || state != storage.ProStateTrial {
		t.Fatalf("trial: %q %v", state, err)
	}

	if want := time.Date(2026, 12, 31, 7, 0, 0, 0, time.UTC); !until.Equal(want) {
		t.Fatalf("until = %v, want %v", until, want)
	}

	for _, bad := range [][2]string{{"expired", ""}, {"gold", ""}, {"paid", "tomorrow"}} {
		if _, _, err := proInitial(bad[0], bad[1]); err == nil {
			t.Fatalf("proInitial(%q, %q): want an error", bad[0], bad[1])
		}
	}
}
