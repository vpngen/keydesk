//go:build darwin

package proissuer

import (
	"fmt"
	"net"

	"golang.org/x/sys/unix"
)

// PeerUID is the uid of the process on the other end of a unix socket
// (LOCAL_PEERCRED; the dev Macs run the tests, production is Linux).
func PeerUID(conn net.Conn) (uint32, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, fmt.Errorf("not a unix socket")
	}

	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}

	var (
		cred *unix.Xucred
		cerr error
	)

	if err := raw.Control(func(fd uintptr) {
		cred, cerr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	}); err != nil {
		return 0, err
	}

	if cerr != nil {
		return 0, cerr
	}

	return cred.Uid, nil
}
