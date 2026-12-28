//go:build linux

package app

import (
	"log/slog"
	"net"

	"golang.org/x/sys/unix"
)

// growReceiveBuffer asks for wantReceiveBuffer and logs what the kernel gave.
func growReceiveBuffer(conn *net.UDPConn) {
	raw, err := conn.SyscallConn()
	if err != nil {
		slog.Warn("receive buffer", "err", err)
		return
	}
	var granted int
	ctlErr := raw.Control(func(fd uintptr) {
		// The ordinary option is capped at net.core.rmem_max; the first is not,
		// but needs privileges.
		if unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, wantReceiveBuffer) != nil {
			err = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, wantReceiveBuffer)
		}
		if err == nil {
			granted, err = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF)
		}
	})
	if err == nil {
		err = ctlErr
	}
	if err != nil {
		slog.Warn("receive buffer", "err", err)
		return
	}
	// The kernel doubles the figure to cover its own bookkeeping.
	slog.Info("receive buffer", "wanted", wantReceiveBuffer, "granted", granted/2)
}
