//go:build !linux

package groovyrecv

import "net"

// setReceiveBuffer enlarges the socket's receive buffer and returns its size.
func setReceiveBuffer(conn *net.UDPConn, size int) (granted int, err error) {
	return largestBuffer(size, conn.SetReadBuffer)
}

// largestBuffer halves the size until set accepts it. macOS refuses a size above
// its limit instead of granting what it can.
func largestBuffer(size int, set func(int) error) (granted int, err error) {
	for {
		if err = set(size); err == nil {
			return size, nil
		}
		if size /= 2; size < 64<<10 {
			return 0, err
		}
	}
}
