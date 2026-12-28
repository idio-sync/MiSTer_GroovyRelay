package groovyrecv

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
)

// step advances the clock by one field.
func (r *rig) step() { r.wait(16683 * time.Microsecond) }

// TestLoss_Video drops the first, a middle and the last chunk of field 5 and
// checks that exactly this field is missing, that the sender is told once, and
// that deltas of its polarity resume only on a full field.
func TestLoss_Video(t *testing.T) {
	pic := make([][]byte, 20)
	for i := range pic {
		pic[i] = noise(int64(i), testFieldBytes)
	}
	at := func(frame uint32) uint8 { return uint8(frame+1) & 1 }
	raw := func(f uint32) [][]byte { return rawField(f, at(f), pic[f]) }
	full := func(f uint32) [][]byte { return lz4Field(f, at(f), pic[f]) }
	delta := func(f uint32) [][]byte { return deltaField(f, at(f), pic[f-2], pic[f]) }

	for _, tc := range []struct {
		name  string
		lz4   byte
		whole func(uint32) [][]byte // 1, 2, 9 and 10
		hit   func(uint32) [][]byte // 5
		rest  func(uint32) [][]byte
		want  []uint32
	}{
		{"raw", 0, raw, raw, raw, []uint32{1, 2, 3, 4, 6, 7, 8, 9, 10, 11}},
		{"lz4", 1, full, full, delta, []uint32{1, 2, 3, 4, 6, 8, 9, 10, 11}},
		{"delta", 1, full, delta, delta, []uint32{1, 2, 3, 4, 6, 8, 9, 10, 11}},
	} {
		n := len(tc.hit(5)) - 1 // chunks
		for name, chunk := range map[string]int{"first": 1, "middle": 1 + n/2, "last": n} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				r := newRig(t)
				r.open(tc.lz4, testMode480i)
				for f := uint32(1); f <= 11; f++ {
					switch f {
					case 1, 2, 9, 10:
						r.send(tc.whole(f)...)
					case 5:
						r.send(drop(tc.hit(f), chunk)...)
					default:
						r.send(tc.rest(f)...)
					}
					r.step()
				}
				wantList(t, "frames", r.frames(), tc.want...)
				for _, f := range r.fields {
					if !bytes.Equal(f.BGR, pic[f.Frame]) {
						t.Errorf("frame %d damaged", f.Frame)
					}
				}
				wantList(t, "echoes", r.echoes(), 1, 2, 3, 4, 5, 7, 8, 9, 10, 11)
			})
		}
	}
}

func TestLoss_Audio(t *testing.T) {
	a, b, c := noise(1, 3200), noise(2, 3200), noise(3, 3204)
	f := noise(4, testFieldBytes)
	for chunk := 1; chunk <= 3; chunk++ {
		for _, next := range []string{"field", "audio", "close", "init", "switchres"} {
			t.Run(fmt.Sprintf("chunk %d then %s", chunk, next), func(t *testing.T) {
				r := newRig(t)
				r.open(0, testMode480i)
				r.send(audioChunk(a)...)
				r.send(drop(audioChunk(b), chunk)...)
				switch next {
				case "field":
					r.send(rawField(1, 0, f)...)
					if len(r.fields) != 1 || !bytes.Equal(r.fields[0].BGR, f) {
						t.Error("field after lost audio is missing or damaged")
					}
					wantList(t, "echoes", r.echoes(), 1) // no field was lost
				case "close":
					r.send(groovy.BuildClose())
					wantList(t, "events", r.events, "end: "+EndClosed)
					return
				case "init":
					r.send(initPkt(1))
					wantList(t, "events", r.events, "reply 13", "end: "+EndRestart, "start")
					return
				case "switchres":
					r.send(groovy.BuildSwitchres(testMode240p))
					wantList(t, "events", r.events, "mode")
				}
				r.send(audioChunk(c)...)
				if len(r.audio) != 2 || !bytes.Equal(r.audio[0], a) || !bytes.Equal(r.audio[1], c) {
					t.Errorf("%d audio chunks delivered, want the 2 intact ones", len(r.audio))
				}
			})
		}
	}
}

func TestLoss_CommandsStillWork(t *testing.T) {
	f := rawField(1, 0, bytes.Repeat([]byte{groovy.CmdClose}, testFieldBytes))
	for i := range f {
		what := fmt.Sprintf("events with datagram %d lost", i)
		r := newRig(t)
		r.open(0, testMode480i)
		r.send(drop(f, i)...)
		if !r.e.active {
			t.Fatalf("datagram %d lost: pixels closed the session", i)
		}
		r.events = nil
		r.send(groovy.BuildClose())
		wantList(t, what, r.events, "end: "+EndClosed)

		r.open(0, testMode480i)
		r.send(drop(f, i)...)
		r.events = nil
		r.send(initPkt(1), groovy.BuildSwitchres(testMode240p))
		wantList(t, what, r.events, "reply 13", "end: "+EndRestart, "start", "mode")
	}
}

// A lost last chunk can be as long as the header that follows. The header must
// not end up in the picture, and the next field must survive.
func TestLoss_TailAsLongAsNextHeader(t *testing.T) {
	for _, tail := range []int{groovy.AudioHeaderSize, groovy.BlitHeaderLZ4, groovy.BlitHeaderLZ4Delta} {
		r := newRig(t)
		r.open(1, testMode480i)
		a, b := noise(1, testFieldBytes), noise(2, testFieldBytes)
		r.send(lz4Field(1, 1, a)...)
		r.send(groovy.BuildBlitHeader(groovy.BlitOpts{Frame: 2, Compressed: true, CompressedSize: uint32(1472 + tail)}))
		r.send(make([]byte, 1472)) // and then the last chunk is lost
		if tail == groovy.AudioHeaderSize {
			pcm := noise(9, 3200)
			r.send(audioChunk(pcm)...)
			if len(r.audio) != 1 || !bytes.Equal(r.audio[0], pcm) {
				t.Errorf("tail %d: audio lost", tail)
			}
		}
		if tail == groovy.BlitHeaderLZ4Delta {
			r.send(deltaField(3, 1, a, b)...)
		} else {
			r.send(lz4Field(3, 1, b)...)
		}
		wantList(t, fmt.Sprintf("tail %d: frames", tail), r.frames(), 1, 3)
		wantList(t, fmt.Sprintf("tail %d: echoes", tail), r.echoes(), 1, 2)
	}
	// The same lengths as real payload ends are payload, even if they start
	// like a command.
	for tail, first := range map[int]byte{1: 1, 3: 4, 5: 2, 8: 7, 9: 7, 12: 7, 13: 7, 26: 3} {
		r := newRig(t)
		r.open(0, testMode480i)
		r.e.mode.fieldBytes = 1472 + tail
		f := bytes.Repeat([]byte{0xFF}, 1472+tail)
		f[1472] = first
		r.send(rawField(1, 0, f)...)
		if len(r.fields) != 1 {
			t.Errorf("payload end of %d bytes taken for a command", tail)
		}
	}
}

// A payload that ends in the byte value of CLOSE must not close the session
// while fields keep coming, but a CLOSE mistaken for it must.
func TestLoss_AmbiguousClose(t *testing.T) {
	r := newRig(t)
	r.open(0, testMode480i)
	r.e.mode.fieldBytes = 1473
	f := bytes.Repeat([]byte{groovy.CmdClose}, 1473)
	r.send(rawField(1, 0, f)...)
	r.step()
	r.send(rawField(2, 1, f)...)
	r.step()
	if !r.e.active || len(r.fields) != 2 {
		t.Fatal("payload byte closed the session")
	}
	r.send(rawField(3, 0, f)[:2]...) // the last chunk is lost
	r.send(groovy.BuildClose())
	r.wait(closeGrace)
	if r.e.active {
		t.Error("CLOSE taken for a last chunk never took effect")
	}
}

// A header that goes missing takes its field with it. Deltas of either
// polarity may build on that field, so none may be shown.
func TestLoss_HeaderInvalidatesHistory(t *testing.T) {
	pic := func(f uint32) []byte { return noise(int64(f), testFieldBytes) }
	for _, whole := range []bool{false, true} { // is the payload lost as well?
		r := newRig(t)
		r.open(1, testMode480i)
		r.send(lz4Field(1, 0, pic(1))...)
		r.send(lz4Field(2, 1, pic(2))...)
		if !whole {
			r.send(deltaField(3, 0, pic(1), pic(3))[1:]...)
		}
		r.send(deltaField(4, 1, pic(2), pic(4))...)
		r.send(deltaField(5, 0, pic(3), pic(5))...)
		r.send(lz4Field(6, 1, pic(6))...)
		r.send(lz4Field(7, 0, pic(7))...)
		wantList(t, "frames", r.frames(), 1, 2, 6, 7)
		// The echo already skips frame 3; no further ACK is left out.
		wantList(t, "echoes", r.echoes(), 1, 2, 4, 5, 6, 7)
	}
}

// If the request for full fields goes unheard it is repeated once.
func TestLoss_SecondRequest(t *testing.T) {
	pic := func(f uint32) []byte { return noise(int64(f), testFieldBytes) }
	r := newRig(t)
	r.open(1, testMode480i)
	r.send(lz4Field(1, 0, pic(1))...)
	r.send(lz4Field(2, 1, pic(2))...)
	r.send(drop(deltaField(3, 0, pic(1), pic(3)), 2)...)
	lostAt := r.now
	var missing []time.Duration
	seen := len(r.echoes())
	for f := uint32(4); f < 200; f++ {
		r.step()
		r.send(deltaField(f, uint8(f+1)&1, pic(f-2), pic(f))...)
		if n := len(r.echoes()); n == seen {
			missing = append(missing, r.now.Sub(lostAt))
		} else {
			seen = n
		}
	}
	if len(missing) != 2 {
		t.Fatalf("ACKs left out at %v, want 2", missing)
	}
	if missing[0] > 20*time.Millisecond || missing[1] < 520*time.Millisecond || missing[1] > 620*time.Millisecond {
		t.Errorf("ACKs left out at %v", missing)
	}
}

// Under steady loss the sender must still get most of its ACKs.
func TestLoss_WithheldACKsAreRare(t *testing.T) {
	r := newRig(t)
	r.open(1, testMode480i)
	const n = 600 // 10 s
	for f := uint32(1); f <= n; f++ {
		r.send(drop(lz4Field(f, uint8(f+1)&1, noise(int64(f), testFieldBytes)), 1)...)
		r.step()
	}
	if got := n - len(r.echoes()); got == 0 || got > 20 {
		t.Errorf("%d of %d ACKs withheld", got, n)
	}
}

// TestLoss_Random is the property that matters: whatever is lost, what is
// delivered is what was sent, and delivery always recovers.
func TestLoss_Random(t *testing.T) {
	for _, compressed := range []byte{0, 1} {
		for _, rate := range []float64{0.002, 0.03, 0.2} {
			t.Run(fmt.Sprintf("lz4=%d rate=%v", compressed, rate), func(t *testing.T) {
				rng := rand.New(rand.NewSource(int64(rate*1000) + int64(compressed)))
				r := newRig(t)
				r.open(compressed, testMode480i)
				loss := rate
				lossy := func(pkts [][]byte) {
					for _, p := range pkts {
						if rng.Float64() >= loss {
							r.send(p)
						}
					}
				}
				const n = 3000
				sent := map[uint32][]byte{}
				pcms := map[string]bool{}
				var prev [2][]byte
				for f := uint32(1); f <= n; f++ {
					field := uint8(f+1) & 1
					// Part noise, part flat, so that LZ4 sizes vary widely.
					bgr := make([]byte, testFieldBytes)
					rng.Read(bgr[:rng.Intn(len(bgr))])
					sent[f] = bgr
					switch {
					case compressed == 0:
						lossy(rawField(f, field, bgr))
					case prev[field] == nil || rng.Intn(10) == 0:
						lossy(lz4Field(f, field, bgr))
					default:
						lossy(deltaField(f, field, prev[field], bgr))
					}
					prev[field] = bgr
					pcm := make([]byte, 4*(780+rng.Intn(40)))
					rng.Read(pcm)
					pcms[string(pcm)] = true
					lossy(audioChunk(pcm))
					r.step()
				}
				damaged := 0
				for _, f := range r.fields {
					if !bytes.Equal(f.BGR, sent[f.Frame]) {
						t.Logf("frame %d delivered damaged", f.Frame)
						damaged++
					}
				}
				// One pattern cannot be told from an intact field: the end of
				// an uncompressed field and the header after it are lost, and
				// what follows has exactly the lengths of the missing chunks.
				// It takes at least four particular losses in a row, which
				// only the absurd rate produces. LZ4 fields fail to decode.
				allowed := 0
				if compressed == 0 && rate == 0.2 {
					allowed = 2
				}
				if damaged > allowed {
					t.Errorf("%d damaged fields delivered", damaged)
				}
				for i, pcm := range r.audio {
					if !pcms[string(pcm)] {
						t.Errorf("audio chunk %d damaged", i)
					}
				}
				if !r.e.active {
					t.Error("session lost")
				}
				t.Logf("%d of %d fields, %d of %d audio, %d ACKs", len(r.fields), n, len(r.audio), n, len(r.echoes()))
				if rate < 0.01 && (len(r.fields) < n*7/10 || len(r.audio) < n*95/100) {
					t.Error("too little recovered")
				}

				// Once the loss stops, full fields bring everything back.
				loss = 0
				r.fields = nil
				a, b := noise(1, testFieldBytes), noise(2, testFieldBytes)
				lossy(rawOrLZ4(compressed, n+1, 0, a))
				lossy(rawOrLZ4(compressed, n+2, 1, b))
				lossy(rawOrLZ4(compressed, n+3, 0, b))
				if len(r.fields) < 2 {
					t.Errorf("%d of 3 fields after the loss ended", len(r.fields))
				}
			})
		}
	}
}
