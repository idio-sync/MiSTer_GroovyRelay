//go:build !linux

package groovyrecv

import (
	"log/slog"
	"net"
)

func setReceiveBuffer(conn *net.UDPConn, size int) {
	if err := conn.SetReadBuffer(size); err != nil {
		slog.Warn("groovyrecv: receive buffer", "err", err)
	}
}
