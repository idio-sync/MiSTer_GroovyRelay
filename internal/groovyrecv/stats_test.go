package groovyrecv

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
)

func (r *rig) stats() Stats { return r.e.st.snapshot() }

// What a loss does to the figures, for both codecs.
func TestStats_Loss(t *testing.T) {
	pic := noise(1, testFieldBytes)
	for _, compressed := range []byte{0, 1} {
		r := newRig(t)
		r.open(compressed, testMode480i)
		for f := uint32(1); f <= 40; f++ {
			pkts := rawOrLZ4(compressed, f, uint8(f+1)&1, pic)
			if f == 20 {
				pkts = drop(pkts, 2)
			}
			r.send(pkts...)
			r.step()
		}
		if got, want := r.stats(), (Stats{Fields: 39, DamagedFields: 1, ACKsWithheld: 1}); got != want {
			t.Errorf("lz4 %d: %+v, want %+v", compressed, got, want)
		}
	}
}

// A source that stalls or is slow is no loss. With LZ4 the relay then sends
// nothing while the frame number goes on, and raw it repeats the header.
func TestStats_SourceStall(t *testing.T) {
	pic := noise(1, testFieldBytes)
	for name, sent := range map[string]func(uint32) bool{
		"stall": func(f uint32) bool { return f < 30 || f >= 70 },
		"slow":  func(f uint32) bool { return f%2 == 0 || f >= 170 }, // one polarity only
	} {
		for _, compressed := range []byte{0, 1} {
			t.Run(name, func(t *testing.T) {
				r := newRig(t)
				r.open(compressed, testMode480i)
				var want Stats
				held := false
				for f := uint32(2); f <= 200; f++ {
					switch p := uint8(f+1) & 1; {
					case sent(f):
						want.Fields++
						if held && compressed == 1 {
							want.FrameGaps++
						}
						held = false
						r.send(rawOrLZ4(compressed, f, p, pic)...)
					case compressed == 1:
						want.SkippedFrames++
						held = true
					default:
						want.Duplicates++
						r.send(groovy.BuildBlitHeader(groovy.BlitOpts{Frame: f, Field: p, Duplicate: true}))
					}
					r.step()
				}
				if got := r.stats(); got != want {
					t.Errorf("lz4 %d: %+v, want %+v", compressed, got, want)
				}
			})
		}
	}
}

// A jump that is no gap but a new numbering does not count as skipped.
func TestStats_NewNumbering(t *testing.T) {
	r := newRig(t)
	r.open(0, testMode480i)
	for _, f := range []uint32{5, 6, 9, 3, 4, 900000, 900001} {
		r.send(rawField(f, 0, make([]byte, testFieldBytes))...)
	}
	if got := r.stats().SkippedFrames; got != 2 {
		t.Errorf("%d frames skipped, want 2", got)
	}
}

// statsAtEnd reads the figures as the Handler sees them at a session's end.
type statsAtEnd struct {
	*rig
	ends []Stats
}

func (h *statsAtEnd) SessionEnd(string) { h.ends = append(h.ends, h.stats()) }

// The figures are per session: still there when it ends, for each way to end,
// and gone when the next one starts.
func TestStats_PerSession(t *testing.T) {
	h := &statsAtEnd{rig: newRig(t)}
	h.e.h = h
	pic := noise(1, testFieldBytes)
	for n, end := range []func(){
		func() { h.send(groovy.BuildClose()) },
		func() { h.send(initPkt(0)) }, // a restart
		func() { h.wait(DefaultTimeout) },
	} {
		h.open(0, testMode480i)
		if got := h.stats(); got != (Stats{}) {
			t.Errorf("session %d starts with %+v", n, got)
		}
		h.ends = nil
		h.send(rawField(1, 0, pic)...)
		h.send(drop(rawField(2, 1, pic), 1)...)
		h.send(rawField(3, 0, pic)...)
		end()
		want := Stats{Fields: 2, DamagedFields: 1, ACKsWithheld: 1}
		if len(h.ends) != 1 || h.ends[0] != want {
			t.Errorf("session %d ended with %+v, want %+v", n, h.ends, want)
		}
	}
	if got := h.stats(); got.Fields != 2 {
		t.Errorf("after the last session: %+v", got)
	}
}

// Stats may be read while Run is busy. The race detector is the judge.
func TestReceiver_StatsWhileRunning(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	r := New(conn, &syncHandler{ends: make(chan string, 8)}, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	defer func() { cancel(); <-done }()

	pkts := [][]byte{initPkt(0), groovy.BuildSwitchres(testMode480i)}
	for f := uint32(1); f <= 50; f++ {
		pkts = append(pkts, rawField(f, uint8(f)&1, make([]byte, testFieldBytes))...)
	}
	for _, p := range pkts {
		if _, err := c.Write(p); err != nil {
			t.Fatal(err)
		}
		_ = r.Stats()
	}
	for end := time.Now().Add(5 * time.Second); r.Stats().Fields == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no field counted")
		}
	}
}

func TestReceiveBuffer(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const small = 64 << 10 // any system grants this
	if got, err := setReceiveBuffer(conn, small); got != small || err != nil {
		t.Errorf("granted %d, %v; want %d", got, err, small)
	}
	if r := New(conn, nil, Options{}); r.buffer != DefaultReceiveBuffer {
		t.Errorf("default is %d", r.buffer)
	}
	if r := New(conn, nil, Options{ReceiveBuffer: small}); r.buffer != small {
		t.Errorf("option gives %d", r.buffer)
	}
}
