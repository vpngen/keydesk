package keydesk

import (
	"encoding/base64"
	"encoding/json"
	"github.com/vpngen/keydesk/keydesk/storage"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	jwtsvc "github.com/vpngen/keydesk/pkg/jwt"
)

// The node asks the partner with a keydesk-shaped token, keeps the PRO goods
// of its own user, labels them by product, and serves them to a valid bearer only.
func TestSocketKeys(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	subject := "cd786657-0ba6-4ca8-bca9-4040b6788228"

	partner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("partner method %s", r.Method)
		}

		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		parts := strings.Split(tok, ".")
		if len(parts) != 3 {
			t.Fatalf("no bearer to the partner: %q", tok)
		}

		payload, _ := base64.RawURLEncoding.DecodeString(parts[1])

		var claims map[string]any
		json.Unmarshal(payload, &claims)

		if claims["iss"] != "keydesk" || claims["sub"] != subject || claims["vip"] != true {
			t.Errorf("partner token claims: %v", claims)
		}

		w.Write([]byte(`{"result":"success","data":[
		 {"user_id":"` + subject + `","good_id":"k1","good_content":"https://s3/g19n.html?search=aaa","good_expiry_datetime":"2027-01-18T15:52:41Z","product_id":"6483DAC0-72A3-43B5-9E9B-85E55ED19BDB","product_provider":"Debit"},
		 {"user_id":"` + subject + `","good_id":"k2","good_content":"https://s3/g19n.html?search=bbb","product_id":"ad5de1de-b48f-474a-9987-7bb567f38418","product_provider":"Gatepay"},
		 {"user_id":"` + subject + `","good_id":"v1","good_content":"https://s3/g19n.html?search=vip","product_id":"fafe1be0-79c8-4c1c-8351-a4c3947e5e50","product_provider":"Tribute"},
		 {"user_id":"00000000-0000-4000-8000-000000000009","good_id":"o1","good_content":"x","product_id":"6483dac0-72a3-43b5-9e9b-85e55ed19bdb"}]}`))
	}))
	defer partner.Close()

	opts := jwtsvc.KeydeskTokenOptions{Issuer: "keydesk", Subject: subject, Audience: []string{"keydesk", "socket"},
		SigningMethod: jwt.SigningMethodHS256, VipURL: "vip.example"}
	issuer := jwtsvc.NewKeydeskTokenIssuer(secret, "random", opts)
	authorizer := jwtsvc.NewKeydeskTokenAuthorizer(secret, opts)

	t.Setenv("PRO_PRODUCT_BASIC", "")
	t.Setenv("PRO_PRODUCT_UNLIM", "")

	products := ProKeyProductsFromEnv()
	if products["6483dac0-72a3-43b5-9e9b-85e55ed19bdb"] != "basic" || products["ad5de1de-b48f-474a-9987-7bb567f38418"] != "unlim" {
		t.Fatalf("default products: %v", products)
	}

	proOn := true
	src := NewSocketKeysSource(issuer, products, partner.URL, partner.Client())
	h := SocketKeysMiddleware(SocketKeysHandler(src, authorizer, func() bool { return proOn }, nil))(http.NotFoundHandler())

	browserToken, err := issuer.Sign(issuer.CreateToken(time.Minute, false))
	if err != nil {
		t.Fatal(err)
	}

	get := func(bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, SocketKeysPath, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		return rec
	}

	if rec := get(""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no bearer: %d", rec.Code)
	}

	if rec := get("not.a.token"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad bearer: %d", rec.Code)
	}

	rec := get(browserToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}

	var answ socketKeysAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &answ); err != nil {
		t.Fatal(err)
	}

	// the VIP subscription's own key comes back as kind vip, in the partner's order
	if len(answ.Keys) != 3 || answ.Keys[0].ID != "k1" || answ.Keys[0].Kind != "basic" || answ.Keys[0].ExpiresAt != "2027-01-18T15:52:41Z" ||
		answ.Keys[1].ID != "k2" || answ.Keys[1].Kind != "unlim" || answ.Keys[1].Content != "https://s3/g19n.html?search=bbb" ||
		answ.Keys[2].ID != "v1" || answ.Keys[2].Kind != ProKeyKindVIP || answ.Keys[2].ProductID != "fafe1be0-79c8-4c1c-8351-a4c3947e5e50" || answ.Keys[2].Content != "https://s3/g19n.html?search=vip" {
		t.Fatalf("keys: %+v", answ.Keys)
	}

	// other paths are not ours
	req := httptest.NewRequest(http.MethodGet, "/user", nil)
	other := httptest.NewRecorder()
	h.ServeHTTP(other, req)

	if other.Code != http.StatusNotFound {
		t.Fatalf("other path: %d", other.Code)
	}

	// PRO off: forbidden
	proOn = false
	if rec := get(browserToken); rec.Code != http.StatusForbidden {
		t.Fatalf("PRO off: %d", rec.Code)
	}

	// the env overrides the catalogue
	t.Setenv("PRO_PRODUCT_BASIC", " A1 , b2 ")
	if p := ProKeyProductsFromEnv(); p["a1"] != "basic" || p["b2"] != "basic" || p["6483dac0-72a3-43b5-9e9b-85e55ed19bdb"] != "" || p["ad5de1de-b48f-474a-9987-7bb567f38418"] != "unlim" {
		t.Fatalf("env products: %v", p)
	}
}

type fakeNetworkMeta struct {
	labels map[string]storage.ProNetworkKeyMeta
}

func (f *fakeNetworkMeta) ProNetworkKeysMeta() (map[string]storage.ProNetworkKeyMeta, error) {
	return f.labels, nil
}

func (f *fakeNetworkMeta) UpdateProNetworkKeyMeta(id string, upd storage.NetworkKeyMetaUpdate) error {
	m := f.labels[id]
	if upd.Label != nil {
		m.Label = *upd.Label
	}
	if upd.SoldFor != nil {
		m.SoldFor = *upd.SoldFor
	}
	if upd.Kind != nil {
		m.Kind = *upd.Kind
	}
	if upd.ExpiresAt != nil {
		m.ExpiresAt = *upd.ExpiresAt
	}
	if upd.RevokeRequestedAt != nil {
		m.RevokeRequestedAt = *upd.RevokeRequestedAt
	}
	if m == (storage.ProNetworkKeyMeta{}) {
		delete(f.labels, id)
	} else {
		f.labels[id] = m
	}
	return nil
}

// PATCH /pro/network-keys/{id} names one of the brigade's keys; GET returns
// the label; foreign ids, long labels and bodies without a label are refused.
func TestSocketKeysRename(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	subject := "cd786657-0ba6-4ca8-bca9-4040b6788228"

	partner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"result":"success","data":[
		 {"user_id":"` + subject + `","good_id":"k1","good_content":"https://s3/g19n.html?search=aaa","product_id":"6483dac0-72a3-43b5-9e9b-85e55ed19bdb"},
		 {"user_id":"` + subject + `","good_id":"v1","good_content":"https://s3/g19n.html?search=vip","product_id":"15fdbb90-c1eb-4722-b95b-123d26cdebc7"}]}`))
	}))
	defer partner.Close()

	opts := jwtsvc.KeydeskTokenOptions{Issuer: "keydesk", Subject: subject, Audience: []string{"keydesk", "socket"},
		SigningMethod: jwt.SigningMethodHS256, VipURL: "vip.example"}
	issuer := jwtsvc.NewKeydeskTokenIssuer(secret, "random", opts)
	authorizer := jwtsvc.NewKeydeskTokenAuthorizer(secret, opts)

	t.Setenv("PRO_PRODUCT_BASIC", "")
	t.Setenv("PRO_PRODUCT_UNLIM", "")

	meta := &fakeNetworkMeta{labels: map[string]storage.ProNetworkKeyMeta{}}
	src := NewSocketKeysSource(issuer, ProKeyProductsFromEnv(), partner.URL, partner.Client())
	h := SocketKeysMiddleware(SocketKeysHandler(src, authorizer, func() bool { return true }, meta))(http.NotFoundHandler())

	token, err := issuer.Sign(issuer.CreateToken(time.Minute, false))
	if err != nil {
		t.Fatal(err)
	}

	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := call(http.MethodPatch, SocketKeysPath+"/k1", `{"label":"  Офис, роутер "}`); rec.Code != http.StatusOK {
		t.Fatalf("rename: %d %s", rec.Code, rec.Body)
	}
	if meta.labels["k1"].Label != "Офис, роутер" {
		t.Fatalf("label stored: %+v", meta.labels)
	}

	rec := call(http.MethodGet, SocketKeysPath, "")
	var answer socketKeysAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil || len(answer.Keys) != 2 || answer.Keys[0].Label != "Офис, роутер" || answer.Keys[1].Kind != ProKeyKindVIP {
		t.Fatalf("GET with label: %d %s (%v)", rec.Code, rec.Body, err)
	}

	if rec := call(http.MethodPatch, SocketKeysPath+"/nope", `{"label":"x"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("foreign id: %d", rec.Code)
	}
	// a vip key is the partner's: read-only, no label and no price here
	if rec := call(http.MethodPatch, SocketKeysPath+"/v1", `{"label":"x"}`); rec.Code != http.StatusConflict || len(meta.labels) != 1 {
		t.Fatalf("vip key annotated: %d %+v", rec.Code, meta.labels)
	}
	if rec := call(http.MethodPatch, SocketKeysPath+"/k1", `{"note":"x"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("no label: %d", rec.Code)
	}
	if rec := call(http.MethodPatch, SocketKeysPath+"/k1", `{"label":"`+strings.Repeat("я", 61)+`"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("long label: %d", rec.Code)
	}
	// Sale price: stored next to the label, returned by GET, range-checked.
	if rec := call(http.MethodPatch, SocketKeysPath+"/k1", `{"sold_for_cents":500}`); rec.Code != http.StatusOK || meta.labels["k1"].SoldFor != 500 || meta.labels["k1"].Label != "Офис, роутер" {
		t.Fatalf("sold: %d %s %+v", rec.Code, rec.Body, meta.labels)
	}
	rec = call(http.MethodGet, SocketKeysPath, "")
	answer = socketKeysAnswer{}
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil || answer.Keys[0].SoldFor != 500 || answer.Keys[0].Label != "Офис, роутер" {
		t.Fatalf("GET with sold: %d %s (%v)", rec.Code, rec.Body, err)
	}
	if rec := call(http.MethodPatch, SocketKeysPath+"/k1", `{"sold_for_cents":-1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("negative sold: %d", rec.Code)
	}
	if rec := call(http.MethodPatch, SocketKeysPath+"/k1", `{"label":"","sold_for_cents":0}`); rec.Code != http.StatusOK || len(meta.labels) != 0 {
		t.Fatalf("clear: %d %+v", rec.Code, meta.labels)
	}
	// Without a meta store PATCH is not routed to a write.
	h2 := SocketKeysMiddleware(SocketKeysHandler(src, authorizer, func() bool { return true }, nil))(http.NotFoundHandler())
	req := httptest.NewRequest(http.MethodPatch, SocketKeysPath+"/k1", strings.NewReader(`{"label":"x"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, req)
	if rec2.Code != http.StatusMethodNotAllowed {
		t.Fatalf("nil meta PATCH: %d", rec2.Code)
	}
}

// A brigade bound to another billing user (proon -user, ministry billinguser):
// the node asks the partner with that user as the token's sub and keeps that
// user's goods, not the ones of its own obfuscated id.
func TestSocketKeysBoundUser(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	own := "cd786657-0ba6-4ca8-bca9-4040b6788228"
	bound := "994c1e8f-cce6-4a4d-b28c-57943b8822ec"

	var seenSub string
	partner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		parts := strings.Split(tok, ".")
		if len(parts) != 3 {
			t.Fatalf("no bearer to the partner: %q", tok)
		}
		payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims map[string]any
		json.Unmarshal(payload, &claims)
		seenSub, _ = claims["sub"].(string)
		w.Write([]byte(`{"result":"success","data":[
		 {"user_id":"` + own + `","good_id":"mine","good_content":"https://s3/g19n.html?search=aaa","product_id":"6483dac0-72a3-43b5-9e9b-85e55ed19bdb"},
		 {"user_id":"` + bound + `","good_id":"theirs","good_content":"https://s3/g19n.html?search=bbb","product_id":"ad5de1de-b48f-474a-9987-7bb567f38418"}]}`))
	}))
	defer partner.Close()

	opts := jwtsvc.KeydeskTokenOptions{Issuer: "keydesk", Subject: own, Audience: []string{"keydesk", "socket"},
		SigningMethod: jwt.SigningMethodHS256, VipURL: "vip.example"}
	issuer := jwtsvc.NewKeydeskTokenIssuer(secret, "random", opts)
	t.Setenv("PRO_PRODUCT_BASIC", "")
	t.Setenv("PRO_PRODUCT_UNLIM", "")

	override := ""
	src := NewSocketKeysSource(issuer, ProKeyProductsFromEnv(), partner.URL, partner.Client()).
		WithSubject(func() string { return override })

	keys, err := src.Keys(t.Context())
	if err != nil || len(keys) != 1 || keys[0].ID != "mine" || seenSub != own {
		t.Fatalf("own id: %+v %v sub %q", keys, err, seenSub)
	}

	override = bound
	src.Forget()

	keys, err = src.Keys(t.Context())
	if err != nil || len(keys) != 1 || keys[0].ID != "theirs" || keys[0].Kind != ProKeyKindUnlim || seenSub != bound {
		t.Fatalf("bound id: %+v %v sub %q", keys, err, seenSub)
	}

	// back to the own id when the override is cleared
	override = ""
	src.Forget()

	if keys, err = src.Keys(t.Context()); err != nil || len(keys) != 1 || keys[0].ID != "mine" || seenSub != own {
		t.Fatalf("cleared: %+v %v sub %q", keys, err, seenSub)
	}
}
