package keydesk

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/vpngen/keydesk/keydesk/storage"
	jwtsvc "github.com/vpngen/keydesk/pkg/jwt"
)

type fakeProIssuer struct {
	answer *ProIssueAnswer
	err    error
	got    []ProIssueRequest
}

func (f *fakeProIssuer) Issue(_ context.Context, req ProIssueRequest) (*ProIssueAnswer, error) {
	f.got = append(f.got, req)

	return f.answer, f.err
}

func TestProIssueHandler(t *testing.T) {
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

	// a partner that counts list fetches: the cache must be dropped after an issue;
	// goods is what it lists (the trial cap counts them)
	fetches, goods := 0, ""
	partner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		w.Write([]byte(`{"result":"success","data":[` + goods + `]}`))
	}))
	defer partner.Close()

	t.Setenv("PRO_PRODUCT_BASIC", "")
	t.Setenv("PRO_PRODUCT_UNLIM", "")

	src := NewSocketKeysSource(issuer, ProKeyProductsFromEnv(), partner.URL, partner.Client())
	status := storage.ProStatus{Active: true, State: storage.ProStatePaid}
	fake := &fakeProIssuer{answer: &ProIssueAnswer{Code: 200, Status: "issued", Kind: "unlim", KeyName: "VPN_7_1", Stored: true, Active: 4}}

	caps := ProKeyCaps{Basic: 1, Unlim: 20, PaidBasic: 2, PaidUnlim: 200, Included: 3, IncludedKind: ProKeyKindUnlim}
	h := ProIssueMiddleware(ProIssueHandler(src, authorizer, func() storage.ProStatus { return status }, fake, caps))(http.NotFoundHandler())

	call := func(method, bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, SocketKeysPath, strings.NewReader(body))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		return rec
	}

	decode := func(rec *httptest.ResponseRecorder) ProIssueAnswer {
		var a ProIssueAnswer
		if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
			t.Fatalf("answer %q: %s", rec.Body.String(), err)
		}

		return a
	}

	// everything but POST goes on to the next handler
	if rec := call(http.MethodGet, token, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("get must pass through: %d", rec.Code)
	}

	if rec := call(http.MethodPost, "", `{"kind":"unlim"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no bearer: %d", rec.Code)
	}

	if rec := call(http.MethodPost, token, `{"kind":"gold"}`); rec.Code != http.StatusBadRequest || decode(rec).Status != ProIssueStatusBadArgs {
		t.Fatalf("bad kind: %d %s", rec.Code, rec.Body.String())
	}

	if rec := call(http.MethodPost, token, `nope`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad body: %d", rec.Code)
	}

	// trial (decision 39): extras go to the helper while the brigade is under the cap of the kind
	status.State = storage.ProStateTrial
	if rec := call(http.MethodPost, token, `{"kind":"basic"}`); rec.Code != http.StatusOK || len(fake.got) != 1 {
		t.Fatalf("trial basic: %d %s %v", rec.Code, rec.Body.String(), fake.got)
	}

	fake.got = nil

	// one Basic at the partner against a cap of one: refused here with the cap, the helper is never asked;
	// the VIP key next to it is the partner's (kind vip) and counts for nothing
	goods = `{"user_id":"` + subject + `","good_id":"b1","good_content":"x","product_id":"6483dac0-72a3-43b5-9e9b-85e55ed19bdb","product_provider":"Debit"},` +
		`{"user_id":"` + subject + `","good_id":"v1","good_content":"v","product_id":"fafe1be0-79c8-4c1c-8351-a4c3947e5e50","product_provider":"Tribute"}`
	src.Forget()

	rec := call(http.MethodPost, token, `{"kind":"basic"}`)
	if a := decode(rec); rec.Code != http.StatusLocked || a.Status != ProIssueStatusCapReached || a.Max != 1 || a.Active != 1 || a.Kind != ProKeyKindBasic || len(fake.got) != 0 {
		t.Fatalf("trial cap: %d %+v %v", rec.Code, a, fake.got)
	}

	// Unlim: the included three never count, the cap of 20 is far
	if rec := call(http.MethodPost, token, `{"kind":"unlim"}`); rec.Code != http.StatusOK || len(fake.got) != 1 || fake.got[0].Kind != ProKeyKindUnlim {
		t.Fatalf("trial unlim: %d %s %v", rec.Code, rec.Body.String(), fake.got)
	}

	fake.got, goods = nil, ""
	src.Forget()

	// paid (2026-12-24): all keys of the kind count against the paid cap, two Basic here (the VIP key does not count)
	status.State = storage.ProStatePaid
	goods = `{"user_id":"` + subject + `","good_id":"b1","good_content":"x","product_id":"6483dac0-72a3-43b5-9e9b-85e55ed19bdb","product_provider":"Debit"},` +
		`{"user_id":"` + subject + `","good_id":"v1","good_content":"v","product_id":"15fdbb90-c1eb-4722-b95b-123d26cdebc7","product_provider":"Gatepay"},` +
		`{"user_id":"` + subject + `","good_id":"b2","good_content":"y","product_id":"6483dac0-72a3-43b5-9e9b-85e55ed19bdb","product_provider":"Debit"}`
	src.Forget()

	rec = call(http.MethodPost, token, `{"kind":"basic"}`)
	if a := decode(rec); rec.Code != http.StatusLocked || a.Status != ProIssueStatusCapReached || a.Max != 2 || a.Active != 2 || a.Kind != ProKeyKindBasic || len(fake.got) != 0 || !strings.Contains(a.Message, "paid brigade") {
		t.Fatalf("paid cap: %d %+v %v", rec.Code, a, fake.got)
	}

	// Unlim is far from its paid cap: through to the helper
	if rec := call(http.MethodPost, token, `{"kind":"unlim"}`); rec.Code != http.StatusOK || len(fake.got) != 1 || fake.got[0].Kind != ProKeyKindUnlim {
		t.Fatalf("paid unlim: %d %s %v", rec.Code, rec.Body.String(), fake.got)
	}

	fake.got, goods = nil, ""
	src.Forget()

	// an ended PRO: refused here
	status.State = "expired"
	if rec := call(http.MethodPost, token, `{"kind":"basic"}`); rec.Code != http.StatusConflict || decode(rec).Status != ProIssueStatusNotPaid || len(fake.got) != 0 {
		t.Fatalf("expired: %d %s %v", rec.Code, rec.Body.String(), fake.got)
	}

	status.Active = false
	if rec := call(http.MethodPost, token, `{"kind":"basic"}`); rec.Code != http.StatusForbidden || decode(rec).Status != ProIssueStatusNotPro {
		t.Fatalf("not pro: %d %s", rec.Code, rec.Body.String())
	}

	status = storage.ProStatus{Active: true, State: storage.ProStatePaid}

	// warm the cache, issue, the next list fetches again
	fetches = 0
	if _, err := src.Keys(context.Background()); err != nil {
		t.Fatal(err)
	}

	rec = call(http.MethodPost, token, `{"kind":"UNLIM"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("issue: %d %s", rec.Code, rec.Body.String())
	}

	if a := decode(rec); a.Status != "issued" || a.KeyName != "VPN_7_1" || !a.Stored || a.Active != 4 || a.Code != 200 {
		t.Fatalf("pass-through: %+v", a)
	}

	if len(fake.got) != 1 || fake.got[0].Kind != "unlim" || fake.got[0].RequestID == "" {
		t.Fatalf("request to the helper: %+v", fake.got)
	}

	if _, err := src.Keys(context.Background()); err != nil {
		t.Fatal(err)
	}

	if fetches != 2 {
		t.Fatalf("cache must be dropped after an issue, fetches = %d", fetches)
	}

	// the ministry's refusals keep their code and status
	fake.answer = &ProIssueAnswer{Code: 429, Status: "rate_limited", Until: "2026-12-22T10:00:00Z", Message: "too many"}
	if rec := call(http.MethodPost, token, `{"kind":"basic"}`); rec.Code != http.StatusTooManyRequests || decode(rec).Until == "" {
		t.Fatalf("rate limited: %d %s", rec.Code, rec.Body.String())
	}

	fake.answer = &ProIssueAnswer{Code: 7, Status: "weird"}
	if rec := call(http.MethodPost, token, `{"kind":"basic"}`); rec.Code != http.StatusBadGateway {
		t.Fatalf("odd code: %d", rec.Code)
	}

	// no helper: 503 issuer_off, the web falls back to the bot
	fake.answer, fake.err = nil, errors.New("dial unix: no such file")
	if rec := call(http.MethodPost, token, `{"kind":"basic"}`); rec.Code != http.StatusServiceUnavailable || decode(rec).Status != ProIssueStatusIssuerOff {
		t.Fatalf("helper down: %d %s", rec.Code, rec.Body.String())
	}

	hNil := ProIssueMiddleware(ProIssueHandler(src, authorizer, func() storage.ProStatus { return status }, nil, caps))(http.NotFoundHandler())
	req := httptest.NewRequest(http.MethodPost, SocketKeysPath, strings.NewReader(`{"kind":"basic"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	recNil := httptest.NewRecorder()
	hNil.ServeHTTP(recNil, req)

	if recNil.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil issuer: %d", recNil.Code)
	}
}

// The socket client against a tiny helper look-alike: one JSON line in, one answer out.
func TestSocketProIssuer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sock")

	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}

			go func() {
				defer conn.Close()

				line, _ := bufio.NewReader(conn).ReadString('\n')

				var req ProIssueRequest
				if err := json.Unmarshal([]byte(line), &req); err != nil {
					conn.Write([]byte(`{"code":400,"status":"bad_args"}`))

					return
				}

				json.NewEncoder(conn).Encode(ProIssueAnswer{Code: 200, Status: "issued", Kind: req.Kind, Message: "req " + req.RequestID})
			}()
		}
	}()

	c := &SocketProIssuer{Path: path, Timeout: 5 * time.Second}

	a, err := c.Issue(context.Background(), ProIssueRequest{Kind: "basic", RequestID: "r-1"})
	if err != nil || a.Code != 200 || a.Kind != "basic" || a.Message != "req r-1" {
		t.Fatalf("issue: %+v %v", a, err)
	}

	if _, err := (&SocketProIssuer{Path: filepath.Join(t.TempDir(), "none"), Timeout: time.Second}).Issue(context.Background(), ProIssueRequest{Kind: "basic"}); err == nil {
		t.Fatal("a missing socket must fail")
	}
}
