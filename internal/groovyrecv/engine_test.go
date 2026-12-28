package groovyrecv

import (
	"bytes"
	"fmt"
	"math/rand"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
	"github.com/pierrec/lz4/v4"
)

var (
	relay = netip.MustParseAddrPort("192.0.2.1:40000")
	other = netip.MustParseAddrPort("192.0.2.2:40000")
)

type reply struct {
	to   netip.AddrPort
	data []byte
}

func (r reply) ack(t *testing.T) groovy.ACK {
	t.Helper()
	a, err := groovy.ParseACK(r.data)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// rig drives an engine with a hand-set clock and records what comes out.
type rig struct {
	t       testing.TB
	e       *engine
	now     time.Time
	status  Status
	replies []reply

	events []string // handler calls and replies, in order
	fields []Field
	audio  [][]byte
	modes  []groovy.Modeline
	starts []Session
}

func (r *rig) SessionStart(s Session) {
	r.events = append(r.events, "start")
	r.starts = append(r.starts, s)
}
func (r *rig) Mode(ml groovy.Modeline) {
	r.events = append(r.events, "mode")
	r.modes = append(r.modes, ml)
}
func (r *rig) Field(f Field) {
	f.BGR = bytes.Clone(f.BGR)
	r.fields = append(r.fields, f)
}
func (r *rig) Audio(pcm []byte)         { r.audio = append(r.audio, bytes.Clone(pcm)) }
func (r *rig) SessionEnd(reason string) { r.events = append(r.events, "end: "+reason) }
func (r *rig) Status() Status           { return r.status }

func newRig(t testing.TB) *rig {
	r := &rig{t: t, now: time.Unix(1000, 0)}
	r.status = Status{Lines: 262, VideoReady: true, AudioReady: true}
	r.e = newEngine(r, DefaultTimeout, func(pkt []byte, to netip.AddrPort) {
		r.events = append(r.events, fmt.Sprintf("reply %d", len(pkt)))
		r.replies = append(r.replies, reply{to, bytes.Clone(pkt)})
	})
	return r
}

func (r *rig) from(src netip.AddrPort, pkt []byte) { r.e.datagram(r.now, src, pkt) }
func (r *rig) send(pkts ...[]byte) {
	for _, p := range pkts {
		r.from(relay, p)
	}
}

func (r *rig) wait(d time.Duration) {
	r.now = r.now.Add(d)
	r.e.tick(r.now)
}

// Small modes keep the tests fast; both take several datagrams per field.
var (
	testMode240p = groovy.Modeline{PClock: 6.7, HActive: 64, HBegin: 66, HEnd: 70, HTotal: 80,
		VActive: 32, VBegin: 33, VEnd: 34, VTotal: 40}
	testMode480i = groovy.Modeline{PClock: 6.7, HActive: 64, HBegin: 66, HEnd: 70, HTotal: 80,
		VActive: 64, VBegin: 65, VEnd: 66, VTotal: 81, Interlace: 1}
)

const testFieldBytes = 64 * 32 * 3 // 4 full chunks and 256 bytes

func initPkt(lz4Mode byte) []byte {
	return groovy.BuildInit(lz4Mode, groovy.AudioRate48000, 2, groovy.RGBMode888)
}

// open starts a session in the given mode and clears the records.
func (r *rig) open(lz4Mode byte, ml groovy.Modeline) {
	r.send(initPkt(lz4Mode), groovy.BuildSwitchres(ml))
	r.replies, r.events = nil, nil
}

func chunks(payload []byte) [][]byte {
	var out [][]byte
	for len(payload) > 0 {
		n := min(len(payload), groovy.MaxDatagram)
		out = append(out, payload[:n])
		payload = payload[n:]
	}
	return out
}

func noise(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func rawField(frame uint32, field uint8, bgr []byte) [][]byte {
	return append([][]byte{groovy.BuildBlitHeader(groovy.BlitOpts{Frame: frame, Field: field})}, chunks(bgr)...)
}

// 136 KB each, so reused.
var testCompressors = sync.Pool{New: func() any { return new(lz4.Compressor) }}

func lz4Block(bgr []byte) []byte {
	c := testCompressors.Get().(*lz4.Compressor)
	defer testCompressors.Put(c)
	dst := make([]byte, lz4.CompressBlockBound(len(bgr)))
	return dst[:groovy.LZ4CompressBlockInto(c, dst, bgr)]
}

func lz4Field(frame uint32, field uint8, bgr []byte) [][]byte {
	p := lz4Block(bgr)
	h := groovy.BuildBlitHeader(groovy.BlitOpts{Frame: frame, Field: field, Compressed: true, CompressedSize: uint32(len(p))})
	return append([][]byte{h}, chunks(p)...)
}

func deltaField(frame uint32, field uint8, prev, bgr []byte) [][]byte {
	d := make([]byte, len(bgr))
	for i := range d {
		d[i] = bgr[i] - prev[i]
	}
	p := lz4Block(d)
	h := groovy.BuildBlitHeader(groovy.BlitOpts{Frame: frame, Field: field, Compressed: true, Delta: true, CompressedSize: uint32(len(p))})
	return append([][]byte{h}, chunks(p)...)
}

func rawOrLZ4(compressed byte, frame uint32, field uint8, bgr []byte) [][]byte {
	if compressed == 1 {
		return lz4Field(frame, field, bgr)
	}
	return rawField(frame, field, bgr)
}

func audioChunk(pcm []byte) [][]byte {
	return append([][]byte{groovy.BuildAudioHeader(uint16(len(pcm)))}, chunks(pcm)...)
}

func drop(pkts [][]byte, i int) [][]byte {
	return append(append([][]byte{}, pkts[:i]...), pkts[i+1:]...)
}

// frames returns the frame numbers of the delivered fields.
func (r *rig) frames() []uint32 {
	var out []uint32
	for _, f := range r.fields {
		out = append(out, f.Frame)
	}
	return out
}

// echoes returns the frame echoes of the field ACKs sent so far.
func (r *rig) echoes() []uint32 {
	var out []uint32
	for _, p := range r.replies {
		if len(p.data) == groovy.ACKPacketSize {
			if a, _ := groovy.ParseACK(p.data); a.FrameEcho != 0 {
				out = append(out, a.FrameEcho)
			}
		}
	}
	return out
}

func wantList[T comparable](t *testing.T, what string, got []T, want ...T) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

// ---- commands ----

func TestInit_ACKBeforeHandler(t *testing.T) {
	r := newRig(t)
	r.send(initPkt(1))
	wantList(t, "events", r.events, "reply 13", "start")
	a := r.replies[0].ack(t)
	if a.FrameEcho != 0 || a.FPGAFrame != 0 || !a.VRAMReady() {
		t.Errorf("INIT ack = %+v", a)
	}
	want := Session{Sender: relay, Compressed: true, SampleRate: 48000, Channels: 2}
	if r.starts[0] != want {
		t.Errorf("session = %+v, want %+v", r.starts[0], want)
	}
}

// The INIT ACK goes out before the player can have started, so its audio bit
// tells what the session supports; later ACKs tell what the player reports.
func TestInit_ACKAudioBitIsSessionSupport(t *testing.T) {
	r := newRig(t)
	r.status.AudioReady = false
	r.open(0, testMode480i)
	r.send(initPkt(0), groovy.BuildSwitchres(testMode480i), groovy.BuildGetStatus(),
		groovy.BuildBlitHeader(groovy.BlitOpts{Frame: 1, Duplicate: true}))
	var got []bool
	for _, p := range r.replies {
		got = append(got, p.ack(t).AudioReady())
	}
	wantList(t, "audio bits of INIT, GET_STATUS and field ACK", got, true, false, false)

	// And the other way round: a player that is still ready does not make a
	// silent session look like it wants audio.
	r.status.AudioReady = true
	r.replies = nil
	r.send(groovy.BuildInit(0, groovy.AudioRateOff, 0, groovy.RGBMode888))
	if r.replies[0].ack(t).AudioReady() {
		t.Error("audio bit set for a session without audio")
	}
}

func TestInit_AudioFormats(t *testing.T) {
	for _, tc := range []struct {
		rate, chans         byte
		wantRate, wantChans int
	}{
		{groovy.AudioRate48000, 2, 48000, 2},
		{groovy.AudioRate44100, 2, 44100, 2},
		{groovy.AudioRateOff, 2, 0, 0},
		{groovy.AudioRate22050, 2, 0, 0},
		{groovy.AudioRate48000, 1, 0, 0},
		{groovy.AudioRate48000, 0, 0, 0},
		{99, 2, 0, 0},
	} {
		r := newRig(t)
		r.send([]byte{groovy.CmdInit, 0, tc.rate, tc.chans, 0})
		if len(r.starts) != 1 {
			t.Fatalf("%+v: no session", tc)
		}
		if s := r.starts[0]; s.SampleRate != tc.wantRate || s.Channels != tc.wantChans {
			t.Errorf("%+v: got %d Hz, %d channels", tc, s.SampleRate, s.Channels)
		}
		if got := r.replies[0].ack(t).AudioReady(); got != (tc.wantRate > 0) {
			t.Errorf("%+v: audio bit = %v", tc, got)
		}
		// The PCM of a session without audio must not be read as commands.
		pcm := bytes.Repeat([]byte{groovy.CmdClose}, 1473)
		r.send(audioChunk(pcm)...)
		if want := tc.wantRate > 0; (len(r.audio) == 1) != want || !r.e.active {
			t.Errorf("%+v: audio delivered %d times, active %v", tc, len(r.audio), r.e.active)
		}
	}
}

func TestInit_OtherLengthsIgnored(t *testing.T) {
	r := newRig(t)
	r.send([]byte{2, 1, 3, 2}, []byte{2, 1, 3, 2, 0, 4}, []byte{2})
	if len(r.replies) != 0 || len(r.events) != 0 {
		t.Fatalf("got %v", r.events)
	}
}

func TestVersionAndStatus_AnsweredForAnyone(t *testing.T) {
	r := newRig(t)
	check := func(src netip.AddrPort) {
		t.Helper()
		r.replies = nil
		r.from(src, groovy.BuildGetVersion())
		r.from(src, groovy.BuildGetStatus())
		if len(r.replies) != 2 || r.replies[0].to != src || r.replies[1].to != src {
			t.Fatalf("replies = %+v", r.replies)
		}
		if !bytes.Equal(r.replies[0].data, []byte{1}) {
			t.Errorf("version reply = %v", r.replies[0].data)
		}
		if a := r.replies[1].ack(t); a.FrameEcho != 0 {
			t.Errorf("status echo = %d, want 0", a.FrameEcho)
		}
	}
	check(relay) // no session yet
	r.open(0, testMode480i)
	check(relay)
	check(other)
	// Also while the active sender is in the middle of a field.
	f := noise(1, testFieldBytes)
	pkts := rawField(1, 0, f)
	r.send(pkts[:3]...)
	check(other)
	r.send(pkts[3:]...)
	if len(r.fields) != 1 || !bytes.Equal(r.fields[0].BGR, f) {
		t.Error("query from another address disturbed the field")
	}
}

func TestSwitchres_NoReply(t *testing.T) {
	r := newRig(t)
	r.send(initPkt(1))
	r.events = nil
	r.send(groovy.BuildSwitchres(groovy.NTSC480i60))
	wantList(t, "events", r.events, "mode")
	if r.modes[0] != groovy.NTSC480i60 {
		t.Errorf("mode = %+v", r.modes[0])
	}
}

func TestClose(t *testing.T) {
	r := newRig(t)
	r.open(1, testMode480i)
	r.send(groovy.BuildClose())
	wantList(t, "events", r.events, "end: "+EndClosed)
	r.send(groovy.BuildClose()) // no session: nothing
	r.send(lz4Field(1, 0, noise(1, testFieldBytes))...)
	if len(r.events) != 1 || len(r.fields) != 0 {
		t.Errorf("traffic after CLOSE had an effect: %v", r.events)
	}
}

func TestBlit_RawAndDuplicate(t *testing.T) {
	r := newRig(t)
	r.open(0, testMode480i)
	a, b := noise(1, testFieldBytes), noise(2, testFieldBytes)
	r.send(rawField(1, 0, a)...)
	r.send(rawField(2, 1, b)...)
	r.send(groovy.BuildBlitHeader(groovy.BlitOpts{Frame: 3, Field: 0, Duplicate: true}))
	r.send(rawField(4, 1, a)...)
	wantList(t, "frames", r.frames(), 1, 2, 4)
	wantList(t, "echoes", r.echoes(), 1, 2, 3, 4)
	if !bytes.Equal(r.fields[1].BGR, b) || r.fields[1].Field != 1 {
		t.Error("field 2 wrong")
	}
}

func TestBlit_LZ4AndDelta(t *testing.T) {
	r := newRig(t)
	r.open(1, testMode480i)
	pic := make([][]byte, 7)
	for i := range pic {
		pic[i] = noise(int64(i/3), testFieldBytes)
		pic[i][i] ^= 0xFF
	}
	r.send(lz4Field(1, 0, pic[1])...)
	r.send(lz4Field(2, 1, pic[2])...)
	r.send(deltaField(3, 0, pic[1], pic[3])...)
	r.send(deltaField(4, 1, pic[2], pic[4])...)
	r.send(deltaField(5, 0, pic[3], pic[5])...)
	r.send(lz4Field(6, 1, pic[6])...)
	wantList(t, "frames", r.frames(), 1, 2, 3, 4, 5, 6)
	for _, f := range r.fields {
		if !bytes.Equal(f.BGR, pic[f.Frame]) {
			t.Errorf("frame %d wrong", f.Frame)
		}
		if f.Field != uint8(f.Frame+1)&1 {
			t.Errorf("frame %d has field %d", f.Frame, f.Field)
		}
	}
}

func TestBlit_ACKOnHeaderWithEchoes(t *testing.T) {
	r := newRig(t)
	r.open(0, testMode480i)
	r.status.RasterField = 1
	r.send(groovy.BuildBlitHeader(groovy.BlitOpts{Frame: 7, VSync: 30}))
	if len(r.replies) != 1 {
		t.Fatalf("%d replies to a header, want 1 before any payload", len(r.replies))
	}
	a := r.replies[0].ack(t)
	if a.FrameEcho != 7 || a.VCountEcho != 30 || a.Status != 1|1<<5|1<<6 {
		t.Errorf("ack = %+v", a)
	}
}

func TestStatusBits(t *testing.T) {
	r := newRig(t)
	r.status = Status{}
	r.send(initPkt(0), groovy.BuildGetStatus())
	if got := r.replies[1].ack(t).Status; got != 0 {
		t.Errorf("status = %08b, want 0", got)
	}
	r.status = Status{AudioReady: true}
	r.send(groovy.BuildInit(0, groovy.AudioRateOff, 0, 0), groovy.BuildGetStatus())
	if got := r.replies[3].ack(t).Status; got != 0 {
		t.Errorf("status without audio = %08b, want 0", got)
	}
}

func TestBlit_ProgressiveIsAlwaysFieldZero(t *testing.T) {
	r := newRig(t)
	r.open(1, testMode240p)
	a, b := noise(1, testFieldBytes), noise(2, testFieldBytes)
	r.send(lz4Field(1, 1, a)...)
	r.send(deltaField(2, 0, a, b)...)
	if len(r.fields) != 2 || r.fields[0].Field != 0 || !bytes.Equal(r.fields[1].BGR, b) {
		t.Errorf("got frames %v", r.frames())
	}
}

// Interlace mode 2 sends whole frames for an interlaced raster.
func TestBlit_WholeFramesAreSplit(t *testing.T) {
	r := newRig(t)
	ml := testMode480i
	ml.Interlace = 2
	r.open(1, ml)
	frame := noise(1, 2*testFieldBytes)
	r.send(lz4Field(1, 0, frame)...)
	if len(r.fields) != 2 {
		t.Fatalf("%d fields, want 2", len(r.fields))
	}
	const row = 64 * 3
	for i := 0; i < 64; i++ {
		f := r.fields[i%2]
		if int(f.Field) != i%2 || !bytes.Equal(f.BGR[i/2*row:][:row], frame[i*row:][:row]) {
			t.Fatalf("line %d wrong", i)
		}
	}
}

func TestBlit_OtherPixelFormatsAreFollowedButDropped(t *testing.T) {
	for mode, bpp := range map[byte]int{groovy.RGBMode8888: 4, groovy.RGBMode565: 2} {
		for _, compressed := range []byte{0, 1} {
			r := newRig(t)
			r.send(groovy.BuildInit(compressed, 3, 2, mode), groovy.BuildSwitchres(testMode480i))
			if r.starts[0].RGBMode != mode {
				t.Errorf("RGBMode = %d", r.starts[0].RGBMode)
			}
			bgr := bytes.Repeat([]byte{groovy.CmdClose}, 64*32*bpp)
			r.send(rawOrLZ4(compressed, 1, 0, bgr)...)
			r.send(audioChunk(noise(1, 3200))...)
			r.send(rawOrLZ4(compressed, 2, 1, bgr)...)
			if len(r.fields) != 0 || len(r.audio) != 1 || r.stats().DamagedFields != 0 {
				t.Errorf("mode %d lz4 %d: %d fields, %d audio, %d damaged", mode, compressed, len(r.fields), len(r.audio), r.stats().DamagedFields)
			}
			wantList(t, "echoes", r.echoes(), 1, 2)
		}
	}
}

func TestBlit_BeforeSwitchres(t *testing.T) {
	r := newRig(t)
	r.send(initPkt(0))
	// Pixels that all read as commands.
	r.send(rawField(1, 0, bytes.Repeat([]byte{groovy.CmdClose}, 1473))...)
	if len(r.fields) != 0 || !r.e.active {
		t.Errorf("fields %d, active %v", len(r.fields), r.e.active)
	}
	r.send(groovy.BuildSwitchres(testMode480i))
	r.send(rawField(2, 0, noise(1, testFieldBytes))...)
	wantList(t, "frames", r.frames(), 2)
}

func TestSwitchres_AbsurdSizeAllocatesNothing(t *testing.T) {
	r := newRig(t)
	ml := groovy.Modeline{HActive: 65535, VActive: 65535, HTotal: 65535, VTotal: 65535}
	r.send(initPkt(1), groovy.BuildSwitchres(ml))
	r.send(groovy.BuildBlitHeader(groovy.BlitOpts{Frame: 1, Compressed: true, CompressedSize: 1 << 31}))
	r.send(make([]byte, 1472))
	if cap(r.e.reasm.buf) != 0 || len(r.fields) != 0 {
		t.Error("absurd mode was used")
	}
}

// Headers that do not fit the session's compression carry nothing we can show,
// and must not derail what follows.
func TestBlit_WrongVariantForSession(t *testing.T) {
	t.Run("raw header with LZ4 on", func(t *testing.T) {
		r := newRig(t)
		r.open(1, testMode480i)
		r.send(lz4Field(1, 0, noise(1, testFieldBytes))...)
		r.send(rawField(2, 1, bytes.Repeat([]byte{1}, testFieldBytes))...)
		r.send(lz4Field(3, 0, noise(3, testFieldBytes))...)
		wantList(t, "frames", r.frames(), 1, 3)
	})
	t.Run("LZ4 header with LZ4 off", func(t *testing.T) {
		r := newRig(t)
		r.open(0, testMode480i)
		r.send(lz4Field(1, 0, noise(1, testFieldBytes))...)
		r.send(rawField(2, 1, noise(2, testFieldBytes))...)
		wantList(t, "frames", r.frames(), 2)
	})
	t.Run("duplicate with LZ4 on", func(t *testing.T) {
		r := newRig(t)
		r.open(1, testMode480i)
		a := noise(1, testFieldBytes)
		r.send(lz4Field(1, 0, a)...)
		r.send(groovy.BuildBlitHeader(groovy.BlitOpts{Frame: 2, Field: 1, Duplicate: true}))
		r.send(deltaField(3, 0, a, noise(3, testFieldBytes))...)
		wantList(t, "frames", r.frames(), 1, 3)
	})
}

// ---- sessions ----

func TestTakeover(t *testing.T) {
	r := newRig(t)
	r.open(0, testMode480i)
	f := rawField(1, 0, noise(1, testFieldBytes))
	r.send(f[:3]...)

	// Everything but INIT from another sender is ignored, also mid-field.
	r.events = nil
	r.from(other, groovy.BuildClose())
	r.from(other, groovy.BuildSwitchres(testMode240p))
	r.from(other, make([]byte, 1472))
	r.from(other, []byte{2, 1, 3, 2}) // invalid INIT
	for _, p := range rawField(9, 0, noise(9, testFieldBytes)) {
		r.from(other, p)
	}
	if len(r.events) != 0 || len(r.fields) != 0 {
		t.Fatalf("another sender had an effect: %v", r.events)
	}

	r.from(other, initPkt(1))
	wantList(t, "events", r.events, "reply 13", "end: "+EndReplaced, "start")
	if r.replies[len(r.replies)-1].to != other {
		t.Error("ACK went to the old sender")
	}
	r.from(other, groovy.BuildSwitchres(testMode480i))
	r.send(f[3:]...) // the old sender goes on for a while
	r.send(groovy.BuildClose())
	for _, p := range lz4Field(1, 0, noise(2, testFieldBytes)) {
		r.from(other, p)
	}
	if len(r.fields) != 1 || !r.e.active {
		t.Errorf("new session: %d fields, active %v", len(r.fields), r.e.active)
	}
}

func TestInit_FromSameSenderRestarts(t *testing.T) {
	r := newRig(t)
	r.open(1, testMode480i)
	a := noise(1, testFieldBytes)
	r.send(lz4Field(1, 0, a)...)
	r.events = nil
	r.send(initPkt(1))
	wantList(t, "events", r.events, "reply 13", "end: "+EndRestart, "start")
	r.send(groovy.BuildSwitchres(testMode480i))
	r.send(deltaField(1, 0, a, a)...)
	if len(r.fields) != 1 {
		t.Error("delta history survived INIT")
	}
}

func TestTimeout(t *testing.T) {
	r := newRig(t)
	r.open(1, testMode480i)
	for i := 0; i < 10; i++ { // keepalives hold the session
		r.wait(9 * time.Second)
		r.send(groovy.BuildGetStatus())
	}
	r.events = nil
	for i := 0; i < 9; i++ { // others' traffic does not
		r.wait(time.Second)
		r.from(other, groovy.BuildGetStatus())
	}
	if !r.e.active {
		t.Fatal("ended early")
	}
	r.events = nil
	r.wait(time.Second)
	wantList(t, "events", r.events, "end: "+EndTimeout)

	// The timeout also applies if the next datagram comes before the next tick.
	r.open(1, testMode480i)
	r.now = r.now.Add(DefaultTimeout)
	r.send(lz4Field(1, 0, noise(1, testFieldBytes))...)
	if r.e.active || len(r.fields) != 0 {
		t.Error("field accepted after the timeout")
	}
}

// ---- garbage ----

func TestGarbage(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	r := newRig(t)
	for _, compressed := range []byte{0, 1} {
		r.open(compressed, testMode480i)
		for i := 0; i < 50000; i++ {
			n := rng.Intn(40)
			if i%10 == 0 {
				n = rng.Intn(2000)
			}
			p := make([]byte, n)
			rng.Read(p)
			if n > 0 && i%2 == 0 {
				p[0] = byte(rng.Intn(10)) // more likely to be a command
			}
			r.now = r.now.Add(time.Millisecond)
			r.from([]netip.AddrPort{relay, other}[rng.Intn(2)], p)
		}
	}
	// Still works.
	r.open(0, testMode480i)
	r.fields = nil
	r.send(rawField(1, 0, noise(1, testFieldBytes))...)
	if len(r.fields) != 1 {
		t.Error("receiver stuck after garbage")
	}
}

func TestEmptyDatagram(t *testing.T) {
	r := newRig(t)
	r.send([]byte{})
	r.open(0, testMode480i)
	r.send([]byte{})
}

// A session without a usable SWITCHRES must not look healthy to the sender,
// but must not steer it either.
func TestBlit_NoModeIsNotReady(t *testing.T) {
	r := newRig(t)
	r.open(1, testMode480i)
	r.send(lz4Field(1, 0, noise(1, testFieldBytes))...)
	r.status.Seq, r.status.Line = 1234, 100
	r.send(initPkt(1))
	r.replies, r.fields = nil, nil
	r.send(lz4Field(2, 1, noise(2, testFieldBytes))...)
	a := r.replies[0].ack(t)
	if a.VRAMReady() || a.FrameEcho != 2 || a.FPGAFrame != 1 || a.FPGAVCount != 0 {
		t.Errorf("ack without a mode = %+v", a)
	}
	if !r.e.noModeWarned || len(r.fields) != 0 {
		t.Errorf("warned %v, %d fields", r.e.noModeWarned, len(r.fields))
	}
	r.send(groovy.BuildSwitchres(testMode480i))
	r.send(lz4Field(3, 0, noise(3, testFieldBytes))...)
	if a := r.replies[1].ack(t); !a.VRAMReady() || len(r.fields) != 1 {
		t.Errorf("after SWITCHRES: ack %+v, %d fields", a, len(r.fields))
	}
}
