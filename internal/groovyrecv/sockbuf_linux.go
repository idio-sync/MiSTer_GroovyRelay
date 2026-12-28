//go:build linux

package groovyrecv

import (
	"net"

	"golang.org/x/sys/unix"
)

// setReceiveBuffer enlarges the socket's receive buffer and returns its size.
// Linux caps the ordinary option at net.core.rmem_max, by default less than half
// an uncompressed field, so try the privileged one first.
func setReceiveBuffer(conn *net.UDPConn, size int) (granted int, err error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	ctlErr := raw.Control(func(fd uintptr) {
		if unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, size) != nil {
			err = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, size)
		}
		if err == nil {
			granted, err = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF)
		}
	})
	if err == nil {
		err = ctlErr
	}
	// The kernel doubles the figure to cover its own bookkeeping.
	return granted / 2, err
}
