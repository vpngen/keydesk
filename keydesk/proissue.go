package keydesk

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/vpngen/keydesk/keydesk/storage"
	jwtsvc "github.com/vpngen/keydesk/pkg/jwt"
)

// A new PRO key straight from the keydesk (PRO_STATE_TRIAL.md 10):
//
//	POST /pro/network-keys   {"kind":"basic|unlim"}
//
// The keydesk process never holds a credential for the ministry. It asks the
// node's issuer helper (cmd/keydesk-issuer) over a unix socket; the helper
// knows which brigade is calling from the connecting unix user, talks to the
// ministry over SSH with the node's key, and hands the ministry's answer back
// unchanged. The ministry decides (state, limits, cap, the partner call); this
// handler only refuses early what it can see itself (PRO off, PRO not active,
// the cap of the kind in trial and in paid, bad kind) and passes the
// ministry's JSON through with its HTTP-like code.

const (
	// ProIssuerSocketEnv - where the helper listens; DefaultProIssuerSocket when unset.
	ProIssuerSocketEnv       = "PRO_ISSUER_SOCKET"
	DefaultProIssuerSocket   = "/run/vgkeydesk-issuer/sock"
	proIssueTimeout          = 40 * time.Second // the helper's own SSH timeout is shorter
	proIssueBodyMax          = 1024
	proIssueAnswerMax        = 64 * 1024
	ProIssueStatusIssuerOff  = "issuer_off"  // 503: no helper on this node, use the bot instead
	ProIssueStatusNotPro     = "not_pro"     // 403
	ProIssueStatusNotPaid    = "not_paid"    // 409, same word as the ministry's
	ProIssueStatusCapReached = "cap_reached" // 423, same word as the ministry's: the cap of the kind (trial or paid)
	ProIssueStatusBadArgs    = "bad_args"    // 400

	// Caps per kind. Trial (decision 39): a trial may hold this many keys of
	// a kind beyond the included set, free. Paid (Yusup, 2026-12-24): a paid
	// brigade, a VIP upgrade too, holds at most this many keys of a kind in
	// all, the included set counted; the request rate limits went off the same
	// day. The ministry enforces the same caps; the node answers early from
	// the partner list so the web can say so at once.
	ProTrialEnvMaxBasic = "PRO_TRIAL_MAX_BASIC"
	ProTrialEnvMaxUnlim = "PRO_TRIAL_MAX_UNLIM"
	ProPaidEnvMaxBasic  = "PRO_PAID_MAX_BASIC"
	ProPaidEnvMaxUnlim  = "PRO_PAID_MAX_UNLIM"
	ProIncludedKindEnv  = "PRO_INCLUDED_KIND"
	DefaultProTrialMax  = 20
	DefaultProPaidMax   = 200

	ProKeyKindBasic = "basic"
	ProKeyKindUnlim = "unlim"
	// ProKeyKindVIP - a socket key of the partner that is not a PRO product:
	// the key of the VIP subscription itself or a bought VIP key. The
	// brigadier paid the partner for it, so the list shows it (2026-12-25),
	// but it is nobody's PRO key: no cap, no invoice line, no switch-off here.
	ProKeyKindVIP = "vip"
)

// ProIssueRequest is what the keydesk sends to the helper.
type ProIssueRequest struct {
	Kind      string `json:"kind"`
	RequestID string `json:"request_id"`
	// Action "" / issue asks for a new key of Kind; revoke switches the
	// partner key GoodID off (decision 39: the brigadier may deactivate a
	// key from the keydesk, the lived days stay on the invoice).
	Action string `json:"action,omitempty"`
	GoodID string `json:"good_id,omitempty"`
}

// Actions of a ProIssueRequest.
const (
	ProIssueActionIssue  = "issue"
	ProIssueActionRevoke = "revoke"
)

// ProIssueAnswer is the ministry's answer (cmd/prokey), passed through to the web.
type ProIssueAnswer struct {
	Code      int    `json:"code"`
	Status    string `json:"status"`
	Message   string `json:"message,omitempty"`
	BrigadeID string `json:"brigade_id,omitempty"`
	Kind      string `json:"kind,omitempty"`
	KeyName   string `json:"key_name,omitempty"`
	Stored    bool   `json:"stored,omitempty"`
	Active    int    `json:"active,omitempty"`
	Until     string `json:"until,omitempty"`
	Max       int    `json:"max,omitempty"` // cap_reached: the cap of the kind (extra keys in trial, all keys in paid)
}

// ProKeyCaps - how many keys of each kind a brigade may hold: in trial beyond
// the included set (the included keys are of IncludedKind and do not count),
// in paid in all.
type ProKeyCaps struct {
	Basic        int // trial, beyond the included set
	Unlim        int
	PaidBasic    int // paid, in all
	PaidUnlim    int
	Included     int
	IncludedKind string
}

// ProKeyCapsFromEnv reads PRO_TRIAL_MAX_BASIC / PRO_TRIAL_MAX_UNLIM (default
// DefaultProTrialMax, 0 closes the kind in trial), PRO_PAID_MAX_BASIC /
// PRO_PAID_MAX_UNLIM (default DefaultProPaidMax), PRO_INCLUDED_KEYS and
// PRO_INCLUDED_KIND (default 3 Unlim), the same knobs the ministry reads.
func ProKeyCapsFromEnv(getenv func(string) string) ProKeyCaps {
	caps := ProKeyCaps{Basic: DefaultProTrialMax, Unlim: DefaultProTrialMax, PaidBasic: DefaultProPaidMax, PaidUnlim: DefaultProPaidMax,
		Included: DefaultProPrices().IncludedKeys, IncludedKind: ProKeyKindUnlim}

	read := func(name string, dst *int, max int) {
		if v, err := strconv.Atoi(strings.TrimSpace(getenv(name))); err == nil && v >= 0 && v <= max {
			*dst = v
		}
	}

	read(ProTrialEnvMaxBasic, &caps.Basic, 10000)
	read(ProTrialEnvMaxUnlim, &caps.Unlim, 10000)
	read(ProPaidEnvMaxBasic, &caps.PaidBasic, 100000)
	read(ProPaidEnvMaxUnlim, &caps.PaidUnlim, 100000)
	read(ProPriceEnvIncludedKeys, &caps.Included, 1000)

	if k := strings.ToLower(strings.TrimSpace(getenv(ProIncludedKindEnv))); k == ProKeyKindBasic || k == ProKeyKindUnlim {
		caps.IncludedKind = k
	}

	return caps
}

// Max is the trial cap of a kind (extra keys beyond the included set).
func (c ProKeyCaps) Max(kind string) int {
	if kind == ProKeyKindUnlim {
		return c.Unlim
	}

	return c.Basic
}

// PaidMax is the paid cap of a kind (all keys of the kind).
func (c ProKeyCaps) PaidMax(kind string) int {
	if kind == ProKeyKindUnlim {
		return c.PaidUnlim
	}

	return c.PaidBasic
}

// Extra counts the brigade's keys of the kind beyond the included set, and
// all its keys of the kind.
func (c ProKeyCaps) Extra(kind string, keys []SocketKey) (extra, active int) {
	for _, k := range keys {
		if k.Kind == kind {
			active++
		}
	}

	extra = active
	if kind == c.IncludedKind {
		extra -= c.Included
	}

	if extra < 0 {
		extra = 0
	}

	return extra, active
}

// ProIssuer asks for a key; the production one is the unix socket of the helper.
type ProIssuer interface {
	Issue(ctx context.Context, req ProIssueRequest) (*ProIssueAnswer, error)
}

// SocketProIssuer talks to cmd/keydesk-issuer: one JSON line in, one JSON answer out.
type SocketProIssuer struct {
	Path    string
	Timeout time.Duration
}

// NewSocketProIssuer reads the socket path from the env (getenv), default DefaultProIssuerSocket.
func NewSocketProIssuer(getenv func(string) string) *SocketProIssuer {
	path := strings.TrimSpace(getenv(ProIssuerSocketEnv))
	if path == "" {
		path = DefaultProIssuerSocket
	}

	return &SocketProIssuer{Path: path, Timeout: proIssueTimeout}
}

// Issue sends the request and decodes the answer.
func (s *SocketProIssuer) Issue(ctx context.Context, req ProIssueRequest) (*ProIssueAnswer, error) {
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = proIssueTimeout
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var d net.Dialer

	conn, err := d.DialContext(ctx, "unix", s.Path)
	if err != nil {
		return nil, fmt.Errorf("issuer socket: %w", err)
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("issuer request: %w", err)
	}

	if _, err := conn.Write(append(payload, '\n')); err != nil {
		return nil, fmt.Errorf("issuer write: %w", err)
	}

	if uc, ok := conn.(*net.UnixConn); ok {
		_ = uc.CloseWrite()
	}

	var answer ProIssueAnswer
	if err := json.NewDecoder(bufio.NewReader(&limitedReader{r: conn, n: proIssueAnswerMax})).Decode(&answer); err != nil {
		return nil, fmt.Errorf("issuer answer: %w", err)
	}

	return &answer, nil
}

type limitedReader struct {
	r interface{ Read([]byte) (int, error) }
	n int
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		return 0, fmt.Errorf("issuer answer too long")
	}

	if len(p) > l.n {
		p = p[:l.n]
	}

	n, err := l.r.Read(p)
	l.n -= n

	return n, err
}

type proIssueBody struct {
	Kind string `json:"kind"`
}

// spoolIDRe - what a request id may look like on disk and in the journal.
var spoolIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func writeProIssueAnswer(w http.ResponseWriter, code int, answer ProIssueAnswer) {
	if answer.Code == 0 {
		answer.Code = code
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)

	if err := json.NewEncoder(w).Encode(answer); err != nil {
		fmt.Fprintf(os.Stderr, "pro issue: encode: %s\n", err)
	}
}

// ProIssueHandler serves POST SocketKeysPath: bearer, PRO paid, kind, then
// the issuer (spool or helper); the answer's code becomes the HTTP status and
// its JSON is the body: 202 queued from the spool, the ministry's own codes
// from the helper. A nil issuer or an unreachable helper is 503 issuer_off,
// the web falls back to the bot. On a 200 the key cache is dropped so the
// next list shows the new key as soon as the partner lists it.
func ProIssueHandler(src *SocketKeysSource, authorizer jwtsvc.KeydeskTokenAuthorizer, status func() storage.ProStatus, issuer ProIssuer, caps ProKeyCaps) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)

			return
		}

		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			http.Error(w, "missing bearer", http.StatusUnauthorized)

			return
		}

		if _, err := authorizer.Validate(strings.TrimPrefix(auth, "Bearer ")); err != nil {
			http.Error(w, "invalid token", http.StatusUnauthorized)

			return
		}

		current := status()

		switch {
		case !current.Active:
			writeProIssueAnswer(w, http.StatusForbidden, ProIssueAnswer{Status: ProIssueStatusNotPro, Message: "PRO keys are a PRO feature"})

			return
		case current.State != storage.ProStatePaid && current.State != storage.ProStateTrial:
			writeProIssueAnswer(w, http.StatusConflict, ProIssueAnswer{Status: ProIssueStatusNotPaid, Message: "extra keys come with an active PRO; this one is " + current.State})

			return
		}

		var body proIssueBody
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, proIssueBodyMax)).Decode(&body); err != nil {
			writeProIssueAnswer(w, http.StatusBadRequest, ProIssueAnswer{Status: ProIssueStatusBadArgs, Message: "json body with kind required"})

			return
		}

		kind := strings.ToLower(strings.TrimSpace(body.Kind))
		if kind != ProKeyKindBasic && kind != ProKeyKindUnlim {
			writeProIssueAnswer(w, http.StatusBadRequest, ProIssueAnswer{Status: ProIssueStatusBadArgs, Message: "kind must be basic or unlim"})

			return
		}

		// The cap of the kind, counted on the partner list the node has (the
		// ministry counts again). Trial (decision 39): extra keys are free
		// within the trial cap. Paid: all keys of the kind within the paid cap.
		if src != nil {
			if keys, err := src.Keys(r.Context()); err != nil {
				fmt.Fprintf(os.Stderr, "pro issue: cap: keys: %s\n", err)
			} else if current.State == storage.ProStateTrial {
				if extra, active := caps.Extra(kind, keys); extra >= caps.Max(kind) {
					writeProIssueAnswer(w, http.StatusLocked, ProIssueAnswer{Status: ProIssueStatusCapReached, Kind: kind, Active: active, Max: caps.Max(kind),
						Message: fmt.Sprintf("a trial may hold %d extra %s keys, this brigade has %d", caps.Max(kind), kind, extra)})

					return
				}
			} else if _, active := caps.Extra(kind, keys); active >= caps.PaidMax(kind) {
				writeProIssueAnswer(w, http.StatusLocked, ProIssueAnswer{Status: ProIssueStatusCapReached, Kind: kind, Active: active, Max: caps.PaidMax(kind),
					Message: fmt.Sprintf("a paid brigade may hold %d %s keys, this brigade has %d", caps.PaidMax(kind), kind, active)})

				return
			}
		}

		if issuer == nil {
			writeProIssueAnswer(w, http.StatusServiceUnavailable, ProIssueAnswer{Status: ProIssueStatusIssuerOff, Message: "no key issuer on this node"})

			return
		}

		answer, err := issuer.Issue(r.Context(), ProIssueRequest{Kind: kind, RequestID: uuid.New().String()})
		if err != nil {
			fmt.Fprintf(os.Stderr, "pro issue: %s\n", err)
			writeProIssueAnswer(w, http.StatusServiceUnavailable, ProIssueAnswer{Status: ProIssueStatusIssuerOff, Message: "key issuer unavailable"})

			return
		}

		code := answer.Code
		if code < 100 || code > 599 {
			code = http.StatusBadGateway
		}

		if code == http.StatusOK && src != nil {
			src.Forget()
		}

		writeProIssueAnswer(w, code, *answer)
	})
}

// ProIssueMiddleware routes POST SocketKeysPath to h (mount it outside
// SocketKeysMiddleware) and everything else on.
func ProIssueMiddleware(h http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == SocketKeysPath {
				h.ServeHTTP(w, r)

				return
			}

			next.ServeHTTP(w, r)
		})
	}
}
