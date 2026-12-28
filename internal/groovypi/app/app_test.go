package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/audio"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/render"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovyrecv"
	"github.com/pierrec/lz4/v4"
)

const (
	fieldBytes = rowBytes * 240
	patience   = 5 * time.Second // only a broken test waits this long
)

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(patience); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// fakeSound is a sound device that takes everything at once.
type fakeSound struct {
	mu     sync.Mutex
	opened []int // rates
	pcm    []byte
	closed int
	hang   chan struct{} // if set, Close waits for it
}

func (s *fakeSound) open(_ string, rate, _ int) (audio.Output, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opened = append(s.opened, rate)
	return s, nil
}
func (s *fakeSound) Write(pcm []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pcm = append(s.pcm, pcm...)
	return len(pcm) / 4, nil
}
func (s *fakeSound) Delay() (int, error) { return 480, nil }
func (s *fakeSound) Close() error {
	if s.hang != nil {
		<-s.hang
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed++
	return nil
}

// rig is an App with only its display goroutine running. The test calls the
// Handler methods itself, in place of the receive goroutine.
type rig struct {
	*App
	t    *testing.T
	fake *render.Fake
	done chan error

	mu    sync.Mutex
	shown []string // what was presented, in short; repeats are left out
}

func newRig(t *testing.T, cfg Config, prepare func(*render.Fake)) *rig {
	t.Helper()
	r := &rig{t: t, fake: render.NewFake(time.Now), done: make(chan error, 1)}
	r.fake.OnPresent(r.presented)
	if prepare != nil {
		prepare(r.fake)
	}
	r.App = New(cfg, r.fake, (&fakeSound{}).open, Options{})
	r.App.logoDelay = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	go func() { r.done <- r.disp.run(ctx); close(r.done) }()
	t.Cleanup(func() {
		cancel()
		<-r.done
		_ = r.player.Close()
	})
	return r
}

func black(pic []byte) bool { return len(bytes.Trim(pic, "\x00")) == 0 }

func (r *rig) presented(p render.Presentation) {
	what := "field"
	switch {
	case p.Frame && black(p.BGR):
		what = "black"
	case p.Frame:
		what = "drawing" // logo or message
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if n := len(r.shown); n == 0 || r.shown[n-1] != what {
		r.shown = append(r.shown, what)
	}
}

func (r *rig) history() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.shown, " ")
}

func (r *rig) modes() string {
	var names []string
	for _, p := range r.fake.Modes() {
		names = append(names, p.Name)
	}
	return strings.Join(names, " ")
}

// logoUp waits until the logo is on screen and moving.
func (r *rig) logoUp() {
	r.t.Helper()
	eventually(r.t, "the logo", func() bool {
		sc := r.scene()
		if sc == nil || sc.kind != sceneLogo {
			return false
		}
		recent, _ := r.fake.Presented()
		n := len(recent)
		return n >= 2 && recent[n-1].Frame && recent[n-2].Frame && !black(recent[n-1].BGR) &&
			!bytes.Equal(recent[n-1].BGR, recent[n-2].BGR)
	})
}

// scene is what is on screen, or nil while that is about to change.
func (r *rig) scene() *scene {
	r.disp.mu.Lock()
	defer r.disp.mu.Unlock()
	if r.disp.want != r.disp.shown {
		return nil
	}
	return r.disp.want
}

func (r *rig) videoUp() {
	r.t.Helper()
	eventually(r.t, "the video scene", func() bool { return r.disp.video() != nil })
}

func (r *rig) start() {
	r.SessionStart(groovyrecv.Session{SampleRate: 48000, Channels: 2, RGBMode: groovy.RGBMode888})
}

func (r *rig) cast(ml groovy.Modeline) {
	r.t.Helper()
	r.start()
	r.Mode(ml)
	r.videoUp()
}

// solid is a field of one brightness.
func solid(v byte, size int) []byte { return bytes.Repeat([]byte{v}, size) }

// lineValues returns the first byte of each line of the picture.
func (r *rig) lineValues() []byte {
	pic := r.fake.Picture()
	v := make([]byte, 0, len(pic)/rowBytes)
	for ; len(pic) > 0; pic = pic[rowBytes:] {
		v = append(v, pic[0])
	}
	return v
}

func (r *rig) expectPicture(line func(y int) byte) {
	r.t.Helper()
	for y, got := range r.lineValues() {
		if got != line(y) {
			r.t.Fatalf("line %d is %d, want %d", y, got, line(y))
		}
	}
}

func TestLogoThenBlackThenVideo(t *testing.T) {
	r := newRig(t, DefaultConfig(), nil)
	r.logoUp()
	if r.modes() != "480i" {
		t.Fatalf("modes %q", r.modes())
	}
	r.start()
	eventually(t, "black", func() bool { return r.history() == "drawing black" })
	r.Mode(groovy.NTSC480i60)
	r.videoUp()
	r.Field(groovyrecv.Field{Frame: 1, Field: 0, BGR: solid(10, fieldBytes)})
	r.Field(groovyrecv.Field{Frame: 2, Field: 1, BGR: solid(11, fieldBytes)})
	r.expectPicture(func(y int) byte { return byte(10 + y&1) })

	r.SessionEnd(groovyrecv.EndClosed)
	r.logoUp()
	if got := r.history(); got != "drawing black field drawing" {
		t.Errorf("showed %q", got)
	}
	if r.modes() != "480i" {
		t.Errorf("a 480i cast from the 480i logo set the mode again: %q", r.modes())
	}
}

func TestEndReturnsToLogo(t *testing.T) {
	for reason, wantDelay := range map[string]bool{
		groovyrecv.EndClosed:   true,
		groovyrecv.EndTimeout:  false,
		groovyrecv.EndShutdown: false,
	} {
		t.Run(reason, func(t *testing.T) {
			r := newRig(t, DefaultConfig(), nil)
			r.logoUp()
			r.cast(groovy.NTSC240p60)
			end := time.Now()
			r.SessionEnd(reason)
			r.logoUp()
			if took := time.Since(end); wantDelay && took < r.App.logoDelay {
				t.Errorf("logo after %v", took)
			}
			if r.modes() != "480i 240p 480i" {
				t.Errorf("modes %q", r.modes())
			}
		})
	}
}

// A relay that seeks closes and starts again; a restart or takeover ends one
// session and starts the next at once.
func TestQuickRestartKeepsPicture(t *testing.T) {
	for _, ml := range []groovy.Modeline{groovy.NTSC480i60, groovy.NTSC240p60} {
		for _, reason := range []string{groovyrecv.EndClosed, groovyrecv.EndRestart, groovyrecv.EndReplaced} {
			t.Run(fmt.Sprint(ml.VActive, " ", reason), func(t *testing.T) {
				r := newRig(t, DefaultConfig(), nil)
				r.App.logoDelay = 200 * time.Millisecond
				r.cast(ml)
				r.Field(groovyrecv.Field{Frame: 100, Field: 1, BGR: solid(50, fieldBytes)})
				before, modes, shown := r.fake.Picture(), r.modes(), r.history()
				seq := r.fake.Raster().Seq

				r.SessionEnd(reason)
				r.start()
				// Longer than the delay, as if the new source were slow to start.
				time.Sleep(r.App.logoDelay + 30*time.Millisecond)
				if !bytes.Equal(r.fake.Picture(), before) {
					t.Fatal("the last picture did not stay")
				}
				r.Mode(ml)
				if r.disp.video() == nil || !r.Status().VideoReady {
					t.Fatal("not ready for fields at once")
				}
				r.Field(groovyrecv.Field{Frame: 1, Field: 0, BGR: solid(60, fieldBytes)})
				if r.modes() != modes || r.history() != shown {
					t.Errorf("modes %q then %q, showed %q then %q", modes, r.modes(), shown, r.history())
				}
				if r.fake.Raster().Seq < seq {
					t.Error("the refresh count restarted")
				}
			})
		}
	}
}

// Nothing of ours may be drawn over a field, however slow the display is.
func TestLogoNeverFollowsAField(t *testing.T) {
	var gate sync.Mutex // held by the test = the display is stuck in a present
	inside := make(chan struct{}, 1024)
	r := newRig(t, DefaultConfig(), nil)
	r.logoUp()
	r.fake.OnPresent(func(p render.Presentation) {
		r.presented(p)
		if p.Frame {
			select {
			case inside <- struct{}{}:
			default:
			}
			gate.Lock()
			gate.Unlock() //nolint:staticcheck // waiting is the point
		}
	})
	gate.Lock()
	for len(inside) > 0 {
		<-inside
	}
	<-inside // the display goroutine is now presenting a logo frame
	start := time.Now()
	r.start()
	r.Mode(groovy.NTSC480i60)
	r.Field(groovyrecv.Field{Frame: 1, Field: 0, BGR: solid(9, fieldBytes)})
	if took := time.Since(start); took > time.Second {
		t.Errorf("the handler waited %v for the display", took)
	}
	if strings.Contains(r.history(), "field") {
		t.Error("a field was shown while the logo was still being drawn")
	}
	gate.Unlock()
	r.videoUp()
	r.Field(groovyrecv.Field{Frame: 2, Field: 1, BGR: solid(9, fieldBytes)})
	time.Sleep(50 * time.Millisecond)
	if got := r.history(); !strings.HasSuffix(got, "black field") {
		t.Errorf("showed %q", got)
	}
	if st := r.stats; st.dropped != 1 || st.next+st.later != 1 {
		t.Errorf("stats %+v", st)
	}
}

func TestUnsupported(t *testing.T) {
	for _, tc := range []struct {
		name string
		rgb  byte
		ml   groovy.Modeline
		want string
	}{
		{"PAL", groovy.RGBMode888, groovy.PAL576i50, "720x576 interlaced, 50.00 Hz"},
		{"format", groovy.RGBMode565, groovy.NTSC480i60, "pixel format RGB565"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, DefaultConfig(), nil)
			r.SessionStart(groovyrecv.Session{RGBMode: tc.rgb})
			r.Mode(tc.ml)
			eventually(t, "the message", func() bool {
				sc := r.scene()
				return sc != nil && sc.kind == sceneUnsupported && sc.detail == tc.want
			})
			if black(r.fake.Picture()) {
				t.Error("nothing on screen")
			}
			if r.Status().VideoReady {
				t.Error("claims to be ready")
			}
			before := r.fake.Picture()
			r.Field(groovyrecv.Field{Frame: 1, BGR: solid(9, 720*288*3)})
			if !bytes.Equal(before, r.fake.Picture()) {
				t.Error("a field of an unsupported mode was shown")
			}
			// A usable SWITCHRES or INIT ends it.
			r.cast(groovy.NTSC480i60)
			if !black(r.fake.Picture()) {
				t.Error("the message is still there")
			}
			if !r.Status().VideoReady {
				t.Error("not ready")
			}
		})
	}
}

// While the output changes mode everything else goes on, and the sender is not
// steered by a display that is not running.
func TestSlowModeChange(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	r := newRig(t, DefaultConfig(), func(f *render.Fake) {
		f.OnSetMode(func(p render.Preset) error {
			if p == render.Preset240p {
				<-release
			}
			return nil
		})
	})
	r.logoUp()
	start := time.Now()
	r.start()
	r.Mode(groovy.NTSC240p60)
	for frame := uint32(1); frame <= 3; frame++ {
		if r.Status().VideoReady {
			t.Fatal("ready before the mode is set")
		}
		r.Field(groovyrecv.Field{Frame: frame, BGR: solid(9, fieldBytes)})
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("the handler waited %v for the display", took)
	}
	if got := r.stats.dropped; got != 3 {
		t.Errorf("%d fields dropped, want 3", got)
	}
	unblock()
	r.videoUp()
	if !black(r.fake.Picture()) || !r.Status().VideoReady {
		t.Error("want a black screen that is ready")
	}
	r.Field(groovyrecv.Field{Frame: 4, BGR: solid(9, fieldBytes)})
	r.expectPicture(func(int) byte { return 9 })
}

// Mode changes, ends and starts that arrive while the display is busy lead to
// the newest state, not through all of them.
func TestDisplayCatchesUp(t *testing.T) {
	entered, release := make(chan struct{}, 8), make(chan struct{})
	r := newRig(t, DefaultConfig(), func(f *render.Fake) {
		f.OnSetMode(func(render.Preset) error { entered <- struct{}{}; <-release; return nil })
	})
	<-entered // busy with the logo's mode
	r.start()
	r.Mode(groovy.NTSC240p60)
	r.SessionEnd(groovyrecv.EndRestart)
	r.start()
	r.Mode(groovy.NTSC480i60)
	close(release)
	r.videoUp()
	if r.modes() != "480i" || strings.Contains(r.history(), "drawing") {
		t.Errorf("modes %q, showed %q", r.modes(), r.history())
	}
}

func TestStockKernelFallsBackTo240p(t *testing.T) {
	r := newRig(t, DefaultConfig(), func(f *render.Fake) {
		f.OnSetMode(func(p render.Preset) error {
			if p == render.Preset480i {
				return render.ErrNeedsPatchedKernel
			}
			return nil
		})
	})
	r.logoUp()
	r.start()
	r.Mode(groovy.NTSC480i60)
	eventually(t, "the message", func() bool {
		sc := r.scene()
		return sc != nil && sc.kind == sceneUnsupported && strings.Contains(sc.detail, "GroovyPi kernel")
	})
	r.cast(groovy.NTSC240p60)
	if r.modes() != "240p" {
		t.Errorf("modes %q", r.modes())
	}
}

func TestDisplayFailureStops(t *testing.T) {
	broken := errors.New("broken")
	t.Run("at the start", func(t *testing.T) {
		r := newRig(t, DefaultConfig(), func(f *render.Fake) {
			f.OnSetMode(func(render.Preset) error { return broken })
		})
		if err := <-r.done; !errors.Is(err, broken) {
			t.Errorf("run returned %v", err)
		}
	})
	t.Run("in the logo", func(t *testing.T) {
		r := newRig(t, DefaultConfig(), nil)
		r.logoUp()
		_ = r.fake.Close()
		if err := <-r.done; !errors.Is(err, render.ErrClosed) {
			t.Errorf("run returned %v", err)
		}
	})
	t.Run("in a cast", func(t *testing.T) {
		r := newRig(t, DefaultConfig(), nil)
		r.cast(groovy.NTSC480i60)
		_ = r.fake.Close()
		r.Field(groovyrecv.Field{Frame: 1, BGR: solid(9, fieldBytes)})
		if err := <-r.done; !errors.Is(err, render.ErrClosed) {
			t.Errorf("run returned %v", err)
		}
	})
	// Nothing is presented in these, so nobody else would notice.
	for name, enter := range map[string]func(*rig){
		"in black": func(r *rig) { r.start() },
		"in a message": func(r *rig) {
			r.start()
			r.Mode(groovy.PAL576i50)
		},
		"in a cast without fields": func(r *rig) { r.cast(groovy.NTSC480i60) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, DefaultConfig(), nil)
			enter(r)
			eventually(t, "the scene", func() bool { sc := r.scene(); return sc != nil && sc.kind != sceneLogo })
			_ = r.fake.Close()
			select {
			case err := <-r.done:
				if !errors.Is(err, render.ErrClosed) {
					t.Errorf("run returned %v", err)
				}
			case <-time.After(patience):
				t.Fatal("nobody noticed")
			}
		})
	}
}

// stuck is a display that has stopped refreshing. It notes how long it is waited
// for.
type stuck struct {
	*render.Fake
	waits chan time.Duration
}

func (s *stuck) WaitRefresh(ctx context.Context) error {
	end, _ := ctx.Deadline()
	select {
	case s.waits <- time.Until(end):
	default:
	}
	<-ctx.Done()
	return fmt.Errorf("wait: %w", ctx.Err())
}

// Looking whether the display is alive must not hold up the next scene, nor take
// a display that is only slow for a dead one.
func TestAliveCheckIsShort(t *testing.T) {
	r := &stuck{Fake: render.NewFake(time.Now), waits: make(chan time.Duration, 1)}
	d := newDisplay(r, false)
	d.begin()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.run(ctx) }()
	for range 2 {
		select {
		case wait := <-r.waits:
			if wait > 10*time.Millisecond {
				t.Errorf("waits up to %v", wait)
			}
		case err := <-done:
			t.Fatalf("run returned %v", err)
		case <-time.After(patience):
			t.Fatal("never looked")
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("run returned %v", err)
	}
}

// clock is cranked by hand.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// A field goes on its own lines, or with swap_fields on the other ones, and
// Status names the sender's field whose lines are being scanned right now.
func TestStatusNamesTheFieldShown(t *testing.T) {
	for _, swap := range []bool{false, true} {
		t.Run(fmt.Sprint("swap ", swap), func(t *testing.T) {
			clk := &clock{t: time.Unix(1000, 0)}
			cfg := DefaultConfig()
			cfg.SwapFields = swap
			fake := render.NewFake(clk.now)
			a := New(cfg, fake, (&fakeSound{}).open, Options{})
			defer a.player.Close()
			a.SessionStart(groovyrecv.Session{RGBMode: groovy.RGBMode888, SampleRate: 48000, Channels: 2})
			a.Mode(groovy.NTSC480i60)
			sc, _, _ := a.disp.next(time.Now())
			if err := a.disp.apply(sc); err != nil {
				t.Fatal(err)
			}
			sent := [2]byte{100, 200}
			for f, v := range sent {
				a.Field(groovyrecv.Field{Frame: uint32(f + 1), Field: uint8(f), BGR: solid(v, fieldBytes)})
			}
			r := &rig{App: a, t: t, fake: fake}
			first := 0
			if swap {
				first = 1
			}
			r.expectPicture(func(y int) byte { return sent[(y+first)&1] })

			for range 6 {
				clk.advance(10 * time.Millisecond)
				at, st := fake.Raster(), a.Status()
				scanned := r.lineValues()[at.Field] // the raster's field is the parity of its lines
				if scanned != sent[st.RasterField] {
					t.Errorf("refresh %d scans the lines with %d, but Status says field %d", at.Seq, scanned, st.RasterField)
				}
				want := groovyrecv.Status{Seq: at.Seq, Line: at.Line, Lines: 262, ActiveStart: 22,
					RasterField: st.RasterField, VideoReady: true, AudioReady: true}
				if st != want {
					t.Errorf("status %+v, want %+v", st, want)
				}
			}
			// Field 1 was presented while the refresh of field 0 or 1 ran; its
			// outcome depends on which raster lines it went to.
			if st := a.stats; st.next != 1 || st.later != 1 {
				t.Errorf("stats %+v", st)
			}
		})
	}
}

func TestStatus240p(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SwapFields = true // means nothing here
	r := newRig(t, cfg, nil)
	r.cast(groovy.NTSC240p60)
	pic := solid(0, fieldBytes)
	for y := range 240 {
		pic[y*rowBytes] = byte(y)
	}
	r.Field(groovyrecv.Field{Frame: 1, BGR: pic})
	r.expectPicture(func(y int) byte { return byte(y) })
	for range 5 {
		if st := r.Status(); st.RasterField != 0 || st.ActiveStart != 23 || st.Lines != 263 || !st.VideoReady {
			t.Errorf("status %+v", st)
		}
		time.Sleep(8 * time.Millisecond)
	}
}

// With swap_fields our own pictures trade lines too, or the logo would look
// torn on the screens that need the setting. 240p has no fields to swap.
func TestSwapAppliesToOwnPictures(t *testing.T) {
	for _, tc := range []struct {
		mode render.Preset
		swap bool
		flip int
	}{
		{render.Preset480i, false, 0},
		{render.Preset480i, true, 1},
		{render.Preset240p, true, 0},
	} {
		fake := render.NewFake(time.Now)
		d := newDisplay(fake, tc.swap)
		if err := d.setMode(tc.mode); err != nil {
			t.Fatal(err)
		}
		for y := range tc.mode.Height() {
			d.frame[y*rowBytes] = byte(y)
		}
		if err := d.present(); err != nil {
			t.Fatal(err)
		}
		r := &rig{t: t, fake: fake}
		r.expectPicture(func(y int) byte { return byte(y ^ tc.flip) })
	}
}

// A source of another size is centred, and the engine's buffer, which the next
// delta builds on, stays as it was.
func TestFieldOfAnotherSize(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SwapFields = true
	r := newRig(t, cfg, nil)
	ml := groovy.NTSC480i60
	ml.HActive, ml.VActive = 640, 448
	r.cast(ml)
	src := solid(7, 640*224*3)
	r.Field(groovyrecv.Field{Frame: 1, Field: 0, BGR: src})
	if !bytes.Equal(src, solid(7, len(src))) {
		t.Fatal("the source was modified")
	}
	pic := r.fake.Picture()
	for y := range 480 {
		line := pic[y*rowBytes:][:rowBytes]
		if y&1 == 0 || y < 16 || y >= 464 {
			if !black(line) {
				t.Fatalf("line %d is not black", y)
			}
			continue
		}
		if !black(line[:120]) || !black(line[len(line)-120:]) || !bytes.Equal(line[120:len(line)-120], src[:640*3]) {
			t.Fatalf("line %d is wrong", y)
		}
	}
}

func TestSoundReadyAtOnce(t *testing.T) {
	r := newRig(t, DefaultConfig(), nil)
	if r.Status().AudioReady {
		t.Error("ready without a session")
	}
	r.start()
	if !r.Status().AudioReady {
		t.Error("not ready right after SessionStart")
	}
	r.SessionEnd(groovyrecv.EndRestart)
	r.SessionStart(groovyrecv.Session{RGBMode: groovy.RGBMode888}) // no audio
	if r.Status().AudioReady {
		t.Error("ready although the session has no audio")
	}
}

// device is a sound device whose answers the test sets.
type device struct {
	writeErr, delayErr error
	delay              int
}

func (d *device) Write(pcm []byte) (int, error) {
	if d.writeErr != nil {
		return 0, d.writeErr
	}
	return len(pcm) / 4, nil
}
func (d *device) Delay() (int, error) { return d.delay, d.delayErr }
func (d *device) Close() error        { return nil }

// soundRig opens devices the way the Player does.
type soundRig struct {
	t    *testing.T
	a    *App
	open audio.Opener
	next audio.Output // nil = there is no device
}

func newSoundRig(t *testing.T) *soundRig {
	r := &soundRig{t: t, a: &App{}}
	r.open = r.a.watched(func(string, int, int) (audio.Output, error) {
		if r.next == nil {
			return nil, errors.New("no such device")
		}
		return r.next, nil
	})
	return r
}

func (r *soundRig) opens(d *device) audio.Output {
	r.t.Helper()
	r.next = d
	out, err := r.open("x", 48000, 2)
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *soundRig) expect(w *soundWatch, state string, underruns uint64) {
	r.t.Helper()
	if w.state() != state || w.underruns.Load() != underruns {
		r.t.Errorf("%s, %d underruns; want %s, %d", w.state(), w.underruns.Load(), state, underruns)
	}
}

func TestSoundWatch(t *testing.T) {
	r := newSoundRig(t)
	w := &soundWatch{}
	r.a.sound.Store(w)
	r.expect(w, "opening", 0)
	if _, err := r.open("x", 48000, 2); err == nil {
		t.Fatal("the error was lost")
	}
	r.expect(w, "no device", 0)

	pcm := make([]byte, 1920)
	d := &device{}
	out := r.opens(d)
	_, _ = out.Delay() // nothing written yet: not an underrun
	r.expect(w, "waiting for sound", 0)
	_, _ = out.Write(pcm)
	r.expect(w, "playing", 0)
	d.writeErr = audio.ErrUnderrun
	_, _ = out.Write(pcm)
	r.expect(w, "waiting for sound", 1)
	_, _ = out.Delay() // the same underrun
	r.expect(w, "waiting for sound", 1)
	d.writeErr, d.delay = nil, 480
	_, _ = out.Write(pcm)
	_, _ = out.Delay()
	r.expect(w, "playing", 1)
	d.delay = 0
	_, _ = out.Delay()
	_, _ = out.Delay()
	r.expect(w, "waiting for sound", 2)

	// Unplugged while playing, then plugged in again before there is new sound.
	for _, broken := range []*device{{writeErr: errors.New("gone"), delay: 480}, {delayErr: errors.New("gone")}} {
		d := &device{delay: 480}
		out := r.opens(d)
		_, _ = out.Write(pcm)
		r.expect(w, "playing", 2)
		*d = *broken
		if _, err := out.Delay(); err == nil {
			_, _ = out.Write(pcm)
		}
		r.expect(w, "no device", 2)
		r.opens(&device{})
		r.expect(w, "waiting for sound", 2)
	}
}

// The Player may still be inside a call for the session before.
func TestSoundWatch_LateCallsOfTheLastSession(t *testing.T) {
	r := newSoundRig(t)
	first, second := &soundWatch{}, &soundWatch{}
	r.a.sound.Store(first)
	d := &device{}
	out := r.opens(d)
	r.a.sound.Store(second)
	_, _ = out.Write(make([]byte, 1920))
	d.writeErr = audio.ErrUnderrun
	_, _ = out.Write(make([]byte, 1920))
	r.expect(first, "waiting for sound", 1)
	r.expect(second, "opening", 0)
}

func TestEachSessionHasItsOwnSoundWatch(t *testing.T) {
	r := newRig(t, DefaultConfig(), nil)
	r.start()
	first := r.stats.sound
	first.underruns.Add(3)
	r.SessionEnd(groovyrecv.EndRestart)
	r.start()
	if second := r.stats.sound; second == first || second.underruns.Load() != 0 || r.sound.Load() != second {
		t.Error("the second session reports the sound of the first")
	}
	r.SessionEnd(groovyrecv.EndRestart)
	r.SessionStart(groovyrecv.Session{RGBMode: groovy.RGBMode888})
	if r.stats.sound != nil {
		t.Error("a session without sound reports some")
	}
}

// logLines collects what is logged, as "message key=value ...".
type logLines struct {
	mu    sync.Mutex
	lines []map[string]string
}

func (l *logLines) Enabled(context.Context, slog.Level) bool { return true }
func (l *logLines) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *logLines) WithGroup(string) slog.Handler            { return l }
func (l *logLines) Handle(_ context.Context, r slog.Record) error {
	line := map[string]string{"msg": r.Message}
	r.Attrs(func(a slog.Attr) bool { line[a.Key] = a.Value.String(); return true })
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
	return nil
}

func (l *logLines) with(msg string) []map[string]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]string
	for _, line := range l.lines {
		if line["msg"] == msg {
			out = append(out, line)
		}
	}
	return out
}

func captureLog(t *testing.T) *logLines {
	old, l := slog.Default(), &logLines{}
	slog.SetDefault(slog.New(l))
	t.Cleanup(func() { slog.SetDefault(old) })
	return l
}

// sendField sends a field as LZ4, without the datagrams for which drop is true.
// It takes about 10 of them.
func sendField(t *testing.T, conn *net.UDPConn, frame uint32, drop func(chunk int) bool) {
	t.Helper()
	bgr := solid(0, fieldBytes)
	rand.New(rand.NewSource(int64(frame))).Read(bgr[:12000])
	block := make([]byte, lz4.CompressBlockBound(len(bgr)))
	var c lz4.Compressor
	block = block[:groovy.LZ4CompressBlockInto(&c, block, bgr)]
	pkts := [][]byte{groovy.BuildBlitHeader(groovy.BlitOpts{Frame: frame, Field: uint8(frame+1) & 1,
		Compressed: true, CompressedSize: uint32(len(block))})}
	for ; len(block) > 0; block = block[min(len(block), groovy.MaxDatagram):] {
		pkts = append(pkts, block[:min(len(block), groovy.MaxDatagram)])
	}
	for i, p := range pkts {
		if drop != nil && drop(i) {
			continue
		}
		if _, err := conn.Write(p); err != nil {
			t.Fatal(err)
		}
	}
}

// The figures in the log are those of one session, and tell a loss on the
// network from a sender that leaves frames out.
func TestRun_StatsLines(t *testing.T) {
	logs := captureLog(t)
	cfg := DefaultConfig()
	cfg.Port = 0
	r := runApp(t, cfg, func(r *running) { r.App.statsEvery = 10 * time.Millisecond })
	conn := r.dial(t)

	expect := func(line map[string]string, want map[string]string) {
		t.Helper()
		for k, v := range want {
			if line[k] != v {
				t.Errorf("%s: %s=%q, want %q", line["msg"], k, line[k], v)
			}
		}
	}
	cast := func(n int, frames func()) (casting, ended map[string]string) {
		t.Helper()
		before := len(logs.with("casting"))
		ask(t, conn, groovy.BuildInit(groovy.LZ4ModeDefault, 0, 0, groovy.RGBMode888))
		if _, err := conn.Write(groovy.BuildSwitchres(groovy.NTSC480i60)); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the video scene", func() bool {
			sc := r.disp.video()
			return sc != nil
		})
		frames()
		// Both casts show four fields, the last of them at the end.
		eventually(t, "a line with all fields", func() bool {
			lines := logs.with("casting")[before:]
			if len(lines) == 0 {
				return false
			}
			casting = lines[len(lines)-1]
			return casting["fields_shown"] == "4"
		})
		if _, err := conn.Write(groovy.BuildClose()); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the last line", func() bool { return len(logs.with("cast ended")) == n })
		return casting, logs.with("cast ended")[n-1]
	}

	want := map[string]string{"fields_shown": "4", "fields_damaged": "1", "acks_withheld": "1",
		"frame_numbers_skipped": "0", "fields_repeated": "0", "audio": "off",
		"sender": conn.LocalAddr().String()}
	casting, ended := cast(1, func() {
		for f := uint32(1); f <= 5; f++ {
			var drop func(int) bool
			if f == 3 {
				drop = func(chunk int) bool { return chunk == 2 }
			}
			sendField(t, conn, f, drop)
		}
	})
	expect(ended, want)
	expect(casting, want)

	_, ended = cast(2, func() { // a source that stalls for ten fields
		for _, f := range []uint32{1, 2, 13, 14} {
			sendField(t, conn, f, nil)
		}
	})
	expect(ended, map[string]string{"fields_shown": "4", "fields_damaged": "0", "acks_withheld": "0",
		"frame_numbers_skipped": "10"})

	if buf := logs.with("groovyrecv: receive buffer"); len(buf) != 1 || buf[0]["wanted"] != "8388608" {
		// A warning with another text is logged where the system grants less.
		if small := logs.with("groovyrecv: receive buffer is small; fields may be lost"); len(small) != 1 || small[0]["wanted"] != "8388608" {
			t.Errorf("receive buffer: %v %v", buf, small)
		}
	}
}

// running is a whole App, driven over UDP.
type running struct {
	*App
	fake   *render.Fake
	sound  *fakeSound
	cancel context.CancelFunc
	done   chan error
}

func runApp(t *testing.T, cfg Config, prepare func(*running)) *running {
	t.Helper()
	r := &running{fake: render.NewFake(time.Now), sound: &fakeSound{}, done: make(chan error, 1)}
	r.App = New(cfg, r.fake, r.sound.open, Options{IP: net.IPv4(127, 0, 0, 1)})
	r.App.bindRetry = 10 * time.Millisecond
	if prepare != nil {
		prepare(r)
	}
	var ctx context.Context
	ctx, r.cancel = context.WithCancel(context.Background())
	go func() { r.done <- r.App.Run(ctx); close(r.done) }()
	t.Cleanup(func() { r.cancel(); <-r.done })
	return r
}

func (r *running) dial(t *testing.T) *net.UDPConn {
	t.Helper()
	eventually(t, "the socket", func() bool { return r.Addr() != nil })
	conn, err := net.DialUDP("udp4", nil, r.Addr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func ask(t *testing.T, conn *net.UDPConn, pkt []byte) []byte {
	t.Helper()
	if _, err := conn.Write(pkt); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(patience))
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("no answer to command %d: %v", pkt[0], err)
	}
	return buf[:n]
}

// The logo does not need the network, and the port is taken as soon as it is
// free.
func TestRun_PortInUse(t *testing.T) {
	blocker, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	cfg := DefaultConfig()
	cfg.Port = blocker.LocalAddr().(*net.UDPAddr).Port
	r := runApp(t, cfg, nil)
	eventually(t, "a moving logo", func() bool { _, n := r.fake.Presented(); return n > 5 })
	if r.Addr() != nil {
		t.Fatal("bound a port that is in use")
	}
	blocker.Close()
	conn := r.dial(t)
	if got := ask(t, conn, groovy.BuildGetVersion()); !bytes.Equal(got, []byte{1}) {
		t.Errorf("version reply % x", got)
	}
}

// ACKs keep coming while the display is stuck in a mode change, from the first
// moment on.
func TestRun_ACKsDuringModeChange(t *testing.T) {
	release := make(chan struct{})
	cfg := DefaultConfig()
	cfg.Port = 0
	r := runApp(t, cfg, func(r *running) {
		r.fake.OnSetMode(func(render.Preset) error { <-release; return nil })
	})
	defer close(release)
	conn := r.dial(t)
	ack, err := groovy.ParseACK(ask(t, conn, groovy.BuildInit(groovy.LZ4ModeOff, groovy.AudioRate48000, 2, groovy.RGBMode888)))
	if err != nil || !ack.AudioReady() {
		t.Fatalf("INIT: %+v, %v", ack, err)
	}
	if _, err := conn.Write(groovy.BuildSwitchres(groovy.NTSC480i60)); err != nil {
		t.Fatal(err)
	}
	for frame := uint32(1); frame <= 5; frame++ {
		hdr := groovy.BuildBlitHeader(groovy.BlitOpts{Frame: frame, Field: uint8(frame+1) & 1, Duplicate: true})
		ack, err := groovy.ParseACK(ask(t, conn, hdr))
		if err != nil {
			t.Fatal(err)
		}
		// In step, so that the sender runs at its own rate meanwhile.
		if ack.FrameEcho != frame || ack.FPGAFrame != frame-1 || ack.FPGAVCount != 0 || ack.VRAMReady() || !ack.AudioReady() {
			t.Errorf("frame %d: %+v", frame, ack)
		}
	}
}

func TestRun_Shutdown(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Port = 0
	r := runApp(t, cfg, func(r *running) {
		r.App.audioLimit = 50 * time.Millisecond
		r.sound.hang = make(chan struct{})
	})
	conn := r.dial(t)
	ask(t, conn, groovy.BuildInit(groovy.LZ4ModeOff, groovy.AudioRate48000, 2, groovy.RGBMode888))
	eventually(t, "the sound device", func() bool {
		r.sound.mu.Lock()
		defer r.sound.mu.Unlock()
		return slices.Equal(r.sound.opened, []int{48000})
	})
	r.cancel()
	select {
	case err := <-r.done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(patience):
		t.Fatal("a hung sound device blocks the shutdown")
	}
	if err := r.fake.PresentFrame(nil); !errors.Is(err, render.ErrClosed) {
		t.Errorf("the display was not closed: %v", err)
	}
	close(r.sound.hang)
}

func TestRun_DisplayFailure(t *testing.T) {
	broken := errors.New("broken")
	cfg := DefaultConfig()
	cfg.Port = 0
	r := runApp(t, cfg, func(r *running) {
		r.fake.OnSetMode(func(render.Preset) error { return broken })
	})
	if err := <-r.done; !errors.Is(err, broken) {
		t.Errorf("Run returned %v", err)
	}
}
