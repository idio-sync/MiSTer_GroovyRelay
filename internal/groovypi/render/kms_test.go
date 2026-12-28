package render

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// simDisplay stands in for the kernel and the Pi's display hardware, on virtual
// time. A refresh happens when the display goroutine waits and the test has
// allowed time to pass that far, so runs are quick and repeatable.
type simDisplay struct {
	t    *testing.T
	mu   sync.Mutex
	cond *sync.Cond

	clock time.Duration // virtual now
	limit time.Duration // time may pass up to here
	idle  bool          // the display goroutine is waiting for time to pass
	woken bool
	rng   *rand.Rand

	mode     *drmModeInfo
	beam     beam
	n        int64 // refreshes since the mode set
	vblanks  uint64
	last     displayEvent   // count and stamp of the newest refresh
	oddShift bool           // 6.12: which fields' timestamps get the half-line shift
	queued   []displayEvent // refresh events wanted, by count
	ready    []displayEvent
	fbs      map[uint32]*scanout
	nextID   uint32
	front    uint32
	pending  uint32 // flip waiting for the next refresh
	flipTok  uint64
	scanning []byte // copy of front taken when it went on screen

	kernel618        bool // count and stamp as rpi-6.18.y does, not the pinned 6.12
	oddFirst         bool // start with the odd field, which vc4 does not do for DPI
	refuseInterlaced bool
	refuseRGB888     bool
	deadOutput       bool          // modes set but nothing refreshes
	dropRefresh      int           // refresh events to lose
	dropFlip         int           // flip events to lose
	lateFlip         int           // refreshes to hold back the next flip's completion
	stall            time.Duration // the next events are read this much late
	reads            int           // waits that returned refresh events
	failWait         error
	modeSets         int
	restored, closed bool
	leakedAtClose    int
}

func newSim(t *testing.T) *simDisplay {
	s := &simDisplay{t: t, clock: 3 * time.Hour, vblanks: 777, fbs: map[uint32]*scanout{}, rng: rand.New(rand.NewPCG(9, 9))}
	s.limit = s.clock
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *simDisplay) createBuffer(w, h int, format uint32) (*scanout, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if format == drmFormatRGB888 && s.refuseRGB888 {
		return nil, fmt.Errorf("add framebuffer: %w", syscall.EINVAL)
	}
	bpp := 3
	if format == drmFormatXRGB8888 {
		bpp = 4
	}
	s.nextID++
	b := &scanout{fb: s.nextID, bpp: bpp, pitch: w*bpp + 16}
	b.mem = bytes.Repeat([]byte{0xcc}, b.pitch*h)
	s.fbs[b.fb] = b
	return b, nil
}

func (s *simDisplay) destroyBuffer(b *scanout) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fbs[b.fb] == nil {
		s.t.Error("destroyed a buffer twice")
	}
	if b.fb == s.front || b.fb == s.pending {
		s.t.Error("destroyed a buffer that is in use")
	}
	delete(s.fbs, b.fb)
	return nil
}

func (s *simDisplay) setMode(m drmModeInfo, fb uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.Flags&drmModeFlagInterlace != 0 && s.refuseInterlaced {
		return syscall.EINVAL
	}
	// Like drm_crtc_vblank_off: wanted events go out early, and the count skips.
	s.ready = append(s.ready, s.queued...)
	if s.pending != 0 {
		s.ready = append(s.ready, displayEvent{kind: eventFlip, token: s.flipTok})
	}
	s.queued, s.pending = nil, 0
	s.vblanks += 1 + uint64(s.rng.IntN(2))

	p := Preset240p
	if m.Flags&drmModeFlagInterlace != 0 {
		p = Preset480i
	}
	s.mode = &m
	s.modeSets++
	s.clock += 60 * time.Millisecond
	s.limit = max(s.limit, s.clock)
	first := uint8(0) // as the driver programs it
	if s.oddFirst {
		first = 1
	}
	s.beam = newBeam(p, first, 1.003)
	s.beam.start = s.clock
	s.oddShift = s.rng.IntN(2) == 1
	s.n = 0
	s.show(fb)
	if s.deadOutput {
		return nil
	}
	// Setting a mode returns when the first field is over.
	s.clock = s.beam.at(1)
	s.refresh()
	s.clock += 50 * time.Microsecond
	s.limit = max(s.limit, s.clock)
	return nil
}

func (s *simDisplay) show(fb uint32) {
	if old := s.fbs[s.front]; old != nil && s.scanning != nil && !bytes.Equal(old.mem, s.scanning) {
		s.t.Error("drew into the buffer on screen")
	}
	s.front = fb
	s.scanning = bytes.Clone(s.fbs[fb].mem)
}

func (s *simDisplay) flip(fb uint32, token uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != 0 {
		return syscall.EBUSY
	}
	s.pending, s.flipTok = fb, token
	return nil
}

func (s *simDisplay) count() (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.vblanks, nil
}

func (s *simDisplay) queueRefresh(count, token uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	count = max(count, s.vblanks+1)
	s.queued = append(s.queued, displayEvent{kind: eventRefresh, token: token, count: count})
	return nil
}

// refresh is VFP_START: the next refresh begins and a waiting flip takes effect.
func (s *simDisplay) refresh() {
	s.n++
	s.vblanks++
	if s.beam.preset.interlaced() && !s.kernel618 {
		s.vblanks++ // 6.12 thinks a field is half as long as it is
	}
	s.last = displayEvent{kind: eventRefresh, count: s.vblanks, stamp: s.stamp()}
	s.queued = slices.DeleteFunc(s.queued, func(e displayEvent) bool {
		if e.count > s.vblanks {
			return false
		}
		if s.dropRefresh > 0 {
			s.dropRefresh--
			return true
		}
		e.count, e.stamp = s.last.count, s.last.stamp
		s.ready = append(s.ready, e)
		return true
	})
	if s.pending == 0 {
		return
	}
	if s.lateFlip > 0 {
		s.lateFlip--
		return
	}
	s.show(s.pending)
	s.pending = 0
	if s.dropFlip > 0 {
		s.dropFlip--
		return
	}
	s.ready = append(s.ready, displayEvent{kind: eventFlip, token: s.flipTok})
}

// stamp is the kernel's timestamp for the refresh that has just started.
func (s *simDisplay) stamp() time.Duration {
	if s.kernel618 {
		return s.beam.stamp618(s.n)
	}
	return s.beam.stamp612(s.n, s.oddShift, s.rng)
}

func (s *simDisplay) wait(evs []displayEvent, timeout time.Duration) ([]displayEvent, time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	deadline := s.clock + timeout
	for {
		if s.failWait != nil {
			return evs, 0, s.failWait
		}
		if len(s.ready) > 0 || s.woken || s.clock >= deadline {
			if len(s.ready) > 0 && s.stall > 0 {
				end := s.clock + s.stall
				s.stall = 0
				for at := s.beam.at(s.n + 1); at <= end; at = s.beam.at(s.n + 1) {
					s.clock = at
					s.refresh()
				}
				s.clock = end
				s.limit = max(s.limit, end)
			}
			if slices.ContainsFunc(s.ready, func(e displayEvent) bool { return e.kind == eventRefresh }) {
				s.reads++
			}
			evs = append(evs, s.ready...)
			s.ready, s.woken = nil, false
			return evs, s.clock + time.Duration(20+s.rng.IntN(40))*time.Microsecond, nil
		}
		next, isRefresh := deadline, false
		if s.mode != nil && !s.deadOutput {
			if at := s.beam.at(s.n + 1); at <= next {
				next, isRefresh = at, true
			}
		}
		if next <= s.limit {
			s.clock = next
			if isRefresh {
				s.refresh()
			}
			continue
		}
		s.clock = s.limit
		s.idle = true
		s.cond.Broadcast()
		s.cond.Wait()
		s.idle = false
	}
}

func (s *simDisplay) wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		s.t.Error("woken after close")
	}
	s.woken = true
	s.cond.Broadcast()
}

func (s *simDisplay) now() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clock
}

func (s *simDisplay) restore() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restored = true
	s.front, s.pending, s.scanning = 0, 0, nil
	return nil
}

func (s *simDisplay) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.leakedAtClose = len(s.fbs)
	return nil
}

// run lets d of virtual time pass and waits until everything due has happened.
func (s *simDisplay) run(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.limit = s.clock + d
	s.cond.Broadcast()
	for !s.idle || s.woken || s.clock < s.limit {
		s.cond.Wait()
	}
}

// refreshes lets n refreshes start, and stops 2 ms into the last.
func (s *simDisplay) refreshes(n int64) {
	s.mu.Lock()
	d := s.beam.at(s.n+n) + 2*time.Millisecond - s.clock
	s.mu.Unlock()
	s.run(d)
}

// sinceMode is what Raster.Seq should be: the first refresh the display reports
// after a mode set is number 0, and that is the second one.
func (s *simDisplay) sinceMode() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return uint64(s.n - 2)
}

// field is the one the beam is on.
func (s *simDisplay) field() uint8 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beam.field(s.n)
}

// freely runs f, which blocks on the display, with time passing as needed.
func (s *simDisplay) freely(f func()) {
	s.mu.Lock()
	s.limit = 1 << 62
	s.cond.Broadcast()
	s.mu.Unlock()
	f()
	s.mu.Lock()
	s.limit = s.clock
	s.mu.Unlock()
}

// lineOnScreen is a line of the picture now being scanned.
func (s *simDisplay) lineOnScreen(y int) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.fbs[s.front]
	out := make([]byte, 0, rowBytes)
	for x := 0; x < Width; x++ {
		out = append(out, s.scanning[y*b.pitch+x*b.bpp:][:3]...)
	}
	return out
}

func (s *simDisplay) onScreen(preset Preset, picture []byte) bool {
	for y := 0; y < preset.Height(); y++ {
		if !bytes.Equal(s.lineOnScreen(y), line(picture, y)) {
			return false
		}
	}
	return true
}

func startSim(t *testing.T, prepare func(*simDisplay)) (*simDisplay, *kms, *bytes.Buffer) {
	t.Helper()
	s := newSim(t)
	if prepare != nil {
		prepare(s)
	}
	var log bytes.Buffer
	k := newKMS(s, slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { k.Close() })
	return s, k, &log
}

// bothKernels runs a test against displays that behave like each kernel. In
// 480i the pinned 6.12 counts two vblanks per field, rpi-6.18.y one.
func bothKernels(t *testing.T, f func(*testing.T, func(*simDisplay))) {
	t.Run("6.12", func(t *testing.T) { f(t, func(*simDisplay) {}) })
	t.Run("6.18", func(t *testing.T) { f(t, func(s *simDisplay) { s.kernel618 = true }) })
}

func mustSetMode(t *testing.T, s *simDisplay, k *kms, p Preset) {
	t.Helper()
	var err error
	s.freely(func() { err = k.SetMode(p) })
	if err != nil {
		t.Fatalf("SetMode(%s): %v", p.Name, err)
	}
}

func TestKMSShowsFieldsAtTheNextRefresh(t *testing.T) {
	bothKernels(t, testKMSShowsFieldsAtTheNextRefresh)
}

func testKMSShowsFieldsAtTheNextRefresh(t *testing.T, kernel func(*simDisplay)) {
	s, k, _ := startSim(t, kernel)
	mustSetMode(t, s, k, Preset480i)
	s.refreshes(3)
	if !s.onScreen(Preset480i, make([]byte, rowBytes*480)) {
		t.Fatal("a new mode must start black")
	}
	want := make([]byte, rowBytes*480)
	for i := 0; i < 20; i++ {
		field := uint8(i & 1)
		pix := numbered(Width, 240, byte(i*7+1))
		if err := k.PresentField(field, pix); err != nil {
			t.Fatal(err)
		}
		for y := 0; y < 240; y++ {
			copy(line(want, 2*y+int(field)), line(pix, y))
		}
		s.refreshes(1)
		if !s.onScreen(Preset480i, want) {
			t.Fatalf("field %d is not on screen one refresh later", i)
		}
	}
}

func TestKMSKeepsTwoFieldsInOneRefresh(t *testing.T) {
	bothKernels(t, testKMSKeepsTwoFieldsInOneRefresh)
}

func testKMSKeepsTwoFieldsInOneRefresh(t *testing.T, kernel func(*simDisplay)) {
	s, k, _ := startSim(t, kernel)
	mustSetMode(t, s, k, Preset480i)
	s.refreshes(3)
	a, b := numbered(Width, 240, 1), numbered(Width, 240, 2)
	for field, pix := range [][]byte{a, b} {
		if err := k.PresentField(uint8(field), pix); err != nil {
			t.Fatal(err)
		}
		s.run(time.Millisecond) // time for the first to be handed to the display
	}
	s.refreshes(2)
	if !bytes.Equal(s.lineOnScreen(0), line(a, 0)) || !bytes.Equal(s.lineOnScreen(1), line(b, 0)) {
		t.Fatal("a field was lost")
	}
}

func TestKMSRasterRunsWhileIdle(t *testing.T) { bothKernels(t, testKMSRasterRunsWhileIdle) }

func TestKMSRightFieldFromTheStart(t *testing.T) {
	bothKernels(t, func(t *testing.T, kernel func(*simDisplay)) {
		s, k, _ := startSim(t, kernel)
		mustSetMode(t, s, k, Preset480i)
		checkFields(t, s, k)
	})
}

func TestKMSCorrectsAWrongFieldGuess(t *testing.T) {
	bothKernels(t, func(t *testing.T, kernel func(*simDisplay)) {
		s, k, _ := startSim(t, func(s *simDisplay) { kernel(s); s.oddFirst = true })
		mustSetMode(t, s, k, Preset480i)
		s.refreshes(150)
		checkFields(t, s, k)
	})
}

func checkFields(t *testing.T, s *simDisplay, k *kms) {
	t.Helper()
	for i := 0; i < 300; i++ {
		s.refreshes(1)
		if got, want := k.Raster().Field, s.field(); got != want {
			t.Fatalf("refresh %d: field %d, the beam is on %d", i, got, want)
		}
	}
}

func testKMSRasterRunsWhileIdle(t *testing.T, kernel func(*simDisplay)) {
	s, k, log := startSim(t, kernel)
	if k.Ready() || k.Raster() != (Raster{}) {
		t.Fatal("no mode yet")
	}
	mustSetMode(t, s, k, Preset480i)
	if !k.Ready() {
		t.Fatal("not ready after SetMode")
	}
	s.refreshes(1)
	start := k.Raster()
	if start.Seq != s.sinceMode() || start.Lines != 262 {
		t.Fatalf("Seq must restart with the mode: %+v, want %d", start, s.sinceMode())
	}
	s.refreshes(600)
	r := k.Raster()
	if r.Seq != start.Seq+600 {
		t.Fatalf("Seq %d, want %d", r.Seq, start.Seq+600)
	}
	if r.Line < 28 || r.Line > 36 { // 2 ms into the refresh
		t.Fatalf("line %d", r.Line)
	}
	for i := 0; i < 5; i++ {
		if got, want := k.Raster().Field, s.field(); got != want {
			t.Fatalf("field %d, the beam is on %d", got, want)
		}
		s.refreshes(1)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, want := range []string{"display refresh measured", "raster field identified"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
	if strings.Contains(log.String(), "WARN") {
		t.Errorf("unexpected warnings:\n%s", log)
	}
}

func TestKMSSwitchingModesLeaksNothing(t *testing.T) {
	bothKernels(t, testKMSSwitchingModesLeaksNothing)
}

func testKMSSwitchingModesLeaksNothing(t *testing.T, kernel func(*simDisplay)) {
	s, k, _ := startSim(t, kernel)
	for i := 0; i < 20; i++ {
		p := []Preset{Preset480i, Preset240p}[i%2]
		mustSetMode(t, s, k, p)
		s.mu.Lock()
		buffers := len(s.fbs)
		s.mu.Unlock()
		if buffers != 2 {
			t.Fatalf("switch %d: %d buffers", i, buffers)
		}
		s.refreshes(1)
		if r := k.Raster(); r.Seq != s.sinceMode() || r.Lines != p.lines() {
			t.Fatalf("switch %d: %+v, want Seq %d", i, r, s.sinceMode())
		}
		pix := numbered(Width, p.Height(), byte(i+1))
		if err := k.PresentFrame(pix); err != nil {
			t.Fatal(err)
		}
		if i%3 != 0 { // sometimes switch with a flip still waiting
			s.refreshes(1)
			if !s.onScreen(p, pix) {
				t.Fatalf("switch %d: the picture is wrong", i)
			}
		}
	}
	if err := k.Close(); err != nil {
		t.Fatal(err)
	}
	if !s.restored || !s.closed || s.leakedAtClose != 0 {
		t.Fatalf("restored %v closed %v leaked %d", s.restored, s.closed, s.leakedAtClose)
	}
	if err := k.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if !errors.Is(k.PresentField(0, nil), ErrClosed) || !errors.Is(k.SetMode(Preset480i), ErrClosed) || k.Ready() {
		t.Fatal("still usable after Close")
	}
}

func TestKMSSameModeAgainKeepsTheOutputRunning(t *testing.T) {
	bothKernels(t, testKMSSameModeAgainKeepsTheOutputRunning)
}

func testKMSSameModeAgainKeepsTheOutputRunning(t *testing.T, kernel func(*simDisplay)) {
	s, k, _ := startSim(t, kernel)
	mustSetMode(t, s, k, Preset480i)
	s.refreshes(300)
	if err := k.PresentFrame(numbered(Width, 480, 1)); err != nil {
		t.Fatal(err)
	}
	s.refreshes(1)
	field := k.Raster().Field
	if err := k.SetMode(Preset480i); err != nil { // needs no time to pass
		t.Fatal(err)
	}
	if s.modeSets != 1 {
		t.Fatal("the CRT would have lost sync for nothing")
	}
	s.refreshes(2)
	if r := k.Raster(); r.Seq != 2 || r.Field != field {
		t.Fatalf("Seq must restart and Field carry on: %+v, field was %d", r, field)
	}
	if !s.onScreen(Preset480i, make([]byte, rowBytes*480)) {
		t.Fatal("not cleared to black")
	}
}

func TestKMSStockKernel(t *testing.T) {
	s, k, _ := startSim(t, func(s *simDisplay) { s.refuseInterlaced = true })
	var err error
	s.freely(func() { err = k.SetMode(Preset480i) })
	if !errors.Is(err, ErrNeedsPatchedKernel) || !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("got %v", err)
	}
	mustSetMode(t, s, k, Preset240p)
	s.refreshes(1)
	s.freely(func() { err = k.SetMode(Preset480i) })
	if !errors.Is(err, ErrNeedsPatchedKernel) {
		t.Fatalf("got %v", err)
	}
	if !k.Ready() || k.Raster().Lines != 263 {
		t.Fatal("240p must stay active")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.fbs) != 2 {
		t.Fatalf("%d buffers after refused modes", len(s.fbs))
	}
}

func TestKMSFallsBackToXRGB(t *testing.T) {
	s, k, _ := startSim(t, func(s *simDisplay) { s.refuseRGB888 = true })
	mustSetMode(t, s, k, Preset240p)
	pix := numbered(Width, 240, 3)
	if err := k.PresentField(0, pix); err != nil {
		t.Fatal(err)
	}
	s.refreshes(2)
	if !s.onScreen(Preset240p, pix) {
		t.Fatal("wrong picture through XRGB8888")
	}
}

func TestKMSSurvivesLostEvents(t *testing.T) { bothKernels(t, testKMSSurvivesLostEvents) }

func testKMSSurvivesLostEvents(t *testing.T, kernel func(*simDisplay)) {
	s, k, _ := startSim(t, kernel)
	mustSetMode(t, s, k, Preset480i)
	s.refreshes(200)
	before := k.Raster().Seq
	s.mu.Lock()
	s.dropRefresh = 2 // everything that is queued, so nothing more would come
	s.mu.Unlock()
	s.refreshes(60)
	if r := k.Raster(); r.Seq != before+60 || !k.Ready() {
		t.Fatalf("after losing refresh events: %+v, want Seq %d", r, before+60)
	}
	s.mu.Lock()
	s.dropFlip = 1
	s.mu.Unlock()
	for i := byte(1); i <= 2; i++ {
		pix := numbered(Width, 480, i)
		if err := k.PresentFrame(pix); err != nil {
			t.Fatal(err)
		}
		s.refreshes(60)
		if !s.onScreen(Preset480i, pix) {
			t.Fatalf("picture %d never appeared after a lost flip event", i)
		}
	}
}

func TestKMSWaitRefresh(t *testing.T) { bothKernels(t, testKMSWaitRefresh) }

func testKMSWaitRefresh(t *testing.T, kernel func(*simDisplay)) {
	s, k, _ := startSim(t, kernel)
	if err := k.WaitRefresh(context.Background()); !errors.Is(err, ErrNoMode) {
		t.Fatal(err)
	}
	mustSetMode(t, s, k, Preset480i)
	s.refreshes(2)
	for i := 0; i < 5; i++ {
		seq := k.Raster().Seq
		done := make(chan error, 1)
		go func() { done <- k.WaitRefresh(context.Background()) }()
		select {
		case err := <-done:
			t.Fatalf("returned without a refresh: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
		s.refreshes(1)
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a refresh went by and WaitRefresh did not return")
		}
		if got := k.Raster().Seq; got != seq+1 {
			t.Fatalf("Seq %d after waiting from %d", got, seq)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := k.WaitRefresh(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestKMSRecoversFromAStall(t *testing.T) { bothKernels(t, testKMSRecoversFromAStall) }

func testKMSRecoversFromAStall(t *testing.T, kernel func(*simDisplay)) {
	s, k, _ := startSim(t, kernel)
	mustSetMode(t, s, k, Preset480i)
	s.refreshes(300)
	for _, stall := range []time.Duration{9 * time.Millisecond, 40 * time.Millisecond, 10 * time.Second, 5 * time.Minute} {
		s.mu.Lock()
		s.stall = stall
		s.mu.Unlock()
		s.refreshes(1)
		s.refreshes(3)
		s.mu.Lock()
		reads, n := s.reads, s.n
		s.mu.Unlock()
		for i := 0; i < 150; i++ {
			s.refreshes(1)
			field := s.field()
			if r := k.Raster(); r.Seq != s.sinceMode() || r.Field != field || r.Line < 27 || r.Line > 36 {
				t.Fatalf("%v stall, %d refreshes on: %+v, want Seq %d field %d", stall, i, r, s.sinceMode(), field)
			}
		}
		s.mu.Lock()
		if got, want := int64(s.reads-reads), s.n-n; got != want {
			t.Errorf("%v stall: the loop ran %d times for %d refreshes", stall, got, want)
		}
		s.mu.Unlock()
	}
}

// A flip that takes longer than the timeout must not be mistaken for a later
// one, nor its buffer drawn into meanwhile. simDisplay.show checks the drawing.
func TestKMSLateFlip(t *testing.T) {
	s, k, _ := startSim(t, nil)
	mustSetMode(t, s, k, Preset480i)
	s.refreshes(5)
	s.mu.Lock()
	s.lateFlip = 45 // about 750 ms
	s.mu.Unlock()
	var pix []byte
	for i := byte(1); i <= 60; i++ {
		pix = numbered(Width, 480, i)
		if err := k.PresentFrame(pix); err != nil {
			t.Fatal(err)
		}
		s.refreshes(1)
	}
	s.refreshes(1)
	if !s.onScreen(Preset480i, pix) {
		t.Fatal("the newest picture is not on screen")
	}
}

// An event lost and a completion that turns up late, for a flip already given up.
func TestKMSIgnoresStaleFlipEvents(t *testing.T) {
	s, k, _ := startSim(t, nil)
	mustSetMode(t, s, k, Preset480i)
	s.refreshes(5)
	s.mu.Lock()
	s.dropFlip = 1
	s.mu.Unlock()
	if err := k.PresentFrame(numbered(Width, 480, 1)); err != nil {
		t.Fatal(err)
	}
	s.refreshes(1)
	s.mu.Lock()
	stale := displayEvent{kind: eventFlip, token: s.flipTok}
	s.mu.Unlock()
	s.refreshes(40) // past the timeout
	for i := byte(2); i < 12; i++ {
		pix := numbered(Width, 480, i)
		if err := k.PresentFrame(pix); err != nil {
			t.Fatal(err)
		}
		s.run(time.Millisecond) // the flip for it is now waiting
		s.mu.Lock()
		s.ready = append(s.ready, stale)
		s.mu.Unlock()
		s.run(time.Millisecond)
		if err := k.PresentFrame(numbered(Width, 480, i^0x80)); err != nil {
			t.Fatal(err)
		}
		s.refreshes(1)
		if !s.onScreen(Preset480i, pix) {
			t.Fatalf("picture %d was drawn over while it was waiting", i)
		}
		s.refreshes(1)
	}
}

func TestKMSDeadDisplay(t *testing.T) {
	s, k, _ := startSim(t, func(s *simDisplay) { s.deadOutput = true })
	var err error
	s.freely(func() { err = k.SetMode(Preset480i) })
	if err == nil || k.Ready() {
		t.Fatalf("no refreshes, but SetMode gave %v and Ready %v", err, k.Ready())
	}
	s.mu.Lock()
	s.deadOutput = false
	s.mu.Unlock()
	mustSetMode(t, s, k, Preset480i)

	s.mu.Lock()
	s.failWait = io.ErrUnexpectedEOF
	s.cond.Broadcast()
	s.mu.Unlock()
	<-k.done
	if err := k.SetMode(Preset240p); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v", err)
	}
	if k.Ready() || !s.closed || s.leakedAtClose != 0 {
		t.Fatal("a failed display must be released")
	}
}

func TestKMSConcurrentUse(t *testing.T) {
	s, k, _ := startSim(t, nil)
	s.freely(func() {
		if err := k.SetMode(Preset480i); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		stop := make(chan struct{})
		loop := func(f func(i int)) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
						f(i)
					}
				}
			}()
		}
		field := numbered(Width, 240, 1)
		loop(func(i int) { _ = k.PresentField(uint8(i&1), field) })
		loop(func(int) { _ = k.Raster(); _ = k.Ready() })
		loop(func(int) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
			defer cancel()
			_ = k.WaitRefresh(ctx)
		})
		for i := 0; i < 10; i++ {
			if err := k.SetMode([]Preset{Preset240p, Preset480i}[i%2]); err != nil {
				t.Error(err)
			}
		}
		if err := k.Close(); err != nil {
			t.Error(err)
		}
		close(stop)
		wg.Wait()
	})
	if s.leakedAtClose != 0 {
		t.Fatalf("leaked %d buffers", s.leakedAtClose)
	}
}
