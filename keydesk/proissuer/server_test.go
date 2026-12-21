package proissuer

import (
	"bufio"
	"context"
	"encoding/base32"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

type fakeIssuer struct {
	got []MinistryRequest
	out []byte
	err error
}

func (f *fakeIssuer) Issue(_ context.Context, req MinistryRequest) ([]byte, error) {
	f.got = append(f.got, req)

	return f.out, f.err
}

func TestServer(t *testing.T) {
	brigade := uuid.New()
	brigadeUser := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(brigade[:])

	path := filepath.Join(t.TempDir(), "sock")

	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	issuer := &fakeIssuer{out: []byte(`{"code":200,"status":"issued","kind":"unlim","key_name":"VPN_1_1","stored":true,"active":4}`)}
	who := brigadeUser
	srv := &Server{Issuer: issuer, Timeout: 5 * time.Second, LookupUser: func(uid uint32) (string, error) {
		if who == "" {
			return "", errors.New("no such user")
		}

		return who, nil
	}}

	go srv.Serve(l)

	call := func(line string) map[string]any {
		conn, err := net.Dial("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		conn.SetDeadline(time.Now().Add(5 * time.Second))
		conn.Write([]byte(line))
		conn.(*net.UnixConn).CloseWrite()

		var m map[string]any
		if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&m); err != nil {
			t.Fatalf("answer: %s", err)
		}

		return m
	}

	// a brigade asks: the ministry gets the brigade id from the unix user, not from the request
	m := call(`{"kind":"UNLIM","request_id":"r-1"}` + "\n")
	if m["status"] != "issued" || m["key_name"] != "VPN_1_1" {
		t.Fatalf("issued: %v", m)
	}

	if len(issuer.got) != 1 || issuer.got[0].BrigadeID != brigade.String() || issuer.got[0].Kind != KindUnlim || issuer.got[0].RequestID != "r-1" {
		t.Fatalf("ministry request: %+v", issuer.got)
	}

	// no request id: a uuid is made up
	call(`{"kind":"basic"}` + "\n")
	if _, err := uuid.Parse(issuer.got[1].RequestID); err != nil {
		t.Fatalf("default request id: %q", issuer.got[1].RequestID)
	}

	// garbage is refused before the ministry is asked
	for _, bad := range []string{`prokey -ch; id` + "\n", `{"kind":"gold"}` + "\n", `{"kind":"basic","request_id":"a b"}` + "\n", strings.Repeat("x", 2000)} {
		if m := call(bad); m["status"] != StatusBadArgs {
			t.Fatalf("bad request %q: %v", bad[:min(len(bad), 40)], m)
		}
	}

	if len(issuer.got) != 2 {
		t.Fatalf("bad requests must not reach the ministry: %d", len(issuer.got))
	}

	// the ministry is down: 503, the keydesk falls back to the bot
	issuer.err = errors.New("dial tcp: timeout")
	if m := call(`{"kind":"basic"}` + "\n"); m["status"] != StatusOff {
		t.Fatalf("ministry down: %v", m)
	}

	issuer.err = nil

	// a caller that is not a brigade user
	who = "root"
	if m := call(`{"kind":"basic"}` + "\n"); m["status"] != StatusNotOwner {
		t.Fatalf("non-brigade caller: %v", m)
	}

	who = ""
	if m := call(`{"kind":"basic"}` + "\n"); m["status"] != StatusNotOwner {
		t.Fatalf("unknown uid: %v", m)
	}
}

func TestPeerUID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sock")

	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	done := make(chan error, 1)

	go func() {
		conn, err := l.Accept()
		if err != nil {
			done <- err

			return
		}
		defer conn.Close()

		uid, err := PeerUID(conn)
		if err != nil {
			done <- err

			return
		}

		if _, err := lookupUser(uid); err != nil {
			done <- err

			return
		}

		done <- nil
	}()

	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if err := <-done; err != nil {
		t.Fatalf("peer uid of ourselves: %s", err)
	}
}

func TestBrigadeFromUser(t *testing.T) {
	id := uuid.New()
	name := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(id[:])

	if got, err := BrigadeFromUser(name); err != nil || got != id {
		t.Fatalf("round trip: %v %v", got, err)
	}

	for _, bad := range []string{"root", "vgstats", "", "AAAA"} {
		if _, err := BrigadeFromUser(bad); err == nil {
			t.Fatalf("%q must not be a brigade", bad)
		}
	}
}
