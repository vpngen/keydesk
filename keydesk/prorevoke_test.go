package keydesk

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/vpngen/keydesk/keydesk/storage"
	jwtsvc "github.com/vpngen/keydesk/pkg/jwt"
)

// DELETE /pro/network-keys/{id}: the brigadier's switch-off (decision 39).
// The key must be the brigade's; the request goes to the issuer as a revoke;
// the node remembers the ask in the meta so the estimate keeps the days.
func TestProRevokeHandler(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	subject := "cd786657-0ba6-4ca8-bca9-4040b6788228"
	opts := jwtsvc.KeydeskTokenOptions{Issuer: "keydesk", Subject: subject, Audience: []string{"keydesk", "socket"},
		SigningMethod: jwt.SigningMethodHS256, VipURL: "vip.example"}
	issuer := jwtsvc.NewKeydeskTokenIssuer(secret, "random", opts)
	authorizer := jwtsvc.NewKeydeskTokenAuthorizer(secret, opts)

	token, err := issuer.Sign(issuer.CreateToken(time.Minute, false))
	if err != nil {
		t.Fatal(err)
	}

	fetches := 0
	partner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		w.Write([]byte(`{"result":"success","data":[{"user_id":"` + subject + `","good_id":"good-7","good_content":"https://k/7","good_expiry_datetime":"2027-01-15T00:00:00Z","product_id":"fb920f9a-c967-42dd-a452-7d7f568b4eea"},
		 {"user_id":"` + subject + `","good_id":"good-v","good_content":"https://k/v","product_id":"b24a9524-6922-4f55-9456-f63ea33dc57f"}]}`))
	}))
	defer partner.Close()

	t.Setenv("PRO_PRODUCT_BASIC", "")
	t.Setenv("PRO_PRODUCT_UNLIM", "")

	src := NewSocketKeysSource(issuer, ProKeyProductsFromEnv(), partner.URL, partner.Client())
	status := storage.ProStatus{Active: true, State: storage.ProStateTrial}
	fake := &fakeProIssuer{answer: &ProIssueAnswer{Code: 202, Status: ProIssueStatusQueued}}
	meta := &fakeNetworkMeta{labels: map[string]storage.ProNetworkKeyMeta{"good-7": {Label: "Петя"}}}

	h := ProRevokeMiddleware(ProRevokeHandler(src, authorizer, func() storage.ProStatus { return status }, fake, meta))(http.NotFoundHandler())

	call := func(method, path, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		return rec
	}

	// other verbs and paths pass through to the API
	if rec := call(http.MethodGet, SocketKeysPath+"/good-7", token); rec.Code != http.StatusNotFound || rec.Body.String() != "404 page not found\n" {
		t.Fatalf("GET passed to the handler: %d %q", rec.Code, rec.Body.String())
	}

	if rec := call(http.MethodDelete, SocketKeysPath+"/good-7", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no bearer: %d", rec.Code)
	}

	if rec := call(http.MethodDelete, SocketKeysPath+"/good-9", token); rec.Code != http.StatusNotFound || len(fake.got) != 0 {
		t.Fatalf("foreign key: %d, issuer calls %d", rec.Code, len(fake.got))
	}

	if rec := call(http.MethodDelete, SocketKeysPath+"/../x", token); rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
		t.Fatalf("bad id: %d", rec.Code)
	}

	// the partner's VIP key (kind vip): refused with its own word, the issuer never asked, no meta written
	if rec := call(http.MethodDelete, SocketKeysPath+"/good-v", token); rec.Code != http.StatusConflict || len(fake.got) != 0 || !strings.Contains(rec.Body.String(), ProRevokeStatusVIPKey) || meta.labels["good-v"].RevokeRequestedAt != "" {
		t.Fatalf("vip key: %d %s %v", rec.Code, rec.Body.String(), fake.got)
	}

	rec := call(http.MethodDelete, SocketKeysPath+"/good-7", token)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body.String())
	}

	var a ProIssueAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil || a.Status != ProIssueStatusQueued || a.Kind != "unlim" {
		t.Fatalf("answer %s: %v", rec.Body.String(), err)
	}

	if len(fake.got) != 1 || fake.got[0].Action != ProIssueActionRevoke || fake.got[0].GoodID != "good-7" || fake.got[0].RequestID != "rev-good-7" {
		t.Fatalf("issuer got %+v", fake.got)
	}

	m := meta.labels["good-7"]
	if m.Label != "Петя" || m.Kind != "unlim" || m.ExpiresAt != "2027-01-15T00:00:00Z" || m.RevokeRequestedAt == "" {
		t.Fatalf("meta after revoke: %+v", m)
	}

	if _, err := time.Parse(time.RFC3339, m.RevokeRequestedAt); err != nil {
		t.Fatalf("revoke_requested_at %q: %s", m.RevokeRequestedAt, err)
	}

	// the cache was dropped: the next list fetches again and carries the mark
	before := fetches
	list := SocketKeysMiddleware(SocketKeysHandler(src, authorizer, func() bool { return true }, meta))(http.NotFoundHandler())
	req := httptest.NewRequest(http.MethodGet, SocketKeysPath, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	lrec := httptest.NewRecorder()
	list.ServeHTTP(lrec, req)

	if fetches != before+1 || !strings.Contains(lrec.Body.String(), `"revoke_requested_at":"`+m.RevokeRequestedAt+`"`) {
		t.Fatalf("list after revoke (fetches %d -> %d): %s", before, fetches, lrec.Body.String())
	}

	// PRO off: refused before anything else
	status = storage.ProStatus{Active: false, State: storage.ProStateExpired}
	if rec := call(http.MethodDelete, SocketKeysPath+"/good-7", token); rec.Code != http.StatusForbidden {
		t.Fatalf("pro off: %d", rec.Code)
	}
}
