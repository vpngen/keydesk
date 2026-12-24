package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/vpngen/keydesk/keydesk"
	"github.com/vpngen/keydesk/keydesk/storage"
)

var (
	// ErrInvalidArgs - invalid arguments.
	ErrInvalidArgs   = errors.New("invalid arguments")
	ErrOnlyOneAction = errors.New("only one action must be specified")
	ErrStateAction   = errors.New("state does not match the action")
)

// Accepted layouts of -until: a full timestamp (what the ministry sends) or a
// date, read as the start of that day in UTC.
var untilLayouts = []string{time.RFC3339, "2006-01-02"}

type action struct {
	on    bool
	state string
	until time.Time
	user  string // billing user at the partner (proon -user), "" = the brigade's own id
}

func main() {
	act, brigadeID, dbDir, err := parseArgs()
	if err != nil {
		log.Fatalf("Can't init: %s\n", err)
	}

	fmt.Fprintf(os.Stderr, "Brigade: %s\n", brigadeID)
	fmt.Fprintf(os.Stderr, "DBDir: %s\n", dbDir)

	db := &storage.BrigadeStorage{
		BrigadeID:       brigadeID,
		BrigadeFilename: filepath.Join(dbDir, storage.BrigadeFilename),
		BrigadeSpinlock: filepath.Join(dbDir, storage.BrigadeSpinlockFilename),
		BrigadeStorageOpts: storage.BrigadeStorageOpts{
			MaxUsers:               keydesk.MaxUsers,
			MonthlyQuotaRemaining:  keydesk.MonthlyQuotaRemaining,
			MaxUserInctivityPeriod: keydesk.DefaultMaxUserInactivityPeriod,
		},
	}
	if err := db.SelfCheckAndInit(); err != nil {
		log.Fatalf("Storage initialization: %s\n", err)
	}

	if err = Do(db, act); err != nil {
		log.Fatalf("Can't do: %s\n", err)
	}

	status := db.ProStatus()
	fmt.Fprintf(os.Stderr, "PRO: active=%t state=%q until=%s\n", status.Active, status.State, formatUntil(status.Until))
}

func parseArgs() (action, string, string, error) {
	var (
		id    string
		dbdir string
		err   error
	)

	sysUser, err := user.Current()
	if err != nil {
		return action{}, "", "", fmt.Errorf("cannot define user: %w", err)
	}

	brigadeID := flag.String("id", "", "BrigadeID (for test)")
	filedbDir := flag.String("d", "", "Dir for db files (for test). Default: "+storage.DefaultHomeDir+"/<BrigadeID>")
	actionOn := flag.Bool("on", false, "Turn PRO on (state trial or paid, default paid)")
	actionOff := flag.Bool("off", false, "Turn PRO off (state expired, cancelled or none, default none)")
	state := flag.String("state", "", "PRO state decided by the ministry: trial | paid | expired | cancelled")
	until := flag.String("until", "", "End of the trial or paid period, RFC 3339 or YYYY-MM-DD (UTC)")
	user := flag.String("user", "", "The brigade's billing user at the partner when it is not the brigade's own id (uuid); absent clears it")

	flag.Parse()

	if (*actionOn && *actionOff) || (!*actionOn && !*actionOff) {
		return action{}, "", "", ErrOnlyOneAction
	}

	act, err := newAction(*actionOn, *state, *until)
	if err != nil {
		return action{}, "", "", err
	}

	if u := strings.TrimSpace(*user); u != "" {
		id, err := uuid.Parse(u)
		if err != nil {
			return action{}, "", "", fmt.Errorf("user %q: not a uuid: %w", u, err)
		}

		act.user = id.String()
	}

	if *filedbDir != "" {
		dbdir, err = filepath.Abs(*filedbDir)
		if err != nil {
			return action{}, "", "", fmt.Errorf("dbdir dir: %w", err)
		}
	}

	switch *brigadeID {
	case "", sysUser.Username:
		id = sysUser.Username

		if *filedbDir == "" {
			dbdir = filepath.Join(storage.DefaultHomeDir, id)
		}
	default:
		id = *brigadeID

		cwd, err := os.Getwd()
		if err == nil {
			cwd, _ = filepath.Abs(cwd)
		}

		if *filedbDir == "" {
			dbdir = cwd
		}
	}

	return act, id, dbdir, nil
}

// newAction - validate the state against the action: -on takes an active
// state (trial, paid), -off an inactive one (expired, cancelled, none).
func newAction(on bool, state, until string) (action, error) {
	act := action{on: on}

	normalized, err := storage.NormalizeProState(state)
	if err != nil {
		return action{}, fmt.Errorf("%w: %w", ErrInvalidArgs, err)
	}

	switch {
	case on && normalized == storage.ProStateNone:
		normalized = storage.ProStatePaid
	case on && !storage.IsProStateActive(normalized):
		return action{}, fmt.Errorf("%w: -on with state %q", ErrStateAction, normalized)
	case !on && storage.IsProStateActive(normalized):
		return action{}, fmt.Errorf("%w: -off with state %q", ErrStateAction, normalized)
	}

	act.state = normalized

	if until != "" {
		act.until, err = parseUntil(until)
		if err != nil {
			return action{}, fmt.Errorf("%w: -until: %w", ErrInvalidArgs, err)
		}
	}

	return act, nil
}

func parseUntil(value string) (time.Time, error) {
	for _, layout := range untilLayouts {
		if t, err := time.Parse(layout, value); err == nil {
			return t.UTC(), nil
		}
	}

	return time.Time{}, fmt.Errorf("unknown time format %q", value)
}

func formatUntil(t time.Time) string {
	if t.IsZero() {
		return "-"
	}

	return t.UTC().Format(time.RFC3339)
}

// Do - store the PRO state and the billing user the brigade lives on (empty
// when the brigade is on its own id, which clears a stale override).
func Do(db *storage.BrigadeStorage, act action) error {
	if err := db.SetProState(act.state, act.until); err != nil {
		return fmt.Errorf("set PRO state: %w", err)
	}

	if err := db.SetProBillingUser(act.user); err != nil {
		return fmt.Errorf("set PRO billing user: %w", err)
	}

	return nil
}
