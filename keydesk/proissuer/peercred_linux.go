//go:build linux

package proissuer

import (
	"fmt"
	"net"
	"syscall"
)

// PeerUID is the uid of the process on the other end of a unix socket (SO_PEERCRED).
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
		cred *syscall.Ucred
		cerr error
	)

	if err := raw.Control(func(fd uintptr) {
		cred, cerr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}

	if cerr != nil {
		return 0, cerr
	}

	return cred.Uid, nil
}
