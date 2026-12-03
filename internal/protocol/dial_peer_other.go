//go:build !linux && !darwin

package protocol

import (
	"errors"
	"net"
)

// peerUID has no implementation here, so every dial is refused: a client
// that cannot ask who is listening does not send its request.
func peerUID(*net.UnixConn) (uint32, error) {
	return 0, errors.New("no peer-credential query on this platform")
}
