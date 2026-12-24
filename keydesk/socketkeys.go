package keydesk

// PRO socket keys for the keydesk web: the partner's goods of this brigade,
// fetched by the node itself (GET /pro/network-keys) so the browser talks to
// its keydesk only. The node mints the same keydesk-shaped token the browser
// used to send to the partner (iss keydesk, sub = partner user id, aud
// keydesk+socket, vip true) and POSTs the goods list; goods of the PRO key
// products (PRO_PRODUCT_BASIC / PRO_PRODUCT_UNLIM) come back with their kind,
// every other good with a key link (the VIP subscription's own key, bought
// VIP keys) comes back as kind vip: the brigadier paid the partner for those
// and the PRO interface replaces the VIP one where he used to see them
// (2026-12-25). They are read-only here: not counted, not billed, not
// switched off, not annotated. Issuing a key is not here: the keydesk sends
// the brigadier to the bot (prokey verb in the ministry), see
// embassy-tgbot/context/PRO_STATE_TRIAL.md 8.8 and 8.13.

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/vpngen/keydesk/keydesk/storage"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	jwtsvc "github.com/vpngen/keydesk/pkg/jwt"
)

const (
	SocketKeysPath = "/pro/network-keys"

	socketKeysTokenTTL = 2 * time.Minute
	socketKeysTimeout  = 15 * time.Second
	socketKeysCacheTTL = 5 * time.Second // the web polls every 10 s; two tabs share one partner call
	socketKeysMaxBody  = 4 << 20
)

// Known PRO key products of the partner's billing (2026-12-18): the Debit
// pair the ministry issues and the Gatepay pair a brigadier may buy. The env
// overrides them when the catalogue changes.
var (
	DefaultProductBasic = []string{"6483dac0-72a3-43b5-9e9b-85e55ed19bdb", "4a8cd0cc-1749-432e-aa1d-f3f3f73a157c"}
	DefaultProductUnlim = []string{"fb920f9a-c967-42dd-a452-7d7f568b4eea", "ad5de1de-b48f-474a-9987-7bb567f38418"}
)

// ProKeyProducts maps the partner's product ids (lower-cased) to a kind.
type ProKeyProducts map[string]string

// ProKeyProductsFromEnv reads PRO_PRODUCT_BASIC / PRO_PRODUCT_UNLIM (comma
// lists) with the defaults above.
func ProKeyProductsFromEnv() ProKeyProducts {
	out := ProKeyProducts{}

	add := func(raw string, defaults []string, kind string) {
		ids := defaults

		if raw = strings.TrimSpace(raw); raw != "" {
			ids = strings.Split(raw, ",")
		}

		for _, id := range ids {
			if id = strings.ToLower(strings.TrimSpace(id)); id != "" {
				out[id] = kind
			}
		}
	}

	add(os.Getenv("PRO_PRODUCT_BASIC"), DefaultProductBasic, "basic")
	add(os.Getenv("PRO_PRODUCT_UNLIM"), DefaultProductUnlim, "unlim")

	return out
}

// SocketKey is one row of the answer.
type SocketKey struct {
	ID        string `json:"id"`                       // the partner's good_id
	Kind      string `json:"kind"`                     // basic | unlim | vip (ProKeyKindVIP: the partner's, read-only)
	ProductID string `json:"product_id"`               //
	ExpiresAt string `json:"expires_at,omitempty"`     // RFC 3339, when the partner gives one
	Content   string `json:"content"`                  // good_content: the key page link, as the VIP cards get it
	Label     string `json:"label,omitempty"`          // the brigadier's own name, from the node
	SoldFor   int64  `json:"sold_for_cents,omitempty"` // the brigadier's sale price, from the node
	// RevokeRequestedAt - the brigadier switched the key off from the keydesk
	// (RFC 3339); the ministry is revoking it and it leaves the list soon.
	RevokeRequestedAt string `json:"revoke_requested_at,omitempty"`
}

type socketKeysAnswer struct {
	Keys []SocketKey `json:"keys"`
}

type partnerGood struct {
	UserID    string `json:"user_id"`
	GoodID    string `json:"good_id"`
	Content   string `json:"good_content"`
	Expiry    string `json:"good_expiry_datetime"`
	ProductID string `json:"product_id"`
}

type partnerList struct {
	Result string        `json:"result"`
	Data   []partnerGood `json:"data"`
}

// SocketKeysSource fetches the brigade's PRO keys from the partner with a
// short cache.
type SocketKeysSource struct {
	issuer   jwtsvc.KeydeskTokenIssuer
	subject  func() string // override of the partner user id (storage ProStatus.BillingUser); nil or "" = the issuer's
	products ProKeyProducts
	listURL  string // POST target, default https://<vip_url claim>
	http     *http.Client

	mu      sync.Mutex
	cached  []SocketKey
	fetched time.Time
}

// NewSocketKeysSource builds the source; listURL "" means https://<VipURL()>.
func NewSocketKeysSource(issuer jwtsvc.KeydeskTokenIssuer, products ProKeyProducts, listURL string, hc *http.Client) *SocketKeysSource {
	if listURL == "" {
		listURL = issuer.VipURL()
		if !strings.HasPrefix(listURL, "http://") && !strings.HasPrefix(listURL, "https://") {
			listURL = "https://" + listURL
		}
	}

	if hc == nil {
		hc = &http.Client{Timeout: socketKeysTimeout}
	}

	return &SocketKeysSource{issuer: issuer, products: products, listURL: listURL, http: hc}
}

// Forget drops the cache: the next Keys fetches the partner's list again
// (after a key was issued through the ministry).
func (s *SocketKeysSource) Forget() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.fetched = time.Time{}
}

// WithSubject makes the source speak for the partner user the brigade is
// bound to, when the node knows one (proon -user, ministry billinguser): the
// token's sub and the goods filter use it instead of the brigade's own id.
func (s *SocketKeysSource) WithSubject(subject func() string) *SocketKeysSource {
	s.subject = subject

	return s
}

// issuerFor - the issuer and subject of this fetch: the override when set.
func (s *SocketKeysSource) issuerFor() (jwtsvc.KeydeskTokenIssuer, string) {
	if s.subject != nil {
		if sub := strings.TrimSpace(s.subject()); sub != "" && sub != s.issuer.Subject() {
			return s.issuer.WithSubject(sub), sub
		}
	}

	return s.issuer, s.issuer.Subject()
}

// Keys returns the PRO keys of the brigade, from the cache when it is fresh.
func (s *SocketKeysSource) Keys(ctx context.Context) ([]SocketKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cached != nil && time.Since(s.fetched) < socketKeysCacheTTL {
		return s.cached, nil
	}

	keys, err := s.fetch(ctx)
	if err != nil {
		return nil, err
	}

	s.cached, s.fetched = keys, time.Now()

	return keys, nil
}

func (s *SocketKeysSource) fetch(ctx context.Context) ([]SocketKey, error) {
	issuer, subject := s.issuerFor()

	token, err := issuer.Sign(issuer.CreateToken(socketKeysTokenTTL, true))
	if err != nil {
		return nil, fmt.Errorf("sign token: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.listURL, nil)
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := s.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("goods list: %w", err)
	}
	defer resp.Body.Close()

	payload, err := io.ReadAll(io.LimitReader(resp.Body, socketKeysMaxBody))
	if err != nil {
		return nil, fmt.Errorf("goods list: read: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("goods list: HTTP %d", resp.StatusCode)
	}

	var list partnerList
	if err := json.Unmarshal(payload, &list); err != nil {
		return nil, fmt.Errorf("goods list: %w", err)
	}

	if list.Result != "success" {
		return nil, fmt.Errorf("goods list: result %q", list.Result)
	}

	keys := make([]SocketKey, 0, len(list.Data))

	for _, g := range list.Data {
		if g.GoodID == "" || g.Content == "" || (subject != "" && g.UserID != subject) {
			continue
		}

		kind, ok := s.products[strings.ToLower(strings.TrimSpace(g.ProductID))]
		if !ok {
			kind = ProKeyKindVIP
		}

		keys = append(keys, SocketKey{ID: g.GoodID, Kind: kind, ProductID: strings.ToLower(g.ProductID), ExpiresAt: g.Expiry, Content: g.Content})
	}

	return keys, nil
}

// NetworkKeyMetaStore - where the brigadier's names of the PRO network keys
// live (storage.BrigadeStorage in production).
type NetworkKeyMetaStore interface {
	ProNetworkKeysMeta() (map[string]storage.ProNetworkKeyMeta, error)
	UpdateProNetworkKeyMeta(goodID string, upd storage.NetworkKeyMetaUpdate) error
}

// MaxNetworkKeyLabel - label length limit in runes, the same as the web's
// PRO_LIMITS.name for node keys. MaxNetworkKeySoldCents caps the sale price
// (web PRO_LIMITS.sold = 7 digits of euros).
const (
	MaxNetworkKeyLabel     = 60
	MaxNetworkKeySoldCents = 1_000_000_000
)

type networkKeyPatch struct {
	Label        *string `json:"label"`
	SoldForCents *int64  `json:"sold_for_cents"`
}

type networkKeyPatched struct {
	ID           string `json:"id"`
	Label        string `json:"label"`
	SoldForCents int64  `json:"sold_for_cents"`
}

// SocketKeysHandler serves the PRO network keys:
//
//	GET   /pro/network-keys        {"keys":[...]} with the brigadier's labels and prices merged in
//	PATCH /pro/network-keys/{id}   {"label":"...","sold_for_cents":N} annotates one of the brigade's keys
//
// The bearer must be a valid keydesk token (the same check as the swagger
// API) and PRO must be on (proActive). A nil meta store serves GET only.
func SocketKeysHandler(src *SocketKeysSource, authorizer jwtsvc.KeydeskTokenAuthorizer, proActive func() bool, meta NetworkKeyMetaStore) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		patchID := ""
		if rest, ok := strings.CutPrefix(r.URL.Path, SocketKeysPath+"/"); ok {
			patchID = strings.Trim(rest, "/")
		}

		switch {
		case r.Method == http.MethodGet && patchID == "":
		case r.Method == http.MethodPatch && patchID != "" && meta != nil:
		default:
			w.Header().Set("Allow", "GET, PATCH")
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

		if proActive != nil && !proActive() {
			http.Error(w, "socket keys are a PRO feature", http.StatusForbidden)

			return
		}

		keys, err := src.Keys(r.Context())
		if err != nil {
			fmt.Fprintf(os.Stderr, "socket keys: %s\n", err)
			http.Error(w, "partner unavailable", http.StatusBadGateway)

			return
		}

		if patchID != "" {
			renameNetworkKey(w, r, keys, patchID, meta)

			return
		}

		if meta != nil {
			labels, err := meta.ProNetworkKeysMeta()
			if err != nil {
				fmt.Fprintf(os.Stderr, "socket keys: meta: %s\n", err)
			}

			for i := range keys {
				keys[i].Label = labels[keys[i].ID].Label
				keys[i].SoldFor = labels[keys[i].ID].SoldFor
				keys[i].RevokeRequestedAt = labels[keys[i].ID].RevokeRequestedAt
			}
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")

		if err := json.NewEncoder(w).Encode(socketKeysAnswer{Keys: keys}); err != nil {
			fmt.Fprintf(os.Stderr, "socket keys: encode: %s\n", err)
		}
	})
}

// renameNetworkKey stores the label and / or the sale price of one of the
// brigade's keys: the id must be in the partner's current list and be a PRO
// key (a vip key is the partner's, read-only here), the label is trimmed and
// capped at MaxNetworkKeyLabel runes, the price is 0..MaxNetworkKeySoldCents;
// an empty label or a zero price clears the value.
func renameNetworkKey(w http.ResponseWriter, r *http.Request, keys []SocketKey, id string, meta NetworkKeyMetaStore) {
	var key *SocketKey
	for i := range keys {
		if keys[i].ID == id {
			key = &keys[i]

			break
		}
	}

	if key == nil {
		http.Error(w, "no such key", http.StatusNotFound)

		return
	}

	if key.Kind == ProKeyKindVIP {
		http.Error(w, "a VIP key is the partner's, it cannot be annotated here", http.StatusConflict)

		return
	}

	var patch networkKeyPatch
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&patch); err != nil || (patch.Label == nil && patch.SoldForCents == nil) {
		http.Error(w, "label or sold_for_cents required", http.StatusBadRequest)

		return
	}

	upd := storage.NetworkKeyMetaUpdate{}

	if patch.Label != nil {
		label := strings.TrimSpace(*patch.Label)
		if utf8.RuneCountInString(label) > MaxNetworkKeyLabel {
			http.Error(w, "label too long", http.StatusBadRequest)

			return
		}

		upd.Label = &label
	}

	if patch.SoldForCents != nil {
		if *patch.SoldForCents < 0 || *patch.SoldForCents > MaxNetworkKeySoldCents {
			http.Error(w, "sold_for_cents out of range", http.StatusBadRequest)

			return
		}

		upd.SoldFor = patch.SoldForCents
	}

	if err := meta.UpdateProNetworkKeyMeta(id, upd); err != nil {
		fmt.Fprintf(os.Stderr, "socket keys: patch %s: %s\n", id, err)
		http.Error(w, "cannot save", http.StatusInternalServerError)

		return
	}

	all, err := meta.ProNetworkKeysMeta()
	if err != nil {
		fmt.Fprintf(os.Stderr, "socket keys: meta: %s\n", err)
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")

	if err := json.NewEncoder(w).Encode(networkKeyPatched{ID: id, Label: all[id].Label, SoldForCents: all[id].SoldFor}); err != nil {
		fmt.Fprintf(os.Stderr, "socket keys: encode: %s\n", err)
	}
}

// SocketKeysMiddleware routes GET /pro/network-keys to the handler and leaves
// everything else to the swagger API.
func SocketKeysMiddleware(h http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == SocketKeysPath || strings.HasPrefix(r.URL.Path, SocketKeysPath+"/") {
				h.ServeHTTP(w, r)

				return
			}

			next.ServeHTTP(w, r)
		})
	}
}
