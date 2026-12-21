// keydesk-issuer - the node's PRO key issuer helper (unit vgkeydesk-issuer,
// user vgissuer). Brigade keydesks ask it over a unix socket for a new PRO
// key; it identifies the brigade by the calling unix user, carries the request
// to the ministry over SSH with the node's own key (forced command
// prokey_node.sh <realm> there) and hands the ministry's answer back.
//
// Env (/etc/vg-keydesk/issuer/issuer.env):
//
//	PRO_MINISTRY_SSH          user@host[:port] of the ministry (required)
//	PRO_MINISTRY_KEY          private key, default /etc/vg-keydesk/issuer/id_ed25519
//	PRO_MINISTRY_KNOWN_HOSTS  pinned host key, default /etc/vg-keydesk/issuer/known_hosts
//	PRO_ISSUER_SOCKET         listen path, default /run/vgkeydesk-issuer/sock
//	PRO_ISSUER_TIMEOUT        seconds per request, default 30
//	PRO_ISSUER_CONCURRENCY    ministry calls in flight, default 4
//
// The socket is world-connectable on purpose: the peer credentials decide,
// and only a brigade user gets anything but 403. PRO_STATE_TRIAL.md 10.
package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vpngen/keydesk/keydesk/proissuer"
)

const (
	defaultSocket     = "/run/vgkeydesk-issuer/sock"
	defaultKeyFile    = "/etc/vg-keydesk/issuer/id_ed25519"
	defaultKnownHosts = "/etc/vg-keydesk/issuer/known_hosts"
	defaultTimeout    = 30
	defaultParallel   = 4
)

func env(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}

	return def
}

func envInt(name string, def, minimum int) (int, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}

	n, err := strconv.Atoi(v)
	if err != nil || n < minimum {
		return 0, fmt.Errorf("%s=%q: want an integer >= %d", name, v, minimum)
	}

	return n, nil
}

func main() {
	logger := log.New(os.Stderr, "keydesk-issuer: ", log.LstdFlags)

	target := strings.TrimSpace(os.Getenv("PRO_MINISTRY_SSH"))
	if target == "" {
		logger.Fatal("PRO_MINISTRY_SSH is not set (user@host[:port] of the ministry)")
	}

	timeout, err := envInt("PRO_ISSUER_TIMEOUT", defaultTimeout, 5)
	if err != nil {
		logger.Fatal(err)
	}

	parallel, err := envInt("PRO_ISSUER_CONCURRENCY", defaultParallel, 1)
	if err != nil {
		logger.Fatal(err)
	}

	issuer, err := proissuer.NewSSHIssuer(target, env("PRO_MINISTRY_KEY", defaultKeyFile), env("PRO_MINISTRY_KNOWN_HOSTS", defaultKnownHosts),
		time.Duration(timeout-5)*time.Second)
	if err != nil {
		logger.Fatal(err)
	}

	path := env("PRO_ISSUER_SOCKET", defaultSocket)

	if st, err := os.Lstat(path); err == nil {
		if st.IsDir() {
			logger.Fatalf("%s is a directory", path)
		}

		if err := os.Remove(path); err != nil {
			logger.Fatalf("remove stale socket: %s", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		logger.Fatal(err)
	}

	l, err := net.Listen("unix", path)
	if err != nil {
		logger.Fatal(err)
	}

	// any local process may connect; the peer credentials decide what it gets
	if err := os.Chmod(path, 0o666); err != nil {
		logger.Fatalf("chmod %s: %s", path, err)
	}

	srv := &proissuer.Server{Issuer: issuer, Timeout: time.Duration(timeout) * time.Second, Concurrency: parallel, Log: logger}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-stop
		l.Close()
	}()

	logger.Printf("listening on %s, ministry %s", path, target)

	if err := srv.Serve(l); err != nil {
		logger.Fatal(err)
	}

	os.Remove(path)
}
