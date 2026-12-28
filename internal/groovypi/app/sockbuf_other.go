//go:build !linux

package app

import (
	"log/slog"
	"net"
)

func growReceiveBuffer(conn *net.UDPConn) {
	if err := conn.SetReadBuffer(wantReceiveBuffer); err != nil {
		slog.Warn("receive buffer", "err", err)
	}
}
