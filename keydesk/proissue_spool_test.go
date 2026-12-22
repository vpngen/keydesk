package keydesk

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSpoolProIssuer(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	s := &SpoolProIssuer{Dir: filepath.Join(dir, ProIssueSpoolDirName), Interval: 10 * time.Minute, now: func() time.Time { return now }}

	a, err := s.Issue(context.Background(), ProIssueRequest{Kind: "unlim", RequestID: "r-1"})
	if err != nil || a.Code != 202 || a.Status != ProIssueStatusQueued {
		t.Fatalf("queue: %+v %v", a, err)
	}

	raw, err := os.ReadFile(filepath.Join(s.Dir, "pending", "r-1.json"))
	if err != nil {
		t.Fatal(err)
	}

	var req spoolRequest
	if err := json.Unmarshal(raw, &req); err != nil || req.Kind != "unlim" || req.RequestID != "r-1" || req.CreatedAt != "2026-12-21T15:00:00Z" {
		t.Fatalf("file: %s %v", raw, err)
	}

	// a second click while the first waits: refused, nothing written
	if a, err := s.Issue(context.Background(), ProIssueRequest{Kind: "basic", RequestID: "r-2"}); err != nil || a.Code != 429 || a.Status != ProIssueStatusPending {
		t.Fatalf("pending: %+v %v", a, err)
	}

	// collected (the collector moves the file away): still inside the interval
	os.Rename(filepath.Join(s.Dir, "pending", "r-1.json"), filepath.Join(dir, "taken-r-1.json"))

	if a, err := s.Issue(context.Background(), ProIssueRequest{Kind: "basic", RequestID: "r-2"}); err != nil || a.Code != 429 || a.Status != ProIssueStatusTooSoon || a.Until != "2026-12-21T15:10:00Z" {
		t.Fatalf("interval: %+v %v", a, err)
	}

	now = now.Add(11 * time.Minute)

	if a, err := s.Issue(context.Background(), ProIssueRequest{Kind: "basic", RequestID: "r-2"}); err != nil || a.Code != 202 {
		t.Fatalf("after the interval: %+v %v", a, err)
	}

	if _, err := s.Issue(context.Background(), ProIssueRequest{Kind: "basic", RequestID: "../x"}); err == nil {
		t.Fatal("a bad request id must not touch the disk")
	}

	// the env picker
	if _, ok := NewProIssuerFromEnv(dir, func(string) string { return "" }).(*SpoolProIssuer); !ok {
		t.Fatal("default must be the spool")
	}

	if _, ok := NewProIssuerFromEnv(dir, func(k string) string {
		if k == ProIssuerModeEnv {
			return "socket"
		}

		return ""
	}).(*SocketProIssuer); !ok {
		t.Fatal("socket mode")
	}

	if NewProIssuerFromEnv(dir, func(k string) string { return "off" }) != nil {
		t.Fatal("off mode must be nil")
	}
}

// A switch-off (decision 39) is queued at once: no interval, no "one pending"
// rule, the file named after the good id so a repeat changes nothing.
func TestSpoolProIssuerRevoke(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	s := NewSpoolProIssuer(dir, func(string) string { return "" })
	s.now = func() time.Time { return time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC) }

	if a, err := s.Issue(context.Background(), ProIssueRequest{Kind: "unlim", RequestID: "r-1"}); err != nil || a.Code != 202 {
		t.Fatalf("issue: %+v %v", a, err)
	}

	a, err := s.Issue(context.Background(), ProIssueRequest{Action: ProIssueActionRevoke, GoodID: "good-7"})
	if err != nil || a.Code != 202 || a.Status != ProIssueStatusQueued {
		t.Fatalf("revoke behind a pending issue: %+v %v", a, err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, ProIssueSpoolDirName, "pending", "rev-good-7.json"))
	if err != nil {
		t.Fatal(err)
	}

	var req spoolRequest
	if err := json.Unmarshal(raw, &req); err != nil || req.Action != ProIssueActionRevoke || req.GoodID != "good-7" || req.RequestID != "rev-good-7" || req.CreatedAt != "2026-12-22T15:00:00Z" {
		t.Fatalf("spooled %s: %+v %v", raw, req, err)
	}

	if a, err := s.Issue(context.Background(), ProIssueRequest{Action: ProIssueActionRevoke, GoodID: "good-7"}); err != nil || a.Code != 202 {
		t.Fatalf("repeat: %+v %v", a, err)
	}

	for _, bad := range []string{"", "../x", "a b", strings.Repeat("g", 61)} {
		if _, err := s.Issue(context.Background(), ProIssueRequest{Action: ProIssueActionRevoke, GoodID: bad}); err == nil {
			t.Fatalf("good id %q accepted", bad)
		}
	}
}
