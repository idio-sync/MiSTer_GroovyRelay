package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/idle"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/render"
)

const (
	rowBytes = render.Width * 3

	// refreshWait bounds one wait for the display, so that a display that has
	// stopped does not keep the logo loop from hearing about a new session.
	refreshWait = 100 * time.Millisecond

	// Where we draw nothing, aliveEvery is how often to look whether the display
	// is still there, and aliveWait how long that may hold up the next scene. A
	// renderer that is gone says so at once.
	aliveEvery = time.Second
	aliveWait  = 5 * time.Millisecond
)

type sceneKind uint8

const (
	sceneLogo        sceneKind = iota
	sceneBlack                 // a session that has not said what it sends yet
	sceneVideo                 // the sender's fields
	sceneUnsupported           // a message
)

// scene is what should be on screen. Scenes are compared by address and never
// change once handed over.
type scene struct {
	kind       sceneKind
	preset     render.Preset // video: the output mode
	srcW, srcH int           // video: the size of the sender's fields
	detail     string        // unsupported: what was asked for
}

// display decides what is on screen. The receive goroutine says what it wants
// and returns at once; one display goroutine (run) carries it out, because a
// mode change blocks for a long time. Fields are the exception: they go from
// the receive goroutine straight to the renderer, but only once the display
// goroutine has reported that their scene is up (see video), after which it
// keeps its hands off the picture. So nothing it draws can follow a field.
type display struct {
	r    render.Renderer
	swap bool

	wake   chan struct{} // capacity 1: want or logoAt changed
	failed chan error    // capacity 1: the renderer is gone

	mu     sync.Mutex
	want   *scene
	shown  *scene        // nil until something is on screen
	mode   render.Preset // the active output mode; zero = none
	logoAt time.Time     // when to go back to the logo; zero = not planned

	// The rest belongs to the display goroutine.
	idleMode render.Preset
	logo     *idle.Logo
	logoFor  render.Preset
	frame    []byte
	rowTmp   []byte
	blank    bool // nothing but black or the sender's pictures is on screen
}

func newDisplay(r render.Renderer, swap bool) *display {
	return &display{
		r:        r,
		swap:     swap,
		wake:     make(chan struct{}, 1),
		failed:   make(chan error, 1),
		want:     &scene{kind: sceneLogo},
		idleMode: render.Preset480i,
		frame:    make([]byte, rowBytes*render.Preset480i.Height()),
		rowTmp:   make([]byte, rowBytes),
	}
}

// Called by the receive goroutine. None of these wait for the display.

// show replaces the scene.
func (d *display) show(sc *scene) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.logoAt = time.Time{}
	if d.want == d.shown && d.want.kind == sceneVideo && sc.kind == sceneVideo && d.want.preset == sc.preset {
		// The output already runs as it should. Take the scene over as it is,
		// so that a sender restarting for a seek loses no field.
		d.want, d.shown = sc, sc
		return
	}
	d.want = sc
	d.signal()
}

// begin prepares for a new session whose mode is not known yet: the last
// picture of the one before stays, anything of ours makes way for black.
func (d *display) begin() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.logoAt = time.Time{}
	if d.want.kind != sceneVideo {
		d.want = &scene{kind: sceneBlack}
		d.signal()
	}
}

// logoAfter brings the logo back unless a new session begins within the delay.
func (d *display) logoAfter(delay time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.logoAt = time.Now().Add(delay)
	d.signal()
}

// video returns the scene fields may be presented for, or nil if the output is
// not showing the session's video (yet).
func (d *display) video() *scene {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.want == d.shown && d.want.kind == sceneVideo {
		return d.want
	}
	return nil
}

// status reports the active output mode, and whether the screen is as it should
// be and able to take pictures.
func (d *display) status() (mode render.Preset, ready bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.mode, d.want == d.shown && d.want.kind != sceneUnsupported
}

// swapped reports whether the even and odd lines trade places in this mode.
func (d *display) swapped(mode render.Preset) bool {
	return d.swap && mode.Modeline.Interlaced()
}

// fail makes run return err.
func (d *display) fail(err error) {
	select {
	case d.failed <- err:
	default:
	}
}

func (d *display) signal() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// run is the display goroutine. It returns nil when ctx ends, or an error when
// the display cannot be used at all.
func (d *display) run(ctx context.Context) error {
	alive := time.NewTicker(aliveEvery)
	defer alive.Stop()
	for ctx.Err() == nil {
		sc, settled, logoIn := d.next(time.Now())
		if !settled {
			if err := d.apply(sc); err != nil {
				return err
			}
			continue
		}
		if sc.kind == sceneLogo {
			if err := d.drawLogo(ctx); err != nil {
				return err
			}
			continue
		}
		var expired <-chan time.Time
		var timer *time.Timer
		if logoIn > 0 {
			timer = time.NewTimer(logoIn)
			expired = timer.C
		}
		select {
		case <-ctx.Done():
		case err := <-d.failed:
			return err
		case <-d.wake:
		case <-expired:
		case <-alive.C:
			if err := d.waitRefresh(ctx, aliveWait); err != nil {
				return err
			}
		}
		if timer != nil {
			timer.Stop()
		}
	}
	return nil
}

// next returns the scene to show, whether it is up already, and how long until
// the logo is due (0 = not planned).
func (d *display) next(now time.Time) (sc *scene, settled bool, logoIn time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.logoAt.IsZero() {
		if logoIn = d.logoAt.Sub(now); logoIn <= 0 {
			logoIn, d.logoAt = 0, time.Time{}
			if d.want.kind != sceneLogo {
				d.want = &scene{kind: sceneLogo}
			}
		}
	}
	return d.want, d.want == d.shown, logoIn
}

// apply puts a scene on screen. An error means the display is unusable.
func (d *display) apply(sc *scene) error {
	switch sc.kind {
	case sceneLogo:
		if err := d.enterIdleMode(); err != nil {
			return err
		}
		if d.logo == nil || d.logoFor != d.idleMode {
			d.logo = idle.NewLogo(render.Width, d.idleMode.Height(), d.idleMode.Modeline.Interlaced())
			d.logoFor = d.idleMode
		}
	case sceneBlack:
		if err := d.black(); err != nil {
			return err
		}
	case sceneVideo:
		if err := d.setMode(sc.preset); err != nil {
			slog.Error("the display refused the sender's video mode", "mode", sc.preset.Name, "err", err)
			d.replace(sc, &scene{kind: sceneUnsupported, detail: refusal(sc.preset, err)})
			return nil
		}
		if err := d.black(); err != nil {
			return err
		}
	case sceneUnsupported:
		if d.mode == (render.Preset{}) {
			if err := d.enterIdleMode(); err != nil {
				return err
			}
		}
		idle.DrawUnsupported(d.frame, render.Width, d.mode.Height(), sc.detail)
		if err := d.present(); err != nil {
			return err
		}
	}
	d.mu.Lock()
	d.shown = sc
	d.mu.Unlock()
	return nil
}

// replace changes the wanted scene, unless something newer is wanted already.
func (d *display) replace(old, sc *scene) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.want == old {
		d.want = sc
	}
}

func refusal(p render.Preset, err error) string {
	if errors.Is(err, render.ErrNeedsPatchedKernel) {
		return p.Name + " needs the GroovyPi kernel, which this Pi is not running"
	}
	return "this Pi's display output refused " + p.Name
}

// enterIdleMode switches to the mode of our own screens: 480i, or 240p on a
// kernel without the interlace patch, where a logo and the message about it are
// more use than no signal.
func (d *display) enterIdleMode() error {
	err := d.setMode(d.idleMode)
	if errors.Is(err, render.ErrNeedsPatchedKernel) && d.idleMode != render.Preset240p {
		slog.Error("480i is not available; showing the logo in 240p", "err", err)
		d.idleMode = render.Preset240p
		err = d.setMode(d.idleMode)
	}
	if err != nil {
		return fmt.Errorf("start the display: %w", err)
	}
	return nil
}

// setMode does nothing if the mode is active: setting it again would cost the
// clock its refresh count and the screen its picture.
func (d *display) setMode(p render.Preset) error {
	if d.mode == p {
		return nil
	}
	start := time.Now()
	if err := d.r.SetMode(p); err != nil {
		if !d.r.Ready() {
			d.noteMode(render.Preset{}) // the mode before it is gone as well
		}
		return err
	}
	d.noteMode(p)
	d.blank = true
	slog.Info("output mode", "mode", p.Name, "took_ms", time.Since(start).Milliseconds())
	return nil
}

func (d *display) noteMode(p render.Preset) {
	d.mu.Lock()
	d.mode = p
	d.mu.Unlock()
}

// black clears whatever we drew ourselves. Pictures of the sender stay.
func (d *display) black() error {
	if d.mode == (render.Preset{}) {
		return d.enterIdleMode() // which leaves it black
	}
	if d.blank {
		return nil
	}
	clear(d.frame)
	if err := d.present(); err != nil {
		return err
	}
	d.blank = true
	return nil
}

// drawLogo shows the logo as it should be at the next refresh and waits for it.
func (d *display) drawLogo(ctx context.Context) error {
	d.logo.Draw(d.frame, d.r.Raster().Seq+1)
	if err := d.present(); err != nil {
		return err
	}
	return d.waitRefresh(ctx, refreshWait)
}

// waitRefresh waits for the next refresh, but not for longer than limit. An
// error means that the display is unusable, not that it is slow.
func (d *display) waitRefresh(ctx context.Context, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err := d.r.WaitRefresh(ctx)
	if err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return nil
	}
	return fmt.Errorf("wait for the display: %w", err)
}

// present shows d.frame, which holds a picture of our own.
func (d *display) present() error {
	d.blank = false
	pic := d.frame[:rowBytes*d.mode.Height()]
	if d.swapped(d.mode) {
		swapLines(pic, d.rowTmp)
	}
	if err := d.r.PresentFrame(pic); err != nil {
		return fmt.Errorf("show a picture: %w", err)
	}
	return nil
}

// swapLines exchanges the lines of each even/odd pair. tmp holds one line.
func swapLines(pic, tmp []byte) {
	for ; len(pic) >= 2*rowBytes; pic = pic[2*rowBytes:] {
		even, odd := pic[:rowBytes], pic[rowBytes:2*rowBytes]
		copy(tmp, even)
		copy(even, odd)
		copy(odd, tmp)
	}
}
