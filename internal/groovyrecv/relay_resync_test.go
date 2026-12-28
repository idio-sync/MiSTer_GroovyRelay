package groovyrecv

import (
	"bytes"
	"testing"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
)

// relayDelta is the relay's delta policy, copied from internal/dataplane
// (compressField, noteEchoAdvance, resyncDeltaHistory in plane.go), where it is
// unexported: a delta when it can, a full field after an echo gap, at most one
// such resync per 30 fields, and a full field per polarity every 30 anyway.
type relayDelta struct {
	progressive bool // one polarity
	prev        [2][]byte
	valid       [2]bool
	sinceFull   [2]int
	frame       uint32
	lastEcho    uint32
	armed       bool
	lastResync  uint32
	resyncs     int
}

const (
	deltaResyncMinTicks        = 30
	deltaLZ4ForcedFullInterval = 30
)

func (d *relayDelta) next(bgr []byte) [][]byte {
	d.frame++
	p := uint8(d.frame+1) & 1
	if d.progressive {
		p = 0
	}
	var pkts [][]byte
	if d.valid[p] && d.sinceFull[p] < deltaLZ4ForcedFullInterval-1 {
		d.sinceFull[p]++
		pkts = deltaField(d.frame, p, d.prev[p], bgr)
	} else {
		d.sinceFull[p] = 0
		pkts = lz4Field(d.frame, p, bgr)
	}
	d.prev[p], d.valid[p] = bgr, true
	return pkts
}

func (d *relayDelta) ack(a groovy.ACK) {
	if a.FrameEcho == 0 || a.FrameEcho == d.lastEcho {
		return
	}
	prev := d.lastEcho
	d.lastEcho = a.FrameEcho
	if prev == 0 || a.FrameEcho == prev+1 {
		return
	}
	if d.armed && d.frame-d.lastResync < deltaResyncMinTicks {
		return
	}
	d.armed, d.lastResync = true, d.frame
	d.valid = [2]bool{}
	d.resyncs++
}

// TestResync_WithRelayPolicy joins the withheld ACKs to the relay's reaction
// and measures, in fields, how long a polarity stays frozen after a loss.
func TestResync_WithRelayPolicy(t *testing.T) {
	const n = 400
	pics := make([][]byte, n+1)
	for i := range pics {
		pics[i] = noise(int64(i), testFieldBytes)
	}
	type loss map[uint32]int // frame -> datagram; 0 is the header, -1 the last
	for _, tc := range []struct {
		name    string
		ml      groovy.Modeline
		lost    loss
		frozen  int // most fields from a lost one until its polarity moves again
		resyncs int
	}{
		// Lost N, its ACK already out; N+1 withheld; N+2 shows the gap; N+4 is
		// the first full field of the lost polarity. 67 ms.
		{"first chunk", testMode480i, loss{100: 1}, 4, 1},
		{"middle chunk", testMode480i, loss{100: 3}, 4, 1},
		{"last chunk", testMode480i, loss{100: -1}, 4, 1},
		// The missing echo is itself the gap, so 101 already shows it.
		{"header", testMode480i, loss{100: 0}, 2, 1},
		// N+4, the full field asked for, is lost as well. The relay ignores
		// another gap for 30 fields, so the second request waits until 134,
		// 33 fields after the first at 101, and 136 is full.
		{"full field too", testMode480i, loss{100: 1, 104: 1}, 36, 2},
		// A second loss soon after a recovery meets the same limit, 110 to 136.
		{"again after 10 fields", testMode480i, loss{100: 1, 110: 1}, 26, 2},
		{"again after 40 fields", testMode480i, loss{100: 1, 140: 1}, 4, 2},
		// With one polarity the full field is the next one after the gap shows,
		// and nothing else is left to ask for.
		{"240p first chunk", testMode240p, loss{100: 1}, 3, 1},
		{"240p last chunk", testMode240p, loss{100: -1}, 3, 1},
		{"240p header", testMode240p, loss{100: 0}, 2, 1},
		// The relay's periodic full field, after 30, comes before a second request.
		{"240p full field too", testMode240p, loss{100: 1, 103: 1}, 33, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.open(1, tc.ml)
			d := relayDelta{progressive: !tc.ml.Interlaced()}
			next := uint32(2) // to the next field of the same polarity
			if d.progressive {
				next = 1
			}
			shown := map[uint32]bool{}
			for d.frame < n {
				pkts := d.next(pics[d.frame+1])
				if at, ok := tc.lost[d.frame]; ok {
					if at < 0 {
						at = len(pkts) - 1
					}
					pkts = drop(pkts, at)
				}
				r.fields, r.replies = nil, nil
				r.send(pkts...)
				for _, f := range r.fields {
					if !bytes.Equal(f.BGR, pics[f.Frame]) {
						t.Errorf("frame %d damaged", f.Frame)
					}
					shown[f.Frame] = true
				}
				for _, p := range r.replies {
					d.ack(p.ack(t))
				}
				r.step()
			}
			worst, missing := 0, 0
			for f := uint32(1); f <= n; f++ {
				if shown[f] {
					continue
				}
				missing++
				for to := f + next; to <= n; to += next {
					if shown[to] {
						worst = max(worst, int(to-f))
						break
					}
				}
			}
			t.Logf("frozen for %d fields (%.0f ms), %d fields not shown, %d resyncs", worst, float64(worst)*16.683, missing, d.resyncs)
			if worst > tc.frozen {
				t.Errorf("a polarity was frozen for %d fields, want at most %d", worst, tc.frozen)
			}
			if d.resyncs != tc.resyncs {
				t.Errorf("%d resyncs, want %d", d.resyncs, tc.resyncs)
			}
			if missing == 0 {
				t.Error("nothing was lost")
			}
		})
	}
}
