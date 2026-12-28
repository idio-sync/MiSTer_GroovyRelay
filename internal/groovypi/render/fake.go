package render

import (
	"context"
	"math"
	"sync"
	"time"
)

// Fake is a Renderer for tests. It has no display: its raster is computed from
// an injected clock and a refresh rate the test can change, and it records what
// it was asked to show.
type Fake struct {
	now func() time.Time

	mu       sync.Mutex
	pic      picture
	preset   Preset
	active   bool
	setting  bool
	closed   bool
	notReady bool
	rate     float64 // Hz; 0 means the preset's own
	anchor   time.Time
	phase    float64 // refreshes since SetMode at anchor

	modes   []Preset
	history int
	shown   []Presentation
	total   int

	onSetMode func(Preset) error
	onPresent func(Presentation)
}

// Presentation is one PresentField or PresentFrame call.
type Presentation struct {
	Preset Preset
	Frame  bool   // PresentFrame
	Field  uint8  // for PresentField; 0 in 240p
	Seq    uint64 // Raster.Seq when it was presented; visible from Seq+1
	Line   int    // Raster.Line when it was presented
	BGR    []byte // a copy
}

var _ Renderer = (*Fake)(nil)

// fakeHistory is how many presentations a Fake keeps unless told otherwise.
// Half a megabyte each, so a long test must not keep them all.
const fakeHistory = 16

// NewFake returns a Fake whose raster follows now. Pass time.Now for tests that
// run in real time.
func NewFake(now func() time.Time) *Fake {
	return &Fake{now: now, history: fakeHistory}
}

// SetRefreshRate changes the refresh rate from this moment on, without a jump.
// 0 goes back to the preset's own rate.
func (f *Fake) SetRefreshRate(hz float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	f.phase = f.phaseLocked(now)
	f.anchor = now
	f.rate = hz
}

// SetHistory sets how many recent presentations Presented returns.
func (f *Fake) SetHistory(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.history = n
	f.trimLocked()
}

// SetReady overrides Ready; a Fake is ready whenever a mode is active.
func (f *Fake) SetReady(ready bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notReady = !ready
}

// OnSetMode installs a hook that runs inside SetMode. It may block, to stand in
// for a slow mode change, or return an error, to make SetMode fail.
func (f *Fake) OnSetMode(hook func(Preset) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onSetMode = hook
}

// OnPresent installs a hook that sees every presentation, after it took effect,
// on the presenting goroutine.
func (f *Fake) OnPresent(hook func(Presentation)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onPresent = hook
}

// Modes lists every successful SetMode.
func (f *Fake) Modes() []Preset {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Preset(nil), f.modes...)
}

// Presented returns the most recent presentations, oldest first, and how many
// there have been in all.
func (f *Fake) Presented() (recent []Presentation, total int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Presentation(nil), f.shown...), f.total
}

// Picture returns a copy of the whole composed picture.
func (f *Fake) Picture() []byte { return f.pic.snapshot() }

func (f *Fake) SetMode(p Preset) error {
	f.mu.Lock()
	hook := f.onSetMode
	if f.closed {
		f.mu.Unlock()
		return ErrClosed
	}
	f.setting = true
	f.mu.Unlock()

	var err error
	if hook != nil {
		err = hook(p)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.setting = false
	if err != nil {
		return err
	}
	f.pic.reset(p)
	f.preset = p
	f.active = true
	f.phase = 0
	f.anchor = f.now()
	f.modes = append(f.modes, p)
	return nil
}

func (f *Fake) PresentField(field uint8, bgr []byte) error {
	return f.present(false, field, bgr)
}

func (f *Fake) PresentFrame(bgr []byte) error {
	return f.present(true, 0, bgr)
}

func (f *Fake) present(frame bool, field uint8, bgr []byte) error {
	f.mu.Lock()
	if err := f.usableLocked(); err != nil {
		f.mu.Unlock()
		return err
	}
	var err error
	if frame {
		err = f.pic.presentFrame(bgr)
	} else {
		if !f.preset.interlaced() {
			field = 0
		}
		err = f.pic.presentField(field, bgr)
	}
	if err != nil {
		f.mu.Unlock()
		return err
	}
	r := f.rasterLocked()
	p := Presentation{Preset: f.preset, Frame: frame, Field: field, Seq: r.Seq, Line: r.Line}
	f.total++
	hook := f.onPresent
	if f.history > 0 || hook != nil {
		p.BGR = append([]byte(nil), bgr...)
	}
	if f.history > 0 {
		f.shown = append(f.shown, p)
		f.trimLocked()
	}
	f.mu.Unlock()
	if hook != nil {
		hook(p)
	}
	return nil
}

func (f *Fake) trimLocked() {
	if extra := len(f.shown) - max(f.history, 0); extra > 0 {
		f.shown = append([]Presentation(nil), f.shown[extra:]...)
	}
}

func (f *Fake) usableLocked() error {
	switch {
	case f.closed:
		return ErrClosed
	case !f.active || f.setting:
		return ErrNoMode
	}
	return nil
}

func (f *Fake) phaseLocked(now time.Time) float64 {
	if !f.active {
		return 0
	}
	rate := f.rate
	if rate == 0 {
		rate = f.preset.Modeline.FieldRate()
	}
	return f.phase + now.Sub(f.anchor).Seconds()*rate
}

func (f *Fake) rasterLocked() Raster {
	if !f.active {
		return Raster{}
	}
	whole, part := math.Modf(max(f.phaseLocked(f.now()), 0))
	r := Raster{Seq: uint64(whole), Lines: f.preset.lines()}
	r.Line = min(int(part*float64(r.Lines)), r.Lines-1)
	if f.preset.interlaced() {
		r.Field = uint8(r.Seq & 1) // even field first
	}
	return r
}

func (f *Fake) Raster() Raster {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rasterLocked()
}

func (f *Fake) Ready() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.usableLocked() == nil && !f.notReady
}

// WaitRefresh polls, so that it works with a hand-cranked clock as well as with
// real time.
func (f *Fake) WaitRefresh(ctx context.Context) error {
	f.mu.Lock()
	err, start, modes := f.usableLocked(), f.rasterLocked().Seq, len(f.modes)
	f.mu.Unlock()
	if err != nil {
		return err
	}
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
		f.mu.Lock()
		closed, passed := f.closed, f.rasterLocked().Seq > start || len(f.modes) != modes
		f.mu.Unlock()
		if closed {
			return ErrClosed
		}
		if passed {
			return nil
		}
	}
}

func (f *Fake) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}
