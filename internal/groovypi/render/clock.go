package render

import (
	"math"
	"slices"
	"time"
)

// How the clock knows where the beam is, and which field it is drawing
//
// Sources: drivers/gpu/drm in raspberrypi/linux at the commit the appliance pins,
// 3dd2c2c507c271d411fab2e82a2b3b7e0b6d3f16 (6.12.25, tag stable_20250428), and
// branch rpi-6.18.y as of December 2026. "6.12" below means the pinned commit.
// The two commits quoted by hash are newer than it: they are cited for what
// their messages say about the hardware, not for code that runs here.
//
// One event per field. The Pi's pixel valve (PV) interrupts on VFP_START, the
// line after the last picture line (vc4_crtc.c: vc4_enable_vblank,
// vc4_crtc_irq_handler). In an interlaced mode it is given a separate vertical
// front porch for each field (PV_VERTB and PV_VERTB_EVEN in
// vc4_crtc_config_pv), so it interrupts once per field.
//
// The kernel's vblank count is not a count of those events. vc4 has no hardware
// counter, so drm_update_vblank_count divides the time since the last vblank by
// the length it believes a field has. On 6.12 that is half the real length:
// drm_mode_convert_umode has already halved crtc_vtotal for an interlaced mode,
// and drm_calc_timestamping_constants halves the result again. The count then
// goes up by two per field. rpi-6.18.y halves once, and counts by one. So the
// count is used only to ask for the next event, and this clock numbers
// refreshes itself, from the time that has passed.
//
// A refresh starts at that event. When the PV reaches VFP_START the scaler (HVS)
// starts on the next refresh at once, picking up the newest display list and
// refilling its FIFO in about 7 us (commit 7e257d16dc8d, "Don't treat a late
// vblank irq as active scanout"). A flip committed after the event is therefore
// shown one refresh later.
//
// Alternate lines are picked by the hardware. The HVS gets the full 480-line
// framebuffer and the full mode height, plus an INTERLACE bit
// (vc4_hvs_init_channel); the PV is told each field has 240 lines
// (crtc_vdisplay). Nothing in the driver touches the framebuffer address per
// field, so it is the HVS that steps over every other line.
//
// Which field. The event does not say, and neither its sequence number nor its
// timestamp settles it:
//   - The DRM count goes up by one or two per field, and by some other step at a
//     mode set (drm_reset_vblank_timestamp).
//   - Counting from the mode set gives only a guess. The PV starts with the even
//     field, and SETCRTC returns once that has ended (vc4_atomic_commit_tail
//     waits for flip_done), so the first event we can ask for ends the odd field
//     and refresh 0 is even. A delay of a field before asking breaks that.
//   - The HVS knows (DISPSTATX bit 27) but the driver uses it only to shift the
//     timestamp by half a line, on 6.18 only. 6.12 uses a frame counter whose
//     parity is random per mode set, and its timestamps also jump by the
//     blanking time when the interrupt is served late.
//
// But the two fields are not the same length. For DPI, vc4_crtc_config_pv makes
// the PV start with the even field, gives the odd field one extra back porch
// line and delays its vsync by half a line. An even field is 262 lines long and
// an odd one 263. The odd field's picture so starts half a line later after its
// vsync, which is what puts it on the lower, odd, raster lines. Commit
// aa4df0e78a0d ("Use the HVS field bit for interlaced scanout position")
// measured this on Pi 3, 4 and 5: with its half-line correction applied to the
// right field event intervals are equal to within 2 us, and with it on the wrong
// field they alternate by two lines, so uncorrected they alternate by one. It
// also found the HVS field bit always in step with the PV's field.
//
// So this clock times the arrival of the events itself. Averaged over a second
// or two, events that end an odd field come half a line (32 us) late against an
// even grid, and events that end an even field do not. The spread of wake-up
// times is of similar size but has no reason to follow field parity, so the
// median of each half separates them. Until that is settled (typically one to
// two seconds after a mode set) Field uses the guess that refresh 0 is even.
//
// This needs hardware confirmation. If Field were inverted the picture would
// still be right, since the HVS and not this clock picks the lines; only the
// field bit reported to the sender would be wrong, and constantly so.

const (
	clockWindow = 128  // events kept, about two seconds
	clockWarmup = 8    // events before the refresh period is measured, not assumed
	clockForget = 2048 // refreshes without an event after which older ones are dropped

	parityMinEvents = 64  // events needed before judging parity
	parityInterval  = 32  // events between judgements
	parityToLock    = 2   // judgements in a row to settle parity
	parityToFlip    = 4   // contrary judgements in a row to change a settled one
	paritySkew      = 0.5 // lines by which events ending an odd field are late
	paritySkewSlack = 0.25
)

type refreshEvent struct {
	n     int64   // refresh that starts at this event
	at    float64 // when it reached us, ns
	stamp float64 // the kernel's timestamp, ns; for diagnosis only
}

// parityReport describes the last judgement about which field is showing.
type parityReport struct {
	settled   bool    // measured, no longer a guess
	changes   int     // times a settled parity was overturned
	judged    int     // judgements made
	undecided int     // judgements in a row that could not tell
	skew      float64 // lines; near +0.5 or -0.5 when it can tell
	stampSkew float64 // the same for kernel timestamps, for diagnosis
}

// rasterClock turns refresh events into a Raster at any moment. It fits a line
// through recent events, so late, missed and miscounted events hardly disturb
// it, and it keeps going on its own when events stop. Not safe for concurrent
// use. Times are durations on one monotonic clock of the caller's choosing.
type rasterClock struct {
	preset  Preset
	nominal float64 // ns per refresh, from the modeline
	lines   int
	perLine float64 // ns per raster line

	origin time.Duration // subtracted from all times to keep floats exact
	events []refreshEvent
	base   int64 // refresh number that is Seq 0
	last   int64 // newest refresh reported or seen; Raster never goes back

	ref    int64   // refresh that starts at anchor
	anchor float64 // ns
	period float64 // ns

	missed   int64
	observed int64

	phase                int64 // Field = (n + phase) & 1; 0 until measured, see above
	parity               parityReport
	sinceJudged, voteRun int
	vote                 int64
	slopes, evens, odds  []float64
}

func newRasterClock(p Preset) *rasterClock {
	nominal := float64(time.Second) / p.Modeline.FieldRate()
	linesExact := float64(p.Modeline.VTotal)
	if p.interlaced() {
		linesExact /= 2
	}
	return &rasterClock{
		preset:  p,
		nominal: nominal,
		period:  nominal,
		lines:   p.lines(),
		perLine: nominal / linesExact,
	}
}

func (c *rasterClock) running() bool { return len(c.events) > 0 }

// refreshStart is when refresh n starts.
func (c *rasterClock) refreshStart(n int64) float64 {
	return c.anchor + float64(n-c.ref)*c.period
}

// observe takes one refresh event: when it reached us and the kernel's
// timestamp. It returns the refresh that has started, and false if an earlier
// event already announced that one.
func (c *rasterClock) observe(at, stamp time.Duration) (n int64, isNew bool) {
	if !c.running() {
		c.origin = at
		c.push(refreshEvent{stamp: float64(stamp - at)})
		return 0, true
	}
	e := refreshEvent{at: float64(at - c.origin), stamp: float64(stamp - c.origin)}
	prev := c.events[len(c.events)-1]

	// Going by arrival, an event more than half a refresh late would look like
	// the next one. Timestamps do not have that problem: they are taken in the
	// interrupt, and are off by the blanking time at worst, a sixth of a
	// refresh. An event cannot arrive before it happens, though, so arrival sets
	// the upper limit, and it has to do when a timestamp makes no sense.
	e.n = c.ref + int64(math.Round((e.at-c.anchor)/c.period))
	if c.sensible(prev) && c.sensible(e) && e.stamp >= prev.stamp {
		e.n = min(e.n, prev.n+int64(math.Round((e.stamp-prev.stamp)/c.period)))
	}
	if e.n <= prev.n {
		return prev.n, false
	}
	c.missed += e.n - prev.n - 1
	if e.n-prev.n > clockForget {
		// Across a long gap even a tiny error in the period adds up to many
		// lines, so older events would pull the fit away from the beam.
		c.events = c.events[:0]
	}
	c.push(e)
	return e.n, true
}

// sensible reports whether e's timestamp could be right: not missing, and not
// in the future beyond the blanking time that the kernel adds.
func (c *rasterClock) sensible(e refreshEvent) bool {
	return e.stamp < e.at+c.period/2 && e.stamp+float64(c.origin) > 0
}

func (c *rasterClock) push(e refreshEvent) {
	if len(c.events) == clockWindow {
		copy(c.events, c.events[1:])
		c.events = c.events[:clockWindow-1]
	}
	c.events = append(c.events, e)
	c.observed++
	c.last = max(c.last, e.n)
	c.fit()
	if c.preset.interlaced() {
		c.judgeParity()
	}
}

// fit finds the refresh period and phase from recent events.
func (c *rasterClock) fit() {
	newest := c.events[len(c.events)-1]
	c.ref = newest.n
	if len(c.events) >= clockWarmup {
		// The median slope between events half a window apart shrugs off late
		// events. An even distance keeps the unequal fields out of it.
		half := len(c.events) / 2 &^ 1
		c.slopes = c.slopes[:0]
		for i := half; i < len(c.events); i++ {
			a, b := c.events[i-half], c.events[i]
			c.slopes = append(c.slopes, (b.at-a.at)/float64(b.n-a.n))
		}
		c.period = min(max(median(c.slopes), c.nominal*0.9), c.nominal*1.1)
	}
	// An event can reach us late but never early, so the earliest one, relative
	// to the period, is the closest to the truth.
	c.anchor = math.Inf(1)
	for _, e := range c.events {
		c.anchor = min(c.anchor, e.at-float64(e.n-c.ref)*c.period)
	}
}

func (c *rasterClock) judgeParity() {
	c.sinceJudged++
	if len(c.events) < parityMinEvents || c.sinceJudged < parityInterval {
		return
	}
	c.sinceJudged = 0
	c.parity.judged++
	c.parity.skew = c.skew(func(e refreshEvent) float64 { return e.at })
	c.parity.stampSkew = c.skew(func(e refreshEvent) float64 { return e.stamp })

	if math.Abs(math.Abs(c.parity.skew)-paritySkew) > paritySkewSlack {
		c.parity.undecided++
		c.voteRun = 0
		return
	}
	c.parity.undecided = 0
	// Late events end an odd field, so they start an even one (field 0).
	vote := int64(0) // even-numbered refreshes are field 0
	if c.parity.skew > 0 {
		vote = 1 // odd-numbered refreshes are field 0
	}
	if vote != c.vote {
		c.vote, c.voteRun = vote, 0
	}
	c.voteRun++
	switch {
	case !c.parity.settled && c.voteRun >= parityToLock:
		c.parity.settled = true
		c.phase = vote
	case c.parity.settled && vote != c.phase && c.voteRun >= parityToFlip:
		c.parity.changes++
		c.phase = vote
	}
}

// skew is how much later, in lines, odd-numbered events come than even-numbered
// ones, against an even grid.
func (c *rasterClock) skew(at func(refreshEvent) float64) float64 {
	c.evens, c.odds = c.evens[:0], c.odds[:0]
	for _, e := range c.events {
		r := at(e) - float64(e.n-c.ref)*c.period
		if e.n&1 == 0 {
			c.evens = append(c.evens, r)
		} else {
			c.odds = append(c.odds, r)
		}
	}
	if len(c.evens) < parityMinEvents/4 || len(c.odds) < parityMinEvents/4 {
		return 0
	}
	return (median(c.odds) - median(c.evens)) / c.perLine
}

// at is the refresh running at t.
func (c *rasterClock) at(t float64) int64 {
	return c.ref + int64(math.Floor((t-c.anchor)/c.period))
}

// raster is where the beam is at now.
func (c *rasterClock) raster(now time.Duration) Raster {
	r := Raster{Lines: c.lines}
	if !c.running() {
		return r
	}
	t := float64(now - c.origin)
	n, line := c.at(t), 0
	if n >= c.last {
		into := (t - c.refreshStart(n)) / c.period
		line = min(max(int(into*float64(c.lines)), 0), c.lines-1)
	} else {
		n = c.last // the estimate moved back a little; the beam did not
	}
	c.last = n
	r.Line = line
	r.Seq = uint64(n - c.base)
	if c.preset.interlaced() {
		r.Field = uint8((n + c.phase) & 1)
	}
	return r
}

// restart makes the current refresh Seq 0 and keeps everything learned.
func (c *rasterClock) restart(now time.Duration) {
	c.raster(now)
	c.base = c.last
}

func median(v []float64) float64 {
	slices.Sort(v)
	mid := len(v) / 2
	if len(v)%2 == 1 {
		return v[mid]
	}
	return (v[mid-1] + v[mid]) / 2
}
