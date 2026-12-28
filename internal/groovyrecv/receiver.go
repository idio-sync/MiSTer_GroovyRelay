// Package groovyrecv is the receiving side of the Groovy protocol: command
// parsing, payload reassembly, field decoding, and Receiver, which turns a UDP
// socket into sessions, fields and audio the way the Groovy_MiSTer core does.
//
// It knows nothing about displays; the program behind Handler does. The test
// harness internal/fakemister shares the parsing and decoding but not the
// Receiver.
package groovyrecv

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"time"
)

const (
	// DefaultTimeout ends a session after this much silence. The relay sends
	// GET_STATUS after every 2 s without other traffic.
	DefaultTimeout = 10 * time.Second

	// DefaultReceiveBuffer holds several uncompressed fields (518 KB each), so
	// that decoding one or a busy scheduler does not lose the next.
	DefaultReceiveBuffer = 4 << 20

	// maxPoll is how often Run looks at the clock without traffic.
	maxPoll = 250 * time.Millisecond
)

// Options adjusts a Receiver. The zero value is what the appliance uses.
type Options struct {
	Timeout time.Duration    // silence that ends a session; 0 = DefaultTimeout
	Now     func() time.Time // clock; nil = time.Now
	// ReceiveBuffer is the size in bytes to ask for; 0 = DefaultReceiveBuffer.
	// Run logs what the system granted.
	ReceiveBuffer int
}

// Receiver serves one UDP socket.
type Receiver struct {
	conn   *net.UDPConn
	now    func() time.Time
	poll   time.Duration
	buffer int
	eng    *engine
}

// New returns a Receiver that takes ownership of conn.
func New(conn *net.UDPConn, handler Handler, options Options) *Receiver {
	r := &Receiver{conn: conn, now: options.Now, buffer: options.ReceiveBuffer}
	if r.now == nil {
		r.now = time.Now
	}
	if r.buffer <= 0 {
		r.buffer = DefaultReceiveBuffer
	}
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	r.poll = min(maxPoll, max(timeout/4, time.Millisecond))
	r.eng = newEngine(handler, timeout, r.send)
	return r
}

// Stats returns the figures of the running session, or of the last one after it
// has ended. They are complete when Handler.SessionEnd is called and start from
// zero just before Handler.SessionStart. It may be called from any goroutine.
func (r *Receiver) Stats() Stats { return r.eng.st.snapshot() }

// Run receives until ctx ends, which returns nil, or the socket fails. It ends
// a running session, closes the socket, and makes every Handler call from the
// calling goroutine. Call it once.
func (r *Receiver) Run(ctx context.Context) error {
	defer r.conn.Close()
	defer r.eng.end(EndShutdown)
	r.growBuffer()

	// Wake the read below when ctx ends. If that races with a new deadline
	// the loop notices at the next poll.
	stop := context.AfterFunc(ctx, func() { _ = r.conn.SetReadDeadline(time.Unix(1, 0)) })
	defer stop()

	// Larger than any datagram, so that none is truncated to a length that
	// means something else.
	buf := make([]byte, 64<<10)
	rearm := true
	for {
		// The deadline stands until it passes instead of moving with every
		// datagram, so a steady stream still reaches tick.
		if rearm {
			if err := r.conn.SetReadDeadline(time.Now().Add(r.poll)); err != nil {
				return stopped(ctx, err)
			}
			rearm = false
		}
		if ctx.Err() != nil {
			return nil
		}
		n, from, err := r.conn.ReadFromUDPAddrPort(buf)
		switch {
		case err == nil:
			r.eng.datagram(r.now(), from, buf[:n])
		case errors.Is(err, os.ErrDeadlineExceeded):
			rearm = true
			r.eng.tick(r.now())
		case errors.Is(err, net.ErrClosed):
			return stopped(ctx, err)
		default:
			// Not fatal: Windows, for one, reports a peer that went away as
			// an error of the next read. Wait a little in case it stays.
			slog.Debug("groovyrecv: read", "err", err)
			r.eng.tick(r.now())
			time.Sleep(time.Millisecond)
		}
	}
}

func (r *Receiver) growBuffer() {
	granted, err := setReceiveBuffer(r.conn, r.buffer)
	switch {
	case err != nil:
		slog.Warn("groovyrecv: receive buffer not changed; fields may be lost", "wanted", r.buffer, "err", err)
	case granted < r.buffer:
		// On Linux, raise net.core.rmem_max or grant CAP_NET_ADMIN.
		slog.Warn("groovyrecv: receive buffer is small; fields may be lost", "wanted", r.buffer, "granted", granted)
	default:
		slog.Info("groovyrecv: receive buffer", "wanted", r.buffer, "granted", granted)
	}
}

func stopped(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (r *Receiver) send(pkt []byte, to netip.AddrPort) {
	if _, err := r.conn.WriteToUDPAddrPort(pkt, to); err != nil {
		slog.Debug("groovyrecv: reply not sent", "to", to.String(), "err", err)
	}
}
