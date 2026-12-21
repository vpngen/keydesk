//go:build !linux && !darwin

package proissuer

import (
	"fmt"
	"net"
)

// PeerUID is not available on this platform.
func PeerUID(net.Conn) (uint32, error) {
	return 0, fmt.Errorf("peer credentials not supported on this platform")
}
