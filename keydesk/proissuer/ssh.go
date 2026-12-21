package proissuer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// SSHIssuer carries requests to the ministry over SSH: the node's key is
// bound there to the forced command prokey_node.sh <realm>, which ignores
// the command line and reads the JSON from stdin. The host key is pinned by
// a known_hosts file; nothing else is accepted.
type SSHIssuer struct {
	Addr    string // host:port
	User    string
	Signer  ssh.Signer
	HostKey ssh.HostKeyCallback
	Timeout time.Duration
}

// NewSSHIssuer builds the issuer from "user@host[:port]", a private key file
// and a known_hosts file.
func NewSSHIssuer(target, keyFile, knownHostsFile string, timeout time.Duration) (*SSHIssuer, error) {
	userName, addr, ok := strings.Cut(strings.TrimSpace(target), "@")
	if !ok || userName == "" || addr == "" {
		return nil, fmt.Errorf("ministry target %q: want user@host[:port]", target)
	}

	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, "22")
	}

	raw, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("ministry key: %w", err)
	}

	signer, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		return nil, fmt.Errorf("ministry key: %w", err)
	}

	hostKey, err := knownhosts.New(knownHostsFile)
	if err != nil {
		return nil, fmt.Errorf("known hosts: %w", err)
	}

	if timeout <= 0 {
		timeout = 25 * time.Second
	}

	return &SSHIssuer{Addr: addr, User: userName, Signer: signer, HostKey: hostKey, Timeout: timeout}, nil
}

// Issue runs one session: the request on stdin, the ministry's JSON on stdout.
func (s *SSHIssuer) Issue(ctx context.Context, req MinistryRequest) ([]byte, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	cfg := &ssh.ClientConfig{
		User:            s.User,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(s.Signer)},
		HostKeyCallback: s.HostKey,
		Timeout:         s.Timeout,
	}

	d := net.Dialer{Timeout: s.Timeout}

	raw, err := d.DialContext(ctx, "tcp", s.Addr)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", s.Addr, err)
	}

	_ = raw.SetDeadline(time.Now().Add(s.Timeout))

	c, chans, reqs, err := ssh.NewClientConn(raw, s.Addr, cfg)
	if err != nil {
		raw.Close()

		return nil, fmt.Errorf("ssh %s: %w", s.Addr, err)
	}

	client := ssh.NewClient(c, chans, reqs)
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("ssh session: %w", err)
	}
	defer session.Close()

	var out, errOut bytes.Buffer

	session.Stdin = bytes.NewReader(append(payload, '\n'))
	session.Stdout = &limitedWriter{w: &out, n: answerMax}
	session.Stderr = &limitedWriter{w: &errOut, n: 4096}

	// the forced command ignores this name; it is here because exec needs one
	runErr := session.Run("prokey-node")

	if out.Len() > 0 && json.Valid(out.Bytes()) {
		return out.Bytes(), nil // the ministry answered, whatever its exit code
	}

	var exitErr *ssh.ExitError
	if errors.As(runErr, &exitErr) {
		return nil, fmt.Errorf("ministry exit %d: %s", exitErr.ExitStatus(), strings.TrimSpace(errOut.String()))
	}

	if runErr != nil {
		return nil, fmt.Errorf("ministry run: %w", runErr)
	}

	return nil, fmt.Errorf("ministry answered nothing usable: %q", strings.TrimSpace(errOut.String()))
}

type limitedWriter struct {
	w *bytes.Buffer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n <= 0 {
		return len(p), nil // swallow the rest
	}

	keep := p
	if len(keep) > l.n {
		keep = keep[:l.n]
	}

	l.w.Write(keep)
	l.n -= len(keep)

	return len(p), nil
}
