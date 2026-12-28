package render

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"syscall"
	"time"
)

// KMSOptions configures OpenKMS. The zero value finds the VGA666 by itself.
type KMSOptions struct {
	// Card is a device path such as /dev/dri/card1. Empty tries them all.
	Card string
	// Connector is a name such as "VGA-1" or "DPI-1", as under /sys/class/drm.
	// Empty takes the first VGA or DPI connector.
	Connector string
	// Logger receives the renderer's log lines. Nil means slog.Default().
	Logger *slog.Logger
}

// display is what the renderer needs from the kernel. The real one is made of
// DRM ioctls; tests use a simulated one, so everything in this file runs
// without a Pi. Only wake and now may be called off the display goroutine.
type display interface {
	createBuffer(w, h int, format uint32) (*scanout, error)
	destroyBuffer(*scanout) error
	// setMode shows fb in the given mode, blocking until the output runs. If it
	// fails, nothing has changed.
	setMode(mode drmModeInfo, fb uint32) error
	// flip shows fb from the next refresh and reports back with a flip event.
	flip(fb uint32, token uint64) error
	// count is the kernel's vblank count. It goes up at every refresh, but not
	// always by one: see clock.go.
	count() (uint64, error)
	// queueRefresh asks for an event once the count reaches the given value, or
	// at the next refresh if it already has.
	queueRefresh(count, token uint64) error
	// wait returns when events arrive, wake is called or the timeout passes. at
	// is when the events were read.
	wait(evs []displayEvent, timeout time.Duration) (out []displayEvent, at time.Duration, err error)
	wake()
	now() time.Duration
	// restore puts back the output state found at open.
	restore() error
	close() error
}

const (
	kmsIdleWait     = 50 * time.Millisecond  // longest wait between event checks
	kmsStallAfter   = 100 * time.Millisecond // no refresh for this long: ask again
	kmsReadyWindow  = 250 * time.Millisecond // Ready needs a refresh this recent
	kmsFlipTimeout  = 500 * time.Millisecond
	kmsFirstRefresh = time.Second // after a mode set
	kmsErrorEvery   = 10 * time.Second
	kmsRateAfter    = clockWindow // events before the refresh rate is logged
	kmsGiveUpParity = 10          // undecided parity judgements before warning
)

// kms is the KMS renderer. One goroutine owns the display: it alone sets modes,
// fills buffers and flips. Callers only touch the picture and, under mu, the
// clock.
//
// Two buffers are enough. One is on screen; the other is either free or waiting
// to be shown. A new picture that arrives while a flip is waiting stays in the
// picture store and goes out with the next flip, so nothing is lost and nothing
// is ever drawn into a buffer the hardware may be reading.
type kms struct {
	dev display
	log *slog.Logger
	pic picture

	setMu sync.Mutex // one SetMode or Close at a time

	mu        sync.Mutex
	preset    Preset
	active    bool // a mode is set and refreshing
	setting   bool
	closing   bool
	clock     *rasterClock
	seen      int64         // newest refresh an event announced, in clock's numbers
	lastEvent time.Duration // when it was read
	refreshed chan struct{} // closed and replaced at every refresh
	request   *kmsRequest

	done chan struct{} // closed when the display goroutine has ended
	err  error         // why, if not Close; read after done

	// The rest belongs to the display goroutine.
	bufs        [2]*scanout
	front       int
	format      uint32 // settled by the first mode set that works; 0 before
	flipping    bool
	flipAt      time.Duration
	flipToken   uint64 // tags the newest flip the kernel accepted
	flipWarned  bool
	token       uint64 // tags refresh events, so those of an earlier mode are ignored
	asked       bool   // for refresh events, in this mode
	askedAt     time.Duration
	lastCount   uint64 // the kernel's count at the newest refresh event
	stalled     bool
	rateLogged  bool
	parityWarn  bool
	loggedState parityReport
	lastFlipErr time.Duration
	evs         []displayEvent
}

type kmsRequest struct {
	preset Preset
	close  bool
	reply  chan error
}

var _ Renderer = (*kms)(nil)

func newKMS(dev display, log *slog.Logger) *kms {
	if log == nil {
		log = slog.Default()
	}
	k := &kms{
		dev:       dev,
		log:       log,
		refreshed: make(chan struct{}),
		done:      make(chan struct{}),
	}
	go k.run()
	return k
}

func (k *kms) SetMode(p Preset) error {
	k.setMu.Lock()
	defer k.setMu.Unlock()
	return k.do(&kmsRequest{preset: p, reply: make(chan error, 1)})
}

func (k *kms) Close() error {
	k.setMu.Lock()
	defer k.setMu.Unlock()
	err := k.do(&kmsRequest{close: true, reply: make(chan error, 1)})
	if errors.Is(err, ErrClosed) {
		return nil // closing twice is fine
	}
	return err
}

// do hands a request to the display goroutine and waits for the answer.
func (k *kms) do(r *kmsRequest) error {
	k.mu.Lock()
	if k.closing {
		k.mu.Unlock()
		<-k.done
		return k.closedErr()
	}
	k.request = r
	k.dev.wake()
	k.mu.Unlock()
	select {
	case err := <-r.reply:
		return err
	case <-k.done:
		select {
		case err := <-r.reply:
			return err
		default:
			return k.closedErr()
		}
	}
}

func (k *kms) closedErr() error {
	if k.err != nil {
		return k.err
	}
	return ErrClosed
}

func (k *kms) PresentField(field uint8, bgr []byte) error {
	return k.present(func() error { return k.pic.presentField(field, bgr) })
}

func (k *kms) PresentFrame(bgr []byte) error {
	return k.present(func() error { return k.pic.presentFrame(bgr) })
}

func (k *kms) present(store func() error) error {
	k.mu.Lock()
	err := k.usableLocked()
	k.mu.Unlock()
	if err != nil {
		return err
	}
	if err := store(); err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.closing {
		k.dev.wake()
	}
	return nil
}

func (k *kms) usableLocked() error {
	switch {
	case k.closing:
		return ErrClosed
	case !k.active || k.setting:
		return ErrNoMode
	}
	return nil
}

func (k *kms) Raster() Raster {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.clock == nil {
		return Raster{}
	}
	return k.clock.raster(k.dev.now())
}

func (k *kms) Ready() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.usableLocked() == nil && k.dev.now()-k.lastEvent < kmsReadyWindow
}

func (k *kms) WaitRefresh(ctx context.Context) error {
	k.mu.Lock()
	if k.closing {
		k.mu.Unlock()
		return ErrClosed
	}
	if k.clock == nil {
		k.mu.Unlock()
		return ErrNoMode
	}
	// The clock can be a moment ahead of the event for the same refresh, which
	// must not count as the next one.
	clock := k.clock
	k.clock.raster(k.dev.now())
	from, ch := k.clock.last, k.refreshed
	k.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-k.done:
			return k.closedErr()
		case <-ch:
		}
		k.mu.Lock()
		if k.clock != clock || k.seen > from {
			k.mu.Unlock()
			return nil
		}
		ch = k.refreshed
		k.mu.Unlock()
	}
}

// run is the display goroutine.
func (k *kms) run() {
	defer close(k.done)
	for {
		k.mu.Lock()
		r := k.request
		k.request = nil
		k.mu.Unlock()
		if r != nil {
			if r.close {
				r.reply <- k.shutdown()
				return
			}
			r.reply <- k.setMode(r.preset)
		}
		if k.isActive() {
			k.showNewest()
			k.keepRefreshing()
		}
		if err := k.pump(kmsIdleWait); err != nil {
			k.log.Error("display failed", "err", err)
			k.err = fmt.Errorf("render: display failed: %w", err)
			k.shutdown()
			return
		}
	}
}

func (k *kms) isActive() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.active
}

// setMode runs on the display goroutine.
func (k *kms) setMode(p Preset) error {
	if p.Modeline.HActive != Width || p.lines() <= p.FieldHeight() {
		return fmt.Errorf("render: %q is not a usable preset", p.Name)
	}
	k.mu.Lock()
	if k.active && k.preset == p {
		// Already in this mode. Re-setting it would make the CRT lose sync for
		// nothing, and lose what the clock has learned.
		k.clock.restart(k.dev.now())
		k.mu.Unlock()
		k.pic.reset(p)
		return nil
	}
	k.setting = true
	k.mu.Unlock()

	bufs, err := k.switchTo(p)
	if err != nil {
		k.mu.Lock()
		k.setting = false
		k.mu.Unlock()
		return err
	}

	// The new mode is on screen, so the old buffers are free.
	k.destroyBuffers(k.bufs)
	k.bufs, k.front, k.flipping = bufs, 0, false
	k.token++
	k.asked, k.lastCount = false, 0
	k.stalled, k.rateLogged, k.parityWarn = false, false, false
	k.loggedState = parityReport{}
	k.pic.reset(p)

	clock := newRasterClock(p)
	k.mu.Lock()
	k.active = false
	k.preset = p
	k.clock = clock
	k.seen = -1
	k.mu.Unlock()

	// Hold on until the display is seen to run, so that Raster is good as soon
	// as SetMode returns.
	deadline := k.dev.now() + kmsFirstRefresh
	for !clock.running() && err == nil {
		if k.dev.now() > deadline {
			err = fmt.Errorf("render: %s was set but the display reports no refreshes", p.Name)
			break
		}
		k.keepRefreshing()
		err = k.pump(kmsIdleWait)
	}
	k.mu.Lock()
	k.setting = false
	k.active = err == nil
	k.mu.Unlock()
	if err == nil {
		k.log.Info("display mode set", "mode", p.Name, "pixel_format", formatName(k.format))
	}
	return err
}

// switchTo makes black buffers and switches the output to them. On failure the
// output is as it was.
func (k *kms) switchTo(p Preset) (bufs [2]*scanout, err error) {
	formats := []uint32{drmFormatRGB888, drmFormatXRGB8888}
	if k.format != 0 {
		formats = []uint32{k.format}
	}
	for _, format := range formats {
		bufs, err = k.trySwitch(p, format)
		if err == nil {
			k.format = format
			return bufs, nil
		}
		if !errors.Is(err, syscall.EINVAL) {
			break // not about the format
		}
	}
	if p.interlaced() && errors.Is(err, syscall.EINVAL) {
		return bufs, fmt.Errorf("%w: %w", ErrNeedsPatchedKernel, err)
	}
	return bufs, fmt.Errorf("render: setting %s: %w", p.Name, err)
}

func (k *kms) trySwitch(p Preset, format uint32) (bufs [2]*scanout, err error) {
	for i := range bufs {
		if bufs[i], err = k.dev.createBuffer(Width, p.Height(), format); err != nil {
			k.destroyBuffers(bufs)
			return [2]*scanout{}, err
		}
		clear(bufs[i].mem)
	}
	if err = k.dev.setMode(modeInfoFor(p.Name, p.Modeline), bufs[0].fb); err != nil {
		k.destroyBuffers(bufs)
		return [2]*scanout{}, err
	}
	return bufs, nil
}

func (k *kms) destroyBuffers(bufs [2]*scanout) {
	for _, b := range bufs {
		if b == nil {
			continue
		}
		if err := k.dev.destroyBuffer(b); err != nil {
			k.log.Warn("freeing a display buffer failed", "err", err)
		}
	}
}

// showNewest flips to the current picture if it is not on screen yet.
func (k *kms) showNewest() {
	now := k.dev.now()
	back := k.bufs[1-k.front]
	if k.flipping {
		if now-k.flipAt < kmsFlipTimeout {
			return
		}
		// Either the flip is still waiting or its event got lost, and until we
		// know which, neither buffer is safe to draw into. Asking for the same
		// flip again settles it: the kernel refuses while one is waiting, and
		// otherwise reports the new one when it is done.
		if !k.flipWarned {
			k.flipWarned = true
			k.log.Warn("a page flip is overdue; asking again")
		}
		k.submitFlip(back, now)
		k.flipAt = now
		return
	}
	if k.pic.shownBy(k.bufs[k.front]) {
		return
	}
	k.pic.flush(back)
	if k.submitFlip(back, now) {
		k.flipping, k.flipAt, k.flipWarned = true, now, false
	}
}

// submitFlip reports whether the kernel accepted the flip. Each one gets its own
// token, so a late event cannot pass for the completion of a later flip.
func (k *kms) submitFlip(b *scanout, now time.Duration) bool {
	err := k.dev.flip(b.fb, k.flipToken+1)
	if err == nil {
		k.flipToken++
		return true
	}
	// Busy means the kernel has not finished with the last flip. Either way the
	// picture still differs from what is on screen, so a later refresh tries
	// again.
	if !errors.Is(err, syscall.EBUSY) && (k.lastFlipErr == 0 || now-k.lastFlipErr > kmsErrorEvery) {
		k.lastFlipErr = now
		k.log.Error("page flip failed", "err", err)
	}
	return false
}

// keepRefreshing keeps refresh events coming, whether or not anything is being
// presented: ACKs need the raster at all times. Normally handleRefresh asks for
// the next event; this starts the chain, and mends it if it breaks.
func (k *kms) keepRefreshing() {
	now := k.dev.now()
	if k.asked {
		k.mu.Lock()
		last := k.lastEvent
		k.mu.Unlock()
		if now-max(last, k.askedAt) < kmsStallAfter {
			return
		}
		if !k.stalled {
			k.stalled = true
			k.log.Warn("the display stopped reporting refreshes; asking again")
		}
	}
	k.asked, k.askedAt = true, now
	count, err := k.dev.count()
	if err == nil {
		err = k.dev.queueRefresh(count+1, k.token)
	}
	if err != nil && !k.stalled {
		k.stalled = true
		k.log.Warn("asking for refresh events failed", "err", err)
	}
}

// pump waits for display events and handles them.
func (k *kms) pump(timeout time.Duration) error {
	evs, at, err := k.dev.wait(k.evs[:0], timeout)
	k.evs = evs
	if err != nil {
		return err
	}
	for _, e := range evs {
		switch {
		case e.kind == eventRefresh && e.token == k.token:
			k.handleRefresh(e, at)
		case e.kind == eventFlip && e.token == k.flipToken && k.flipping:
			k.flipping = false
			k.front = 1 - k.front
		}
	}
	return nil
}

func (k *kms) handleRefresh(e displayEvent, at time.Duration) {
	if e.count <= k.lastCount {
		// A second event for the same vblank, left over from asking again after
		// a stall. Answering it too would keep two chains of events going.
		return
	}
	k.lastCount = e.count
	k.stalled = false
	if err := k.dev.queueRefresh(e.count+1, k.token); err != nil {
		k.log.Warn("asking for the next refresh event failed", "err", err)
	}
	k.mu.Lock()
	n, isNew := k.clock.observe(at, e.stamp)
	k.seen = n
	k.lastEvent = at
	c := k.clock
	parity, observed, missed, period := c.parity, c.observed, c.missed, c.period
	if isNew {
		close(k.refreshed)
		k.refreshed = make(chan struct{})
	}
	k.mu.Unlock()

	if !k.rateLogged && observed >= kmsRateAfter {
		k.rateLogged = true
		k.log.Info("display refresh measured",
			"hz", float64(time.Second)/period,
			"expected_hz", k.clock.preset.Modeline.FieldRate(),
			"refreshes_without_event", missed)
	}
	k.logParity(parity)
}

// logParity reports how the field being shown was worked out. This is the first
// thing to look at in a log from a Pi: see the comment in clock.go.
func (k *kms) logParity(p parityReport) {
	attrs := []any{
		"event_skew_lines", p.skew,
		"kernel_stamp_skew_lines", p.stampSkew,
	}
	switch {
	case p.settled && !k.loggedState.settled:
		k.log.Info("raster field identified from field lengths", attrs...)
	case p.changes != k.loggedState.changes:
		k.log.Warn("raster field identification changed", attrs...)
	case p.undecided >= kmsGiveUpParity && !k.parityWarn:
		k.parityWarn = true
		k.log.Warn("cannot tell which raster field is showing; the field reported to the sender may be inverted", attrs...)
	}
	k.loggedState = p
}

// shutdown restores the output and releases everything.
func (k *kms) shutdown() error {
	k.mu.Lock()
	k.closing = true // from here on nobody touches dev but us
	k.active = false
	k.mu.Unlock()
	// Restore first: freeing a buffer that is on screen turns the output off.
	restoreErr := k.dev.restore()
	k.destroyBuffers(k.bufs)
	k.bufs = [2]*scanout{}
	if restoreErr != nil {
		k.log.Warn("could not restore the previous display mode", "err", restoreErr)
	}
	return k.dev.close()
}

func formatName(format uint32) string {
	return string([]byte{byte(format), byte(format >> 8), byte(format >> 16), byte(format >> 24)})
}
