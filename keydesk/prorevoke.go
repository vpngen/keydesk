package keydesk

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/vpngen/keydesk/keydesk/storage"
	jwtsvc "github.com/vpngen/keydesk/pkg/jwt"
)

// Switching a PRO network key off from the keydesk (decision 39, Yusup
// 2026-12-22: "the brigadier may deactivate a key; the days it lived stay on
// the invoice"):
//
//	DELETE /pro/network-keys/{id}
//
// The key must be in the partner's current list of the brigade. The request
// travels to the ministry through the same channel as a key request (the
// spool collected through the realm, or the issuer helper); the ministry
// revokes the good at the partner and marks its row, and the key leaves the
// list on the next refresh. The node remembers the ask in the key's meta
// (revoke_requested_at, kind, the partner's expiry), so the list shows the
// key as going and the invoice estimate keeps billing the lived days once
// the partner has dropped it.

const (
	ProRevokeStatusNotFound = "not_found" // 404: not one of the brigade's keys
	ProRevokeStatusVIPKey   = "vip_key"   // 409: the partner's VIP key, not switched off from here
	proRevokeRequestPrefix  = "rev-"
)

// ProRevokeHandler serves DELETE SocketKeysPath/{id}: bearer, PRO active,
// the key, then the issuer; 202 queued from the spool, the ministry's own
// code from the helper. A nil issuer or an unreachable one is 503 issuer_off.
func ProRevokeHandler(src *SocketKeysSource, authorizer jwtsvc.KeydeskTokenAuthorizer, status func() storage.ProStatus, issuer ProIssuer, meta NetworkKeyMetaStore) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			w.Header().Set("Allow", "DELETE")
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)

			return
		}

		id := ""
		if rest, ok := strings.CutPrefix(r.URL.Path, SocketKeysPath+"/"); ok {
			id = strings.Trim(rest, "/")
		}

		if id == "" || !spoolGoodRe.MatchString(id) {
			writeProIssueAnswer(w, http.StatusBadRequest, ProIssueAnswer{Status: ProIssueStatusBadArgs, Message: "key id required"})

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

		if current := status(); !current.Active {
			writeProIssueAnswer(w, http.StatusForbidden, ProIssueAnswer{Status: ProIssueStatusNotPro, Message: "PRO keys are a PRO feature"})

			return
		}

		var key *SocketKey

		if src != nil {
			keys, err := src.Keys(r.Context())
			if err != nil {
				fmt.Fprintf(os.Stderr, "pro revoke: keys: %s\n", err)
				http.Error(w, "partner unavailable", http.StatusBadGateway)

				return
			}

			for i := range keys {
				if keys[i].ID == id {
					key = &keys[i]

					break
				}
			}
		}

		if key == nil {
			writeProIssueAnswer(w, http.StatusNotFound, ProIssueAnswer{Status: ProRevokeStatusNotFound, Message: "no such key of this brigade"})

			return
		}

		// A vip key is the partner's good the brigadier pays the partner for;
		// the ministry would not revoke it either (prokeys ignores non-PRO
		// products), so refuse it here with a clear word.
		if key.Kind == ProKeyKindVIP {
			writeProIssueAnswer(w, http.StatusConflict, ProIssueAnswer{Status: ProRevokeStatusVIPKey, Kind: key.Kind, Message: "a VIP key is the partner's, it is not switched off from the keydesk"})

			return
		}

		if issuer == nil {
			writeProIssueAnswer(w, http.StatusServiceUnavailable, ProIssueAnswer{Status: ProIssueStatusIssuerOff, Message: "no key issuer on this node"})

			return
		}

		answer, err := issuer.Issue(r.Context(), ProIssueRequest{Action: ProIssueActionRevoke, GoodID: id, RequestID: proRevokeRequestPrefix + id})
		if err != nil {
			fmt.Fprintf(os.Stderr, "pro revoke: %s\n", err)
			writeProIssueAnswer(w, http.StatusServiceUnavailable, ProIssueAnswer{Status: ProIssueStatusIssuerOff, Message: "key issuer unavailable"})

			return
		}

		code := answer.Code
		if code < 100 || code > 599 {
			code = http.StatusBadGateway
		}

		if code >= 200 && code < 300 {
			if meta != nil {
				now := time.Now().UTC().Format(time.RFC3339)
				kind, expires := key.Kind, key.ExpiresAt

				if err := meta.UpdateProNetworkKeyMeta(id, storage.NetworkKeyMetaUpdate{Kind: &kind, ExpiresAt: &expires, RevokeRequestedAt: &now}); err != nil {
					fmt.Fprintf(os.Stderr, "pro revoke: meta %s: %s\n", id, err)
				}
			}

			if src != nil {
				src.Forget()
			}
		}

		answer.Kind = key.Kind

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)

		if err := json.NewEncoder(w).Encode(answer); err != nil {
			fmt.Fprintf(os.Stderr, "pro revoke: encode: %s\n", err)
		}
	})
}

// ProRevokeMiddleware routes DELETE SocketKeysPath/{id} to h (mount it
// outside SocketKeysMiddleware) and everything else on.
func ProRevokeMiddleware(h http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, SocketKeysPath+"/") {
				h.ServeHTTP(w, r)

				return
			}

			next.ServeHTTP(w, r)
		})
	}
}
