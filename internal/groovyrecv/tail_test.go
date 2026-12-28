package groovyrecv

import (
	"bytes"
	"fmt"
	"math/rand"
	"sync/atomic"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
)

// The last chunk of a payload can have the length and the content of a command.
// With nothing lost it must never be taken for one: a pixel read as INIT ends
// the picture for the rest of the cast, since no SWITCHRES follows.

// commandTails are complete, plausible commands as they would follow frame.
func commandTails(frame uint32) map[string][]byte {
	blit := func(o groovy.BlitOpts) []byte {
		o.Frame = frame + 1
		return groovy.BuildBlitHeader(o)
	}
	return map[string][]byte{
		"CLOSE":       groovy.BuildClose(),
		"GET_STATUS":  groovy.BuildGetStatus(),
		"GET_VERSION": groovy.BuildGetVersion(),
		"AUDIO":       groovy.BuildAudioHeader(3200),
		"INIT lz4":    initPkt(1),
		"INIT raw":    initPkt(0),
		"INIT zeros":  {groovy.CmdInit, 0, 0, 0, 0},
		"BLIT raw":    blit(groovy.BlitOpts{}),
		"BLIT dup":    blit(groovy.BlitOpts{Duplicate: true}),
		"BLIT lz4":    blit(groovy.BlitOpts{Compressed: true, CompressedSize: 2000}),
		"BLIT delta":  blit(groovy.BlitOpts{Compressed: true, Delta: true, CompressedSize: 2000}),
		"SWITCHRES":   groovy.BuildSwitchres(groovy.NTSC480i60),
	}
}

// tailBlock returns pixels, and an LZ4 block for them, such that the block's
// last datagram is exactly tail. LZ4 ends every block in literals, so any field
// whose last bytes are tail can produce this.
func tailBlock(tail []byte) (pixels, block []byte) {
	length := func(n int) []byte { // the extension of a 15 in a token
		var b []byte
		for n -= 15; n >= 255; n -= 255 {
			b = append(b, 255)
		}
		return append(b, byte(n))
	}
	const last = 40 // literals at the end
	for first := 1500; ; first++ {
		match := testFieldBytes - first - last
		pixels = noise(1, first)
		pixels = append(pixels, bytes.Repeat(pixels[first-1:], match)...)
		pixels = append(pixels, noise(2, last-len(tail))...)
		pixels = append(pixels, tail...)

		block = append([]byte{0xFF}, length(first)...)
		block = append(block, pixels[:first]...)
		block = append(block, 1, 0) // offset 1
		block = append(block, length(match-4)...)
		block = append(block, 0xF0)
		block = append(block, length(last)...)
		block = append(block, pixels[testFieldBytes-last:]...)
		if len(block)%groovy.MaxDatagram == len(tail) {
			return pixels, block
		}
	}
}

func lz4Packets(frame uint32, field uint8, delta bool, block []byte) [][]byte {
	h := groovy.BuildBlitHeader(groovy.BlitOpts{Frame: frame, Field: field, Compressed: true, Delta: delta, CompressedSize: uint32(len(block))})
	return append([][]byte{h}, chunks(block)...)
}

// undisturbed fails if anything but fields, audio and field ACKs happened.
func (r *rig) undisturbed(t *testing.T) {
	t.Helper()
	for _, e := range r.events {
		if e != "reply 13" {
			t.Errorf("payload caused %q", e)
		}
	}
	if !r.e.active {
		t.Error("session ended")
	}
	if st := r.stats(); st.DamagedFields != 0 || st.DamagedAudio != 0 || st.ACKsWithheld != 0 {
		t.Errorf("loss reported without loss: %+v", st)
	}
}

func TestTail_LZ4FieldsEndingInCommands(t *testing.T) {
	for name, tail := range commandTails(3) {
		for _, delta := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/delta %v", name, delta), func(t *testing.T) {
				r := newRig(t)
				r.open(1, testMode480i)
				a, b := noise(3, testFieldBytes), noise(4, testFieldBytes)
				r.send(lz4Field(1, 0, a)...)
				r.send(lz4Field(2, 1, b)...)
				px, block := tailBlock(tail)
				if delta {
					addBytes(px, a)
				}
				r.send(lz4Packets(3, 0, delta, block)...)
				// Longer than the relay is ever silent: its keepalive.
				r.wait(2500 * time.Millisecond)
				r.send(groovy.BuildGetStatus())
				r.send(deltaField(4, 1, b, a)...)
				r.send(deltaField(5, 0, px, b)...)
				wantList(t, "frames", r.frames(), 1, 2, 3, 4, 5)
				for i, want := range [][]byte{a, b, px, a, b} {
					if i < len(r.fields) && !bytes.Equal(r.fields[i].BGR, want) {
						t.Errorf("field %d wrong", i+1)
					}
				}
				r.undisturbed(t)
			})
		}
	}
}

// Uncompressed fields, audio, and payloads that are followed but not used.
func TestTail_OtherPayloadsEndingInCommands(t *testing.T) {
	for name, tail := range commandTails(1) {
		body := append(bytes.Repeat([]byte{9}, 2*groovy.MaxDatagram), tail...)
		t.Run(name+"/raw", func(t *testing.T) {
			r := newRig(t)
			r.open(0, testMode480i)
			r.e.mode.fieldBytes = len(body)
			r.send(rawField(1, 0, body)...)
			r.send(rawField(2, 1, body)...)
			wantList(t, "frames", r.frames(), 1, 2)
			r.undisturbed(t)
		})
		t.Run(name+"/audio", func(t *testing.T) {
			r := newRig(t)
			r.open(1, testMode480i)
			r.send(lz4Field(1, 0, noise(1, testFieldBytes))...)
			r.send(audioChunk(body)...)
			r.send(audioChunk(body)...)
			r.send(lz4Field(2, 1, noise(1, testFieldBytes))...)
			if len(r.audio) != 2 || !bytes.Equal(r.audio[0], body) {
				t.Errorf("%d audio chunks delivered, want 2", len(r.audio))
			}
			wantList(t, "frames", r.frames(), 1, 2)
			r.undisturbed(t)
		})
		t.Run(name+"/unused audio", func(t *testing.T) {
			r := newRig(t)
			r.send(groovy.BuildInit(1, 0, 0, 0), groovy.BuildSwitchres(testMode480i))
			r.events = nil
			r.send(audioChunk(body)...)
			r.send(lz4Field(1, 0, noise(1, testFieldBytes))...)
			wantList(t, "frames", r.frames(), 1)
			r.undisturbed(t)
		})
		t.Run(name+"/unused pixel format", func(t *testing.T) {
			r := newRig(t)
			r.send(groovy.BuildInit(1, 3, 2, groovy.RGBMode565), groovy.BuildSwitchres(testMode480i))
			r.events = nil
			_, block := tailBlock(tail)
			r.send(lz4Packets(1, 0, false, block)...)
			r.send(lz4Packets(2, 1, false, block)...)
			wantList(t, "echoes", r.echoes(), 1, 2)
			r.undisturbed(t)
		})
	}
}

// A dark, slightly noisy picture is what makes this likely: its deltas are full
// of the values commands are made of.
func TestTail_LongDarkCast(t *testing.T) {
	const casts, n = 8, 5000
	dark := make([]byte, 1<<20)
	rng := rand.New(rand.NewSource(1))
	for i := range dark {
		dark[i] = byte(rng.Intn(3))
	}
	var fives atomic.Int32
	t.Run("casts", func(t *testing.T) {
		for seed := range casts {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				t.Parallel()
				fives.Add(int32(darkCast(t, int64(seed), n, dark)))
			})
		}
	})
	t.Logf("%d fields ended in 5 bytes", fives.Load())
	if got := fives.Load(); got < 10 {
		t.Errorf("only %d fields ended in 5 bytes; the test proves little", got)
	}
}

// darkCast sends n fields whose deltas are pieces of dark, and returns how many
// of them ended in 5 bytes.
func darkCast(t *testing.T, seed int64, n uint32, dark []byte) (fives int) {
	r := newRig(t)
	r.open(1, testMode480i)
	rng := rand.New(rand.NewSource(seed))
	var pic [2][]byte
	pic[0], pic[1] = make([]byte, testFieldBytes), make([]byte, testFieldBytes)
	delta := make([]byte, testFieldBytes)
	for f := uint32(1); f <= n; f++ {
		field := uint8(f+1) & 1
		clear(delta)
		copy(delta[rng.Intn(testFieldBytes):], dark[rng.Intn(len(dark)-testFieldBytes):])
		block := lz4Block(delta)
		if len(block)%groovy.MaxDatagram == 5 {
			fives++
		}
		addBytes(pic[field], delta)
		r.fields, r.replies = nil, nil
		if f <= 2 {
			r.send(lz4Field(f, field, pic[field])...)
		} else {
			r.send(lz4Packets(f, field, true, block)...)
		}
		r.step()
		if len(r.fields) != 1 || !bytes.Equal(r.fields[0].BGR, pic[field]) || len(r.starts) != 1 {
			t.Fatalf("frame %d of a loss-free cast: %d fields, %d sessions", f, len(r.fields), len(r.starts))
		}
	}
	r.undisturbed(t)
	return fives
}

// If the last 5 bytes of a field are lost and an INIT follows, the INIT may be
// taken for them. The relay repeats INIT after 60 ms, and that one must work.
func TestTail_RealInitAfterLostTail(t *testing.T) {
	_, block := tailBlock([]byte{1, 2, 3, 4, 5})
	body := bytes.Repeat([]byte{9}, 1472+5)
	for name, cut := range map[string][][]byte{
		"lz4 field":   lz4Packets(1, 0, false, block),
		"undecodable": lz4Packets(1, 0, false, make([]byte, 1472+5)),
		"raw field":   rawField(1, 0, body),
		"audio":       audioChunk(body),
		"header lost": lz4Packets(1, 0, false, block)[1:],
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			compressed := byte(1)
			if name == "raw field" {
				compressed = 0
			}
			r.open(compressed, testMode480i)
			if compressed == 0 {
				r.e.mode.fieldBytes = len(body)
			}
			r.send(cut[:len(cut)-1]...)
			for try := 1; len(r.starts) < 2; try++ {
				if try > 3 {
					t.Fatal("the relay gave up")
				}
				r.send(initPkt(1))
				r.wait(60 * time.Millisecond)
			}
			r.send(groovy.BuildSwitchres(testMode480i))
			r.fields = nil
			r.send(lz4Field(1, 0, noise(1, testFieldBytes))...)
			wantList(t, "frames", r.frames(), 1)
		})
	}
}

// After a loss, the end of a payload can come where a command could. An INIT
// must not be believed there either; a real one is repeated.
func TestTail_InitLookalikeAfterLoss(t *testing.T) {
	_, block := tailBlock(initPkt(1))
	pkts := lz4Packets(3, 0, false, block)
	for i := range pkts[:len(pkts)-1] {
		r := newRig(t)
		r.open(1, testMode480i)
		r.send(lz4Field(1, 0, noise(1, testFieldBytes))...)
		r.send(lz4Field(2, 1, noise(2, testFieldBytes))...)
		r.send(drop(pkts, i)...)
		r.send(lz4Field(4, 1, noise(4, testFieldBytes))...)
		r.send(lz4Field(5, 0, noise(5, testFieldBytes))...)
		wantList(t, fmt.Sprintf("datagram %d lost: frames", i), r.frames(), 1, 2, 4, 5)
		if len(r.starts) != 1 {
			t.Errorf("datagram %d lost: pixels restarted the session", i)
		}
	}
}

// When the decoder rejects the last chunk, it may be a command after all, and
// the field counts as lost: its polarity waits for a full field while the other
// one's history stays good.
func TestTail_RejectedByDecoder(t *testing.T) {
	for _, delta := range []bool{false, true} {
		r := newRig(t)
		r.open(1, testMode480i)
		a, b, c := noise(1, testFieldBytes), noise(2, testFieldBytes), noise(3, testFieldBytes)
		r.send(lz4Field(1, 0, a)...)
		r.send(lz4Field(2, 1, b)...)
		h := groovy.BuildBlitHeader(groovy.BlitOpts{Frame: 3, Compressed: true, Delta: delta, CompressedSize: 1472 + 13})
		r.send(h, make([]byte, 1472))     // not a valid block
		r.send(deltaField(4, 1, b, c)...) // its header has the length of the tail
		r.send(deltaField(5, 0, a, c)...) // builds on frame 3
		r.send(lz4Field(6, 1, a)...)
		r.send(lz4Field(7, 0, b)...)
		wantList(t, "frames", r.frames(), 1, 2, 4, 6, 7)
		if len(r.fields) == 5 && !bytes.Equal(r.fields[2].BGR, c) {
			t.Error("the other polarity's history was damaged")
		}
	}
}

// The end of a field and the header after it are lost, and what follows has the
// lengths of the missing chunks. The decoder notices, but what looks like an
// INIT there is still far more likely to be pixels: a real one is repeated.
func TestTail_InitLookalikeRejectedByDecoder(t *testing.T) {
	for name, tail := range map[string][]byte{"plausible": initPkt(1), "black": {groovy.CmdInit, 0, 0, 0, 0}} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.open(1, testMode480i)
			r.send(lz4Field(1, 0, noise(1, testFieldBytes))...)
			r.send(lz4Field(2, 1, noise(2, testFieldBytes))...)
			r.send(groovy.BuildBlitHeader(groovy.BlitOpts{Frame: 3, Compressed: true, CompressedSize: uint32(1472 + len(tail))}))
			r.send(make([]byte, 1472), tail) // not a valid block
			r.send(lz4Field(5, 0, noise(5, testFieldBytes))...)
			r.send(lz4Field(6, 1, noise(6, testFieldBytes))...)
			wantList(t, "frames", r.frames(), 1, 2, 5, 6)
			if len(r.starts) != 1 {
				t.Error("pixels restarted the session")
			}
		})
	}
}
