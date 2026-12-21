// Package proissuer is the node's PRO key issuer helper (cmd/keydesk-issuer):
// a unix socket that brigade keydesks call for a new PRO key. The helper, not
// the brigade process, holds the node's SSH key to the ministry; it learns
// WHICH brigade is calling from the connecting unix user (peer credentials:
// unix user = base32 brigade id), so a brigade process can only ever ask for
// its own keys. The request body from the brigade is JSON and is parsed here;
// the ministry's answer goes back unchanged. PRO_STATE_TRIAL.md 10.
package proissuer

import (
	"bufio"
	"context"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os/user"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	KindBasic = "basic"
	KindUnlim = "unlim"

	requestMax = 1024
	answerMax  = 64 * 1024

	// Statuses this helper answers itself (the ministry's are passed through).
	StatusBadArgs  = "bad_args"             // 400
	StatusNotOwner = "not_owner"            // 403: the caller is not a brigade
	StatusError    = "error"                // 500
	StatusOff      = "ministry_unreachable" // 503: ssh failed
)

// Request is what a brigade keydesk sends (keydesk.ProIssueRequest).
type Request struct {
	Kind      string `json:"kind"`
	RequestID string `json:"request_id"`
}

// MinistryRequest is what goes to the ministry (cmd/prokey -node, stdin).
type MinistryRequest struct {
	BrigadeID string `json:"brigade_id"`
	Kind      string `json:"kind"`
	RequestID string `json:"request_id,omitempty"`
}

// Issuer carries a MinistryRequest to the ministry and returns its JSON answer.
type Issuer interface {
	Issue(ctx context.Context, req MinistryRequest) ([]byte, error)
}

// Server accepts brigade connections on a unix socket.
type Server struct {
	Issuer Issuer
	// LookupUser maps a peer uid to its unix user name; nil = os/user.
	LookupUser func(uid uint32) (string, error)
	// Timeout per connection, ssh included.
	Timeout time.Duration
	// Concurrency caps the ministry calls in flight (0 = 4).
	Concurrency int
	Log         *log.Logger
}

var requestIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type answer struct {
	Code    int    `json:"code"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// BrigadeFromUser decodes a unix user name as a base32 brigade id.
func BrigadeFromUser(name string) (uuid.UUID, error) {
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.TrimSpace(name))
	if err != nil {
		return uuid.Nil, fmt.Errorf("user %q is not a brigade: %w", name, err)
	}

	id, err := uuid.FromBytes(raw)
	if err != nil {
		return uuid.Nil, fmt.Errorf("user %q is not a brigade: %w", name, err)
	}

	return id, nil
}

func lookupUser(uid uint32) (string, error) {
	u, err := user.LookupId(fmt.Sprint(uid))
	if err != nil {
		return "", err
	}

	return u.Username, nil
}

func (s *Server) logf(format string, args ...any) {
	if s.Log != nil {
		s.Log.Printf(format, args...)
	}
}

// Serve accepts until the listener closes.
func (s *Server) Serve(l net.Listener) error {
	n := s.Concurrency
	if n <= 0 {
		n = 4
	}

	slots := make(chan struct{}, n)

	for {
		conn, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}

			return err
		}

		slots <- struct{}{}

		go func() {
			defer func() { <-slots }()
			defer conn.Close()

			s.HandleConn(conn)
		}()
	}
}

// HandleConn serves one brigade connection.
func (s *Server) HandleConn(conn net.Conn) {
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	_ = conn.SetDeadline(time.Now().Add(timeout))

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	uid, err := PeerUID(conn)
	if err != nil {
		s.logf("peer credentials: %s", err)
		s.answer(conn, 500, StatusError, "cannot identify the caller")

		return
	}

	lookup := s.LookupUser
	if lookup == nil {
		lookup = lookupUser
	}

	name, err := lookup(uid)
	if err != nil {
		s.logf("uid %d: %s", uid, err)
		s.answer(conn, 403, StatusNotOwner, "the caller is not a brigade")

		return
	}

	brigade, err := BrigadeFromUser(name)
	if err != nil {
		s.logf("uid %d: %s", uid, err)
		s.answer(conn, 403, StatusNotOwner, "the caller is not a brigade")

		return
	}

	line, err := bufio.NewReader(io.LimitReader(conn, requestMax)).ReadString('\n')
	if err != nil && (!errors.Is(err, io.EOF) || line == "") {
		s.answer(conn, 400, StatusBadArgs, "request line missing")

		return
	}

	var req Request
	if err := json.Unmarshal([]byte(line), &req); err != nil {
		s.answer(conn, 400, StatusBadArgs, "request json")

		return
	}

	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind != KindBasic && kind != KindUnlim {
		s.answer(conn, 400, StatusBadArgs, "kind must be basic or unlim")

		return
	}

	request := strings.TrimSpace(req.RequestID)

	switch {
	case request == "":
		request = uuid.New().String()
	case !requestIDRe.MatchString(request):
		s.answer(conn, 400, StatusBadArgs, "request_id")

		return
	}

	if s.Issuer == nil {
		s.answer(conn, 503, StatusOff, "no ministry configured")

		return
	}

	out, err := s.Issuer.Issue(ctx, MinistryRequest{BrigadeID: brigade.String(), Kind: kind, RequestID: request})
	if err != nil {
		s.logf("brigade %s kind %s request %s: ministry: %s", brigade, kind, request, err)
		s.answer(conn, 503, StatusOff, "ministry unreachable")

		return
	}

	if len(out) > answerMax || !json.Valid(out) {
		s.logf("brigade %s kind %s request %s: ministry answered %d bytes, not json", brigade, kind, request, len(out))
		s.answer(conn, 502, StatusError, "ministry answer unreadable")

		return
	}

	var a answer
	_ = json.Unmarshal(out, &a)
	s.logf("brigade %s kind %s request %s: %d %s %s", brigade, kind, request, a.Code, a.Status, a.Message)

	_, _ = conn.Write(out)
}

func (s *Server) answer(conn net.Conn, code int, status, msg string) {
	payload, _ := json.Marshal(answer{Code: code, Status: status, Message: msg})
	_, _ = conn.Write(payload)
}
