package keydesk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Spool mode (PRO_STATE_TRIAL.md 10, the chosen channel): the keydesk does not
// talk to anyone. It drops the request as a file into the brigade's own
// directory; the ministry polls the realm every few seconds, the realm runs
// /opt/vgkeydesk/pro_requests.sh on the node as root, which hands the pending
// files up and moves them to taken/. The brigade identity is the directory,
// owned by the brigade's unix user, never the file content.
//
//	<dbDir>/pro-requests/pending/<request_id>.json   written here
//	<dbDir>/pro-requests/taken/                      root-owned, filled by the collector
//	<dbDir>/pro-requests/last                        the last request time (local interval, off by default)

const (
	ProIssuerModeEnv      = "PRO_ISSUER_MODE" // spool (default) | socket | off
	ProIssuerModeSpool    = "spool"
	ProIssuerModeSocket   = "socket"
	ProIssuerModeOff      = "off"
	ProIssueIntervalEnv   = "PRO_KEY_ISSUE_MINUTES" // local interval between requests, the ministry's knob of the same name; 0 = off
	ProIssueSpoolDirName  = "pro-requests"
	ProIssueStatusQueued  = "queued"         // 202: on its way to the ministry
	ProIssueStatusPending = "already_queued" // 429: a request is still waiting to be collected
	ProIssueStatusTooSoon = "rate_limited"   // 429: same word as the ministry's
	defaultIssueInterval  = time.Duration(0) // off since 2026-12-24 (Yusup): the caps per kind bound a brigade, "one pending at a time" stops double clicks
)

// SpoolProIssuer writes requests for the collector.
type SpoolProIssuer struct {
	Dir      string        // <dbDir>/pro-requests
	Interval time.Duration // one request per this much, locally; 0 = off (the ministry has the same knob)
	now      func() time.Time
}

// NewSpoolProIssuer - the spool under dbDir with the interval from the env.
func NewSpoolProIssuer(dbDir string, getenv func(string) string) *SpoolProIssuer {
	interval := defaultIssueInterval
	if v, err := strconv.Atoi(strings.TrimSpace(getenv(ProIssueIntervalEnv))); err == nil && v >= 0 {
		interval = time.Duration(v) * time.Minute
	}

	return &SpoolProIssuer{Dir: filepath.Join(dbDir, ProIssueSpoolDirName), Interval: interval, now: time.Now}
}

// NewProIssuerFromEnv picks the channel: spool (default), the unix socket
// helper, or none (every request answers 503 and the web falls back to the bot).
func NewProIssuerFromEnv(dbDir string, getenv func(string) string) ProIssuer {
	switch strings.ToLower(strings.TrimSpace(getenv(ProIssuerModeEnv))) {
	case ProIssuerModeSocket:
		return NewSocketProIssuer(getenv)
	case ProIssuerModeOff:
		return nil
	default:
		return NewSpoolProIssuer(dbDir, getenv)
	}
}

// spoolRequest is the file content; the brigade is the directory.
type spoolRequest struct {
	Kind      string `json:"kind"`
	RequestID string `json:"request_id"`
	CreatedAt string `json:"created_at"` // RFC 3339 UTC
	Action    string `json:"action,omitempty"`
	GoodID    string `json:"good_id,omitempty"`
}

// spoolGoodRe - what a partner good id may look like in a revoke request
// ("rev-" + good id must fit spoolIDRe).
var spoolGoodRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,60}$`)

// Issue queues the request. 429 while an earlier one is still pending or the
// interval has not passed; 202 queued otherwise.
func (s *SpoolProIssuer) Issue(_ context.Context, req ProIssueRequest) (*ProIssueAnswer, error) {
	if req.Action == ProIssueActionRevoke {
		return s.revoke(req)
	}

	id := strings.TrimSpace(req.RequestID)
	if id == "" || !spoolIDRe.MatchString(id) {
		return nil, errors.New("spool: bad request id")
	}

	now := s.now().UTC()
	pending := filepath.Join(s.Dir, "pending")

	if err := os.MkdirAll(pending, 0o700); err != nil {
		return nil, fmt.Errorf("spool: %w", err)
	}

	entries, err := os.ReadDir(pending)
	if err != nil {
		return nil, fmt.Errorf("spool: %w", err)
	}

	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".json") {
			return &ProIssueAnswer{Code: http.StatusTooManyRequests, Status: ProIssueStatusPending,
				Message: "a key request is already waiting; it is picked up within seconds"}, nil
		}
	}

	lastFile := filepath.Join(s.Dir, "last")

	if s.Interval > 0 {
		if raw, err := os.ReadFile(lastFile); err == nil {
			if last, err := time.Parse(time.RFC3339, strings.TrimSpace(string(raw))); err == nil {
				if until := last.Add(s.Interval); until.After(now) {
					return &ProIssueAnswer{Code: http.StatusTooManyRequests, Status: ProIssueStatusTooSoon, Until: until.Format(time.RFC3339),
						Message: "one key request per " + s.Interval.String() + ", next one at " + until.Format(time.RFC3339)}, nil
				}
			}
		}
	}

	payload, err := json.Marshal(spoolRequest{Kind: req.Kind, RequestID: id, CreatedAt: now.Format(time.RFC3339)})
	if err != nil {
		return nil, err
	}

	tmp := filepath.Join(pending, "."+id+".tmp")
	if err := os.WriteFile(tmp, append(payload, '\n'), 0o600); err != nil {
		return nil, fmt.Errorf("spool: %w", err)
	}

	if err := os.Rename(tmp, filepath.Join(pending, id+".json")); err != nil {
		os.Remove(tmp)

		return nil, fmt.Errorf("spool: %w", err)
	}

	if err := os.WriteFile(lastFile, []byte(now.Format(time.RFC3339)+"\n"), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "pro issue: spool last: %s\n", err)
	}

	return &ProIssueAnswer{Code: http.StatusAccepted, Status: ProIssueStatusQueued, Kind: req.Kind,
		Message: "queued for the ministry; the key shows up within seconds"}, nil
}

// revoke queues a switch-off of one partner key. No interval and no "one
// pending" rule: a switch-off must not wait behind a key request. The file
// is named after the good id, so asking twice changes nothing (202 again).
func (s *SpoolProIssuer) revoke(req ProIssueRequest) (*ProIssueAnswer, error) {
	good := strings.TrimSpace(req.GoodID)
	if good == "" || !spoolGoodRe.MatchString(good) {
		return nil, errors.New("spool: bad good id")
	}

	id := "rev-" + good
	now := s.now().UTC()
	pending := filepath.Join(s.Dir, "pending")

	if err := os.MkdirAll(pending, 0o700); err != nil {
		return nil, fmt.Errorf("spool: %w", err)
	}

	queued := &ProIssueAnswer{Code: http.StatusAccepted, Status: ProIssueStatusQueued,
		Message: "switch-off queued for the ministry; the key goes within seconds"}

	if _, err := os.Stat(filepath.Join(pending, id+".json")); err == nil {
		return queued, nil
	}

	payload, err := json.Marshal(spoolRequest{Action: ProIssueActionRevoke, GoodID: good, RequestID: id, CreatedAt: now.Format(time.RFC3339)})
	if err != nil {
		return nil, err
	}

	tmp := filepath.Join(pending, "."+id+".tmp")
	if err := os.WriteFile(tmp, append(payload, '\n'), 0o600); err != nil {
		return nil, fmt.Errorf("spool: %w", err)
	}

	if err := os.Rename(tmp, filepath.Join(pending, id+".json")); err != nil {
		os.Remove(tmp)

		return nil, fmt.Errorf("spool: %w", err)
	}

	return queued, nil
}
