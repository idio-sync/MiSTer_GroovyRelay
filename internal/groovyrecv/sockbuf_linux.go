//go:build linux

package groovyrecv

import (
	"log/slog"
	"net"

	"golang.org/x/sys/unix"
)

// setReceiveBuffer enlarges the socket's receive buffer. Linux caps the
// ordinary option at net.core.rmem_max, by default less than half an
// uncompressed field, so try the privileged one first.
func setReceiveBuffer(conn *net.UDPConn, size int) {
	raw, err := conn.SyscallConn()
	if err != nil {
		slog.Warn("groovyrecv: receive buffer", "err", err)
		return
	}
	var got int
	ctlErr := raw.Control(func(fd uintptr) {
		if unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, size) != nil {
			err = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, size)
		}
		if err == nil {
			got, err = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF)
		}
	})
	if ctlErr != nil {
		err = ctlErr
	}
	switch {
	case err != nil:
		slog.Warn("groovyrecv: receive buffer", "err", err)
	case got < size:
		slog.Warn("groovyrecv: receive buffer is small; fields may be lost. Raise net.core.rmem_max or grant CAP_NET_ADMIN",
			"wanted", size, "got", got)
	}
}
