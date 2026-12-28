//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"math"
	"math/rand"
	"net"
	"net/netip"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/dataplane"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/ffmpeg"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovynet"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/app"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/audio"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/render"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovyrecv"
)

// TestGroovyPi casts from the relay's real data plane (Plane and Sender) to the
// GroovyPi receiver app, whose display and sound card are simulated. A UDP proxy
// between them sees every datagram and can lose chosen ones.
//
// The display's time is the PC's clock, so a busy PC makes fields late. The
// checks of timing therefore look at medians and majorities over many fields,
// and count only if the PC kept time (see timing). What was shown must be right
// in any case.
func TestGroovyPi(t *testing.T) {
	logs := captureRelayLog(t)
	pulse := startPulse(t)
	whole := newTiming(pulse)
	t.Run("cast", func(t *testing.T) {
		t.Run("480i LZ4", func(t *testing.T) { t.Parallel(); testIntact(t, pulse, groovy.NTSC480i60, dataplane.CodecLZ4) })
		t.Run("240p raw", func(t *testing.T) { t.Parallel(); testIntact(t, pulse, groovy.NTSC240p60, dataplane.CodecRaw) })
		t.Run("sound", func(t *testing.T) { t.Parallel(); testSound(t, pulse) })
		for _, ml := range []groovy.Modeline{groovy.NTSC480i60, groovy.NTSC240p60} {
			for _, speed := range []float64{1.001, 0.999} {
				t.Run(fmt.Sprintf("drift %d lines x%g", ml.VActive, speed), func(t *testing.T) {
					t.Parallel()
					testDrift(t, pulse, logs, ml, speed)
				})
			}
		}
		for name, ml := range map[string]groovy.Modeline{"480i": groovy.NTSC480i60, "240p": groovy.NTSC240p60} {
			t.Run("loss "+name, func(t *testing.T) { t.Parallel(); testLoss(t, pulse, logs, ml) })
			t.Run("stall "+name+" LZ4", func(t *testing.T) { t.Parallel(); testStall(t, pulse, logs, ml, dataplane.CodecLZ4) })
			t.Run("stall "+name+" raw", func(t *testing.T) { t.Parallel(); testStall(t, pulse, logs, ml, dataplane.CodecRaw) })
		}
		t.Run("seek and close", func(t *testing.T) { t.Parallel(); testSeekAndClose(t, pulse) })
		t.Run("silence", func(t *testing.T) { t.Parallel(); testSilence(t, pulse) })
		t.Run("takeover", func(t *testing.T) { t.Parallel(); testTakeover(t, pulse) })
	})
	// The relay's own verdict on the field relation, over all 480i casts.
	if locked, want := logs.locked.Load(), logs.expected.Load(); locked < want {
		whole.errorf("the relay locked onto the field relation in %d casts, want at least %d", locked, want)
	}
	if n := logs.slipped.Load(); n != 0 {
		whole.errorf("the relay reports %d field slips", n)
	}
	whole.done(t)
}

// ---- timing ----

// pulse wakes up regularly to find out whether the PC keeps time. It has
// nothing to do with the relay or the receiver, so it cannot excuse them.
type pulse struct {
	mu   sync.Mutex
	late []time.Time // one for each period in which it did not wake up in time
}

const pulsePeriod = 10 * time.Millisecond

func startPulse(t *testing.T) *pulse {
	p := &pulse{}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for due := time.Now(); ; {
			due = due.Add(pulsePeriod)
			select {
			case <-stop:
				return
			case <-time.After(time.Until(due)):
			}
			for time.Since(due) > pulsePeriod/2 {
				p.mu.Lock()
				p.late = append(p.late, due)
				p.mu.Unlock()
				due = due.Add(pulsePeriod)
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
	return p
}

// lateSince is the share of late periods since then.
func (p *pulse) lateSince(from time.Time) float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, at := range p.late {
		if at.After(from) {
			n++
		}
	}
	return float64(n) / (float64(time.Since(from)/pulsePeriod) + 1)
}

// timing collects the failures that a busy PC can cause as well as a bug.
type timing struct {
	pulse  *pulse
	start  time.Time
	failed []string
}

func newTiming(p *pulse) *timing { return &timing{pulse: p, start: time.Now()} }

func (c *timing) errorf(format string, args ...any) {
	c.failed = append(c.failed, fmt.Sprintf(format, args...))
}

// done reports them, or skips the test if the PC did not keep time. It comes
// last, after all checks that hold on any PC.
func (c *timing) done(t *testing.T) {
	t.Helper()
	late := c.pulse.lateSince(c.start)
	t.Logf("the PC was late in %.2f%% of the time", late*100)
	if len(c.failed) == 0 {
		return
	}
	if late > maxLate {
		t.Skipf("this PC is too busy to check the timing: %q", c.failed)
	}
	for _, f := range c.failed {
		t.Error(f)
	}
}

// maxLate is above the 0% of an idle PC and far below the 60% at which the timing
// checks were seen to fail for lack of CPU time.
const maxLate = 0.03

// relayLog counts what the relay logs about the field relation, and keeps the
// receiver's summary of each cast. Neither is available in another way.
type relayLog struct {
	slog.Handler
	locked, slipped atomic.Int32
	expected        atomic.Int32 // casts long enough to lock
	ended           sync.Map     // sender's address -> figures as map[string]uint64
}

func (l *relayLog) Handle(ctx context.Context, r slog.Record) error {
	switch r.Message {
	case "field parity locked to CRT raster":
		l.locked.Add(1)
	case "field parity slipped; fields now land on the opposite raster field":
		l.slipped.Add(1)
	case "cast ended":
		sender, figures := "", map[string]uint64{}
		r.Attrs(func(a slog.Attr) bool {
			switch a.Value.Kind() {
			case slog.KindString:
				if a.Key == "sender" {
					sender = a.Value.String()
				}
			case slog.KindUint64:
				figures[a.Key] = a.Value.Uint64()
			}
			return true
		})
		l.ended.Store(sender, figures)
	}
	return l.Handler.Handle(ctx, r)
}

func captureRelayLog(t *testing.T) *relayLog {
	l := &relayLog{Handler: slog.NewTextHandler(os.Stderr, nil)}
	old, out, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(l))
	t.Cleanup(func() {
		slog.SetDefault(old)
		log.SetOutput(out) // SetDefault redirected it
		log.SetFlags(flags)
	})
	return l
}

// ---- pictures ----

const piRow = render.Width * 3

// piNoise is static content that does not compress.
var piNoise = func() []byte {
	b := make([]byte, 4*piRow)
	rand.New(rand.NewSource(1)).Read(b)
	return b
}()

// pictures generates frames in which every line says which source, frame and
// line it is. Frame n is the source of the nth field on the wire.
type pictures struct {
	source byte
	noise  int  // bytes of each line that do not compress
	moving bool // the noise differs from frame to frame
	n      uint32
}

func (s *pictures) ReadFrame(dst []byte) {
	s.n++
	for y := 0; len(dst) > 0; y++ {
		s.line(dst[:piRow], s.n, y)
		dst = dst[piRow:]
	}
}

func (s *pictures) line(dst []byte, n uint32, y int) {
	const id = 120
	dst[0], dst[1], dst[2], dst[3] = s.source, byte(y), byte(y>>8), 0xA5
	binary.LittleEndian.PutUint32(dst[4:], n)
	binary.LittleEndian.PutUint32(dst[8:], ^n)
	for i := 12; i < id; i *= 2 {
		copy(dst[i:id], dst[:i])
	}
	at := y * 7
	if s.moving {
		at += int(n%64) * 11
	}
	copy(dst[id:id+s.noise], piNoise[at:])
	rest := dst[id+s.noise:]
	rest[0] = byte(y)
	for i := 1; i < len(rest); i *= 2 {
		copy(rest[i:], rest[:i])
	}
}

// ---- display ----

// shownField is one field as the app put it on screen.
type shownField struct {
	n     uint32 // which of the source's frames
	src   byte
	field uint8   // the lines it was put on
	at    float64 // when, in refreshes of the display
	seq   uint64
}

// screen checks and records everything the app presents.
type screen struct {
	*render.Fake
	sources map[byte]*pictures // for checking only

	mu       sync.Mutex
	fields   []shownField
	bad      []string
	drawings int // logo or message frames
	order    []string
	line     [piRow]byte
}

func newScreen(sources ...*pictures) *screen {
	s := &screen{Fake: render.NewFake(time.Now), sources: map[byte]*pictures{}}
	for _, p := range sources {
		c := *p
		s.sources[p.source] = &c
	}
	s.SetHistory(0)
	s.OnPresent(s.presented)
	return s
}

func (s *screen) presented(p render.Presentation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	what := ""
	if p.Frame {
		if len(bytes.Trim(p.BGR, "\x00")) == 0 {
			what = "black"
		} else {
			what = "logo"
			s.drawings++
		}
	} else {
		lines := float64(263)
		if p.Preset == render.Preset480i {
			lines = 262
		}
		f := shownField{field: p.Field, seq: p.Seq, at: float64(p.Seq) + float64(p.Line)/lines}
		f.src, f.n = p.BGR[0], binary.LittleEndian.Uint32(p.BGR[4:])
		s.fields = append(s.fields, f)
		if err := s.check(p, f); err != nil && len(s.bad) < 5 {
			s.bad = append(s.bad, err.Error())
		}
		what = fmt.Sprintf("source %d", f.src)
	}
	if n := len(s.order); n == 0 || s.order[n-1] != what {
		s.order = append(s.order, what)
	}
}

// check compares every byte with what the source generated for these lines.
func (s *screen) check(p render.Presentation, f shownField) error {
	src := s.sources[f.src]
	if src == nil {
		return fmt.Errorf("field %d of the display: not a picture of ours", len(s.fields))
	}
	first, step := 0, 1
	if p.Preset == render.Preset480i {
		first, step = int(p.Field), 2
	}
	for i := 0; i*piRow < len(p.BGR); i++ {
		y := first + i*step
		src.line(s.line[:], f.n, y)
		if !bytes.Equal(p.BGR[i*piRow:][:piRow], s.line[:]) {
			return fmt.Errorf("frame %d on field %d: line %d is wrong", f.n, p.Field, y)
		}
	}
	return nil
}

func (s *screen) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.fields)
}

func (s *screen) shown() []shownField {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.fields)
}

// expectIntact fails if any picture was damaged or on the wrong lines.
func (s *screen) expectIntact(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, bad := range s.bad {
		t.Error(bad)
	}
}

// history is what was shown, in order, without repeats.
func (s *screen) history() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.order)
}

func (s *screen) waitFields(t *testing.T, n int) {
	t.Helper()
	piWait(t, fmt.Sprintf("%d fields on screen", n), func() bool { return s.count() >= n })
}

// waitLogo waits until the logo is running again.
func (s *screen) waitLogo(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	from := s.drawings
	s.mu.Unlock()
	piWait(t, "the logo", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.drawings >= from+10 && s.order[len(s.order)-1] == "logo"
	})
}

func piWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(40 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// ---- sound ----

// soundCard plays in real time, like a device with an 80 ms buffer.
type soundCard struct {
	mu   sync.Mutex
	rate int
	end  time.Time // when what is queued will have been played
	pcm  []byte
}

func (c *soundCard) open(_ string, rate, channels int) (audio.Output, error) {
	if channels != 2 {
		return nil, fmt.Errorf("%d channels", channels)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rate, c.end = rate, time.Time{}
	return c, nil
}

func (c *soundCard) queued() time.Duration { return max(0, time.Until(c.end)) }

func (c *soundCard) Write(pcm []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.queued() > 80*time.Millisecond {
		c.mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		c.mu.Lock()
	}
	frames := len(pcm) / 4
	c.end = time.Now().Add(c.queued() + time.Duration(frames)*time.Second/time.Duration(c.rate))
	c.pcm = append(c.pcm, pcm...)
	return frames, nil
}

func (c *soundCard) Delay() (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return int(c.queued() * time.Duration(c.rate) / time.Second), nil
}

func (c *soundCard) Close() error { return nil }

func (c *soundCard) played() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.pcm)
}

// ---- receiver ----

type receiver struct {
	*screen
	sound *soundCard
	wire  *wire
}

func startReceiver(t *testing.T, s *screen, timeout time.Duration) *receiver {
	t.Helper()
	r := &receiver{screen: s, sound: &soundCard{}}
	cfg := app.DefaultConfig()
	cfg.Port = 0
	a := app.New(cfg, s, r.sound.open, app.Options{Timeout: timeout, IP: net.IPv4(127, 0, 0, 1)})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("the receiver stopped with %v", err)
		}
	})
	piWait(t, "the receiver's socket", func() bool { return a.Addr() != nil })
	r.wire = newWire(t, a.Addr().(*net.UDPAddr))
	return r
}

// ---- network ----

// datagram is what a drop rule gets to see.
type datagram struct {
	field  int // which field on the wire this belongs to, from 1; 0 = none
	chunk  int // 0 is the header, then the payload from 1
	chunks int // payload datagrams
}

// wireField is one field header as sent.
type wireField struct {
	frame uint32
	field uint8
	delta bool
}

// wire is a UDP proxy in front of the receiver.
type wire struct {
	front  *net.UDPConn
	target *net.UDPAddr
	drop   func(datagram) bool // set before the first cast
	hole   atomic.Bool         // lose everything

	mu      sync.Mutex
	senders map[netip.AddrPort]*wireSender
	wg      sync.WaitGroup
}

// wireSender follows one sender's datagrams. Nothing is lost before the proxy,
// so counting bytes is enough to tell headers from payload.
type wireSender struct {
	back *net.UDPConn

	mu         sync.Mutex
	fields     []wireField // those with a payload
	acks       []groovy.ACK
	closes     int
	fieldBytes int
	cur        datagram
	left       int
}

// growBuffer enlarges a socket's receive buffer as far as the system allows. Some
// refuse a size above their limit, others silently grant less.
func growBuffer(conn *net.UDPConn) {
	for size := 8 << 20; size >= 64<<10 && conn.SetReadBuffer(size) != nil; {
		size /= 2
	}
}

// bufferCapacity finds out how much a socket really holds while nobody reads, up
// to want bytes. That counts the system's overhead, which no option reports.
func bufferCapacity(t *testing.T, want int) (bytes int) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	growBuffer(conn)
	out, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	pkt := make([]byte, groovy.MaxDatagram)
	for sent := 0; sent < want; sent += len(pkt) {
		if _, err := out.Write(pkt); err != nil {
			break
		}
	}
	for {
		_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		n, err := conn.Read(pkt)
		if err != nil {
			return bytes
		}
		bytes += n
	}
}

func newWire(t *testing.T, target *net.UDPAddr) *wire {
	t.Helper()
	front, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	growBuffer(front)
	w := &wire{front: front, target: target, senders: map[netip.AddrPort]*wireSender{}}
	w.wg.Add(1)
	go w.forward()
	t.Cleanup(func() {
		front.Close()
		w.mu.Lock()
		for _, s := range w.senders {
			s.back.Close()
		}
		w.mu.Unlock()
		w.wg.Wait()
	})
	return w
}

func (w *wire) forward() {
	defer w.wg.Done()
	buf := make([]byte, 64<<10)
	for {
		n, from, err := w.front.ReadFromUDPAddrPort(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			continue // a sender that went away
		}
		s := w.sender(from)
		if s == nil {
			return
		}
		d := s.sent(buf[:n])
		if w.hole.Load() || w.drop != nil && w.drop(d) {
			continue
		}
		_, _ = s.back.Write(buf[:n])
	}
}

// sender returns the state of the sender at this address. Each has a socket of
// its own towards the receiver, which tells senders apart by address.
func (w *wire) sender(from netip.AddrPort) *wireSender {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s := w.senders[from]; s != nil {
		return s
	}
	back, err := net.DialUDP("udp4", nil, w.target)
	if err != nil {
		return nil
	}
	_ = back.SetWriteBuffer(8 << 20)
	s := &wireSender{back: back}
	w.senders[from] = s
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		buf := make([]byte, 64)
		for {
			n, err := back.Read(buf)
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				continue
			}
			if w.hole.Load() {
				continue
			}
			s.replied(buf[:n])
			_, _ = w.front.WriteToUDPAddrPort(buf[:n], from)
		}
	}()
	return s
}

func (s *wireSender) sent(data []byte) datagram {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.left > 0 {
		s.left -= len(data)
		if s.cur.field > 0 {
			s.cur.chunk++
		}
		return s.cur
	}
	s.cur = datagram{}
	cmd, err := groovyrecv.ParseCommand(data)
	if err != nil {
		return s.cur
	}
	switch cmd.Type {
	case groovy.CmdInit:
		s.fields, s.acks = nil, nil
	case groovy.CmdClose:
		s.closes++
	case groovy.CmdSwitchres:
		ml, _ := groovyrecv.ParseModeline(data)
		s.fieldBytes = groovy.FieldPayloadBytes(ml.HActive, ml.VActive, ml.Interlace, 3)
	case groovy.CmdAudio:
		s.left = int(binary.LittleEndian.Uint16(data[1:3]))
	case groovy.CmdBlitFieldVSync:
		if cmd.Blit.Duplicate {
			break
		}
		s.left = s.fieldBytes
		if cmd.Blit.Compressed {
			s.left = int(cmd.Blit.CompressedSize)
		}
		s.fields = append(s.fields, wireField{frame: cmd.Blit.Frame, field: cmd.Blit.Field, delta: cmd.Blit.Delta})
		s.cur = datagram{field: len(s.fields), chunks: (s.left + groovy.MaxDatagram - 1) / groovy.MaxDatagram}
	}
	return s.cur
}

func (s *wireSender) replied(data []byte) {
	ack, err := groovy.ParseACK(data)
	if err != nil || ack.FrameEcho == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acks = append(s.acks, ack)
}

func (s *wireSender) seen() (fields []wireField, acks []groovy.ACK, closes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.fields), slices.Clone(s.acks), s.closes
}

// figures waits for the receiver's summary of this relay's cast.
func (r *relay) figures(logs *relayLog) map[string]uint64 {
	r.t.Helper()
	addr := r.wireSender().back.LocalAddr().String()
	var got any
	piWait(r.t, "the receiver's summary", func() (ok bool) { got, ok = logs.ended.Load(addr); return ok })
	return got.(map[string]uint64)
}

// ---- relay ----

// relay is a sender with its socket, which the relay keeps between casts.
type relay struct {
	t      *testing.T
	sender *groovynet.Sender
	wire   *wire
	pulse  *pulse
}

func newRelay(t *testing.T, w *wire, p *pulse) *relay {
	t.Helper()
	s, err := groovynet.NewSender("127.0.0.1", w.front.LocalAddr().(*net.UDPAddr).Port, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return &relay{t: t, sender: s, wire: w, pulse: p}
}

// seen is what went over the wire since the last INIT.
func (r *relay) seen() (fields []wireField, acks []groovy.ACK, closes int) {
	return r.wireSender().seen()
}

func (r *relay) wireSender() *wireSender {
	return r.wire.sender(netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(r.sender.SourcePort())))
}

func piPlane(ml groovy.Modeline, codec dataplane.Codec, src dataplane.FrameSource) dataplane.PlaneConfig {
	return dataplane.PlaneConfig{
		Modeline:      ml,
		FieldWidth:    int(ml.HActive),
		FieldHeight:   ml.FieldHeight(),
		BytesPerPixel: 3,
		RGBMode:       groovy.RGBMode888,
		Codec:         codec,
		Frames:        src,
	}
}

// cast runs the relay's data plane until stop, which returns once it has ended.
func (r *relay) cast(cfg dataplane.PlaneConfig) (stop func()) {
	cfg.Sender = r.sender
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		for {
			from := time.Now()
			err := dataplane.NewPlane(cfg).Run(ctx)
			// The relay waits only 3 x 60 ms for the answer to INIT.
			if groovynet.IsInitACKTimeout(err) && r.pulse.lateSince(from) > maxLate {
				continue
			}
			done <- err
			return
		}
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
				r.t.Errorf("the relay's data plane ended with %v", err)
			}
		})
	}
	r.t.Cleanup(stop)
	return stop
}

// ---- cases ----

// skipSmallBuffers skips a raw cast where a socket cannot hold two raw fields.
// The relay sends each as one burst of half a megabyte, so a reader that is a
// little late would lose some of it. The other casts are far smaller.
func skipSmallBuffers(t *testing.T, codec dataplane.Codec) {
	t.Helper()
	want := 2 * groovy.FieldPayloadBytes(720, 240, 0, 3)
	if codec != dataplane.CodecRaw {
		return
	}
	if got := bufferCapacity(t, want); got < want {
		t.Skipf("UDP sockets hold only %d bytes here, and raw fields need %d (on Linux, raise net.core.rmem_max)", got, want)
	}
}

func testIntact(t *testing.T, pulse *pulse, ml groovy.Modeline, codec dataplane.Codec) {
	skipSmallBuffers(t, codec)
	timing := newTiming(pulse)
	src := &pictures{source: 1, noise: 600, moving: codec == dataplane.CodecRaw}
	s := newScreen(src)
	r := startReceiver(t, s, 0)
	rel := newRelay(t, r.wire, pulse)
	cfg := piPlane(ml, codec, src)
	cfg.DeltaLZ4Enabled = codec == dataplane.CodecLZ4
	stop := rel.cast(cfg)
	s.waitFields(t, 300)
	stop()

	s.expectIntact(t)
	fields, _, _ := rel.seen()
	shown := s.shown()
	var perField [2]int
	last := uint32(0)
	for _, f := range shown {
		if f.n <= last || int(f.n) > len(fields) {
			t.Fatalf("frame %d shown after frame %d, of %d sent", f.n, last, len(fields))
		}
		last = f.n
		if want := fields[f.n-1].field; f.field != want {
			t.Fatalf("frame %d was sent as field %d and shown as field %d", f.n, want, f.field)
		}
		perField[f.field]++
	}
	// Nothing is lost on purpose here. Allow for a PC that stalls.
	if len(shown) < int(last)*9/10 {
		timing.errorf("%d of %d fields shown", len(shown), last)
	}
	if ml.Interlaced() && min(perField[0], perField[1]) < len(shown)/3 {
		timing.errorf("fields shown per polarity: %v", perField)
	}
	deltas := 0
	for _, f := range fields {
		if f.delta {
			deltas++
		}
	}
	if cfg.DeltaLZ4Enabled && deltas < len(fields)/2 {
		t.Errorf("only %d of %d fields were deltas, so they were hardly tested", deltas, len(fields))
	}
	timing.done(t)
}

func testSound(t *testing.T, pulse *pulse) {
	ffmpegPathOrSkip(t)
	timing := newTiming(pulse)
	media := ensureSampleMP4(t, "5s.mp4", 5) // with a 440 Hz tone
	s := newScreen()
	// The pictures are ffmpeg's; only that they come is checked here.
	s.OnPresent(func(p render.Presentation) {
		if !p.Frame {
			s.mu.Lock()
			s.fields = append(s.fields, shownField{field: p.Field})
			s.mu.Unlock()
		}
	})
	r := startReceiver(t, s, 0)
	cfg := piPlane(groovy.NTSC480i60, dataplane.CodecLZ4, nil)
	cfg.AudioRate, cfg.AudioChans, cfg.OutputVolume = 48000, 2, 100
	cfg.SpawnSpec = ffmpeg.PipelineSpec{
		InputURL:        media,
		OutputWidth:     720,
		OutputHeight:    480,
		FieldOrder:      "tff",
		AspectMode:      "letterbox",
		AudioSampleRate: 48000,
		AudioChannels:   2,
		SourceProbe:     &ffmpeg.ProbeResult{Width: 1920, Height: 1080, FrameRate: 24, AudioRate: 48000},
	}
	stop := newRelay(t, r.wire, pulse).cast(cfg)
	const want = 2 * 48000 * 4 // two seconds
	piWait(t, "two seconds of sound", func() bool { return len(r.sound.played()) >= want })
	stop()
	if s.count() < 60 {
		timing.errorf("%d fields shown", s.count())
	}

	// Gaps on a busy PC spoil single blocks, but most must be the clean tone.
	const block = 4800 // 100 ms
	pcm := r.sound.played()
	clean, blocks := 0, 0
	for ; len(pcm) >= block*4; pcm = pcm[block*4:] {
		blocks++
		if left, right := tone(pcm[:block*4], 0), tone(pcm[:block*4], 2); left > 0.9 && right > 0.9 {
			clean++
		}
	}
	if clean < blocks*7/10 {
		timing.errorf("only %d of %d blocks of sound are the 440 Hz tone", clean, blocks)
	}
	timing.done(t)
}

// tone is the share of a 48 kHz stereo channel's energy that is at 440 Hz.
func tone(pcm []byte, channel int) float64 {
	var re, im, energy float64
	n := len(pcm) / 4
	for i := range n {
		v := float64(int16(binary.LittleEndian.Uint16(pcm[i*4+channel:])))
		angle := 2 * math.Pi * 440 * float64(i) / 48000
		re += v * math.Cos(angle)
		im += v * math.Sin(angle)
		energy += v * v
	}
	if energy == 0 {
		return 0
	}
	return 2 * (re*re + im*im) / (float64(n) * energy)
}

// testDrift runs a display whose clock is off by 0.1% and checks that the relay
// follows it. Left to itself, the relay would drift 0.6 refreshes away over the
// fields that are looked at, moving fields into the other half of the frame.
func testDrift(t *testing.T, pulse *pulse, logs *relayLog, ml groovy.Modeline, speed float64) {
	const (
		settle  = 120
		measure = 600
		window  = 60
	)
	timing := newTiming(pulse)
	src := &pictures{source: 1}
	s := newScreen(src)
	s.SetRefreshRate(ml.FieldRate() * speed)
	r := startReceiver(t, s, 0)
	rel := newRelay(t, r.wire, pulse)
	stop := rel.cast(piPlane(ml, dataplane.CodecLZ4, src))
	s.waitFields(t, settle+measure)
	stop()
	s.expectIntact(t)
	fields, acks, _ := rel.seen()
	shown := s.shown()[settle : settle+measure]

	// 1. What the relay corrects by: its aim (line 0 of the refresh before the
	// echoed frame) against where the ACK says the beam was, in refreshes.
	var errs []float64
	for _, a := range acks[min(settle, len(acks)):] {
		beam := float64(int32(a.FPGAFrame-(a.FrameEcho-1))) + float64(a.FPGAVCount)/float64(ml.VTotal)
		errs = append(errs, math.Abs(beam))
	}
	if len(errs) < measure/2 {
		timing.errorf("only %d ACKs", len(errs))
		timing.done(t)
		return
	}
	mid := median(errs)
	t.Logf("median error reported to the relay: %.3f refreshes", mid)
	if mid > 0.15 {
		timing.errorf("the relay's correction does not settle: it is off by %.2f refreshes", mid)
	}

	// 2. When fields really reach the display, which does not depend on what
	// the ACKs claim: always at the same point of a refresh.
	var phases []float64
	relations := make([]int, 0, measure/window)
	for w := 0; w < measure; w += window {
		var at []float64
		odd := 0
		for _, f := range shown[w : w+window] {
			at = append(at, f.at-float64(fields[f.n-1].frame))
			odd += int(uint64(f.field)^f.seq) & 1
		}
		phases = append(phases, median(at))
		relations = append(relations, b2i(odd > window/2))
	}
	// Whole refreshes do not count: after a stall the relay may carry on one
	// or two later, which changes nothing by itself. A free-running relay
	// covers 0.6 refreshes, so at most half of its windows are this close.
	together := 0
	for _, a := range phases {
		n := 0
		for _, b := range phases {
			if d := math.Abs(a - b); math.Abs(d-math.Round(d)) < 0.12 {
				n++
			}
		}
		together = max(together, n)
	}
	t.Logf("arrival phase per %d fields: %.2f", window, phases)
	if together < len(phases)*6/10 {
		timing.errorf("fields drift against the display: phases %.2f", phases)
	}

	// 3. The field relation. In 240p there is none.
	if !ml.Interlaced() {
		timing.done(t)
		return
	}
	same := 0
	for _, rel := range relations {
		same += rel
	}
	if same = max(same, len(relations)-same); same < len(relations)-1 {
		timing.errorf("the field relation changes: %v", relations)
	}
	timing.done(t)
	logs.expected.Add(1)
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func median(v []float64) float64 {
	v = slices.Clone(v)
	slices.Sort(v)
	return v[len(v)/2]
}

func testLoss(t *testing.T, pulse *pulse, logs *relayLog, ml groovy.Modeline) {
	// 40 fields apart: more than the 30 within which the relay reacts to one
	// loss only, and less than the 60 after which it sends full fields anyway,
	// so that those cannot pass for a reaction.
	const total = 300
	lost := map[int]func(datagram) bool{
		80:  func(d datagram) bool { return d.chunk == 0 },
		121: func(d datagram) bool { return d.chunk == 1 },
		160: func(d datagram) bool { return d.chunk == (d.chunks+1)/2 },
		201: func(d datagram) bool { return d.chunk == d.chunks },
		240: func(d datagram) bool { return true }, // all of it
	}
	timing := newTiming(pulse)
	src := &pictures{source: 1, noise: 600}
	s := newScreen(src)
	r := startReceiver(t, s, 0)
	dropped := make([]atomic.Int32, total)
	r.wire.drop = func(d datagram) bool {
		if rule := lost[d.field]; rule != nil && rule(d) {
			dropped[d.field].Add(1)
			return true
		}
		return false
	}
	rel := newRelay(t, r.wire, pulse)
	cfg := piPlane(ml, dataplane.CodecLZ4, src)
	cfg.DeltaLZ4Enabled = true
	stop := rel.cast(cfg)
	piWait(t, "the cast", func() bool {
		shown := s.shown()
		return len(shown) > 0 && shown[len(shown)-1].n >= total
	})
	stop()

	s.expectIntact(t)
	fields, _, _ := rel.seen()
	shown := map[uint32]bool{}
	for _, f := range s.shown() {
		shown[f.n] = true
	}
	for at := range lost {
		if dropped[at].Load() == 0 {
			t.Fatalf("nothing of field %d was dropped", at)
		}
		if shown[uint32(at)] {
			t.Errorf("field %d was shown although part of it was lost", at)
		}
		const soon = 12 // 0.2 s; 4 is what it takes on a PC that keeps up
		next := 1       // to the next field on the same lines
		if ml.Interlaced() {
			next = 2
		}
		back, full := 0, 0
		for n := at + next; n < at+60; n += next {
			if back == 0 && shown[uint32(n)] {
				back = n - at
			}
			if full == 0 && !fields[n-1].delta {
				full = n - at
			}
		}
		t.Logf("field %d: full field after %d, picture after %d", at, full, back)
		if back == 0 || back > soon || full == 0 || full > soon {
			timing.errorf("field %d: a full field came after %d and the picture after %d fields, want at most %d", at, full, back, soon)
		}
	}
	// Fields 121, 160 and 201 arrived in part.
	got := rel.figures(logs)
	t.Logf("summary: %v", got)
	if got["fields_damaged"] < 3 || got["acks_withheld"] < 3 {
		t.Errorf("the receiver's summary does not show the losses: %v", got)
	}
	// One request is enough for each, and the other two need none, because a
	// missing header leaves a gap in the echoes by itself.
	if got["acks_withheld"] > 3 {
		timing.errorf("%d ACKs withheld for 3 fields", got["acks_withheld"])
	}
	timing.done(t)
}

// stalling is a source that stops now and then, for longer than the relay has
// frames in store.
type stalling struct{ *pictures }

func (s stalling) ReadFrame(dst []byte) {
	if s.n%60 == 59 {
		time.Sleep(800 * time.Millisecond)
	}
	s.pictures.ReadFrame(dst)
}

// testStall checks that a source that stalls does not look like a bad network.
func testStall(t *testing.T, pulse *pulse, logs *relayLog, ml groovy.Modeline, codec dataplane.Codec) {
	skipSmallBuffers(t, codec)
	timing := newTiming(pulse)
	src := &pictures{source: 1}
	s := newScreen(src)
	r := startReceiver(t, s, 0)
	rel := newRelay(t, r.wire, pulse)
	cfg := piPlane(ml, codec, stalling{src})
	cfg.DeltaLZ4Enabled = codec == dataplane.CodecLZ4
	stop := rel.cast(cfg)
	s.waitFields(t, 200)
	stop()
	s.expectIntact(t)

	got := rel.figures(logs)
	t.Logf("summary: %v", got)
	stalled, other := "frame_numbers_skipped", "fields_repeated"
	if codec == dataplane.CodecRaw {
		stalled, other = other, stalled
	}
	if got[stalled] < 20 {
		t.Errorf("%s is %d, so the source did not stall", stalled, got[stalled])
	}
	for _, figure := range []string{"fields_damaged", "acks_withheld", other} {
		if n, ok := got[figure]; !ok || n != 0 {
			timing.errorf("%s is %d (present: %v) without any loss", figure, n, ok)
		}
	}
	timing.done(t)
}

func testSeekAndClose(t *testing.T, pulse *pulse) {
	first, second := &pictures{source: 1}, &pictures{source: 2}
	s := newScreen(first, second)
	r := startReceiver(t, s, 0)
	s.waitLogo(t)
	rel := newRelay(t, r.wire, pulse)

	stop := rel.cast(piPlane(groovy.NTSC240p60, dataplane.CodecLZ4, first))
	s.waitFields(t, 60)
	stop()
	stop = rel.cast(piPlane(groovy.NTSC240p60, dataplane.CodecLZ4, second))
	from := s.count()
	s.waitFields(t, from+60)
	if _, _, closes := rel.seen(); closes != 1 {
		t.Errorf("%d CLOSEs before the second cast, want 1", closes)
	}
	stop()
	s.waitLogo(t)

	s.expectIntact(t)
	history := s.history()
	if at := slices.Index(history, "source 1"); at < 1 || !slices.Equal(history[at:], []string{"source 1", "source 2", "logo"}) ||
		slices.ContainsFunc(history[:at], func(h string) bool { return h != "logo" && h != "black" }) {
		t.Errorf("showed %q", history)
	}
	var modes []string
	for _, p := range s.Modes() {
		modes = append(modes, p.Name)
	}
	if !slices.Equal(modes, []string{"480i", "240p", "480i"}) {
		t.Errorf("modes %q", modes)
	}
}

func testSilence(t *testing.T, pulse *pulse) {
	src := &pictures{source: 1}
	s := newScreen(src)
	// Above the relay's 2.5 s between keepalives, as the real one is.
	r := startReceiver(t, s, 3*time.Second)
	rel := newRelay(t, r.wire, pulse)
	rel.cast(piPlane(groovy.NTSC480i60, dataplane.CodecLZ4, src))
	s.waitFields(t, 60)
	r.wire.hole.Store(true)
	s.waitLogo(t)
	s.expectIntact(t)
	if _, _, closes := rel.seen(); closes != 0 {
		t.Error("the relay closed the session; this was to test silence")
	}
}

func testTakeover(t *testing.T, pulse *pulse) {
	first, second := &pictures{source: 1}, &pictures{source: 2}
	s := newScreen(first, second)
	r := startReceiver(t, s, 0)
	s.waitLogo(t)
	newRelay(t, r.wire, pulse).cast(piPlane(groovy.NTSC480i60, dataplane.CodecLZ4, first))
	s.waitFields(t, 60)
	stop := newRelay(t, r.wire, pulse).cast(piPlane(groovy.NTSC480i60, dataplane.CodecLZ4, second))
	piWait(t, "the second sender", func() bool {
		shown := s.shown()
		return len(shown) > 60 && shown[len(shown)-1].src == 2 && shown[len(shown)-60].src == 2
	})
	// The first one is still sending, to no effect, also once the second ends.
	stop()
	s.waitLogo(t)
	s.expectIntact(t)
	if want := []string{"logo", "black", "source 1", "source 2", "logo"}; !slices.Equal(s.history(), want) {
		t.Errorf("showed %q, want %q", s.history(), want)
	}
}
