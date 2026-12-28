package render

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

// beam is the true raster that a rasterClock is trying to follow.
type beam struct {
	preset  Preset
	start   time.Duration // when refresh 0 starts
	lineDur float64       // ns
	first   uint8         // field of refresh 0
}

func newBeam(p Preset, first uint8, speed float64) beam {
	return beam{preset: p, start: 5 * time.Hour, first: first,
		lineDur: float64(p.Modeline.HTotal) / p.Modeline.PClock * 1000 / speed}
}

func (b beam) field(n int64) uint8 {
	if !b.preset.interlaced() {
		return 0
	}
	return uint8(n+int64(b.first)) & 1
}

// at is when refresh n starts: an even field is 262 lines long, an odd one 263.
func (b beam) at(n int64) time.Duration {
	lines := float64(n) * float64(b.preset.Modeline.VTotal)
	if b.preset.interlaced() {
		lines = float64(n/2) * 525
		if n%2 == 1 {
			lines += 262 + float64(b.first)
		}
	}
	return b.start + time.Duration(lines*b.lineDur)
}

// stamp618 is the timestamp rpi-6.18.y gives refresh n: the end of the blanking,
// with the longer field evened out.
func (b beam) stamp618(n int64) time.Duration {
	m := b.preset.Modeline
	lines := float64(m.VTotal - m.VActive)
	if b.preset.interlaced() && b.field(n) == 0 {
		lines -= 0.5
	}
	return b.at(n) + time.Duration(lines*b.lineDur)
}

// stamp612 is the pinned 6.12's timestamp. It drops the blanking time when the
// interrupt is served a few microseconds late, and shifts half a line on fields
// that oddShift picks, which has nothing to do with which field it is.
func (b beam) stamp612(n int64, oddShift bool, r *rand.Rand) time.Duration {
	m := b.preset.Modeline
	lines := float64(m.VTotal - m.VActive)
	if r.IntN(3) == 0 {
		lines = 0
	} else if b.preset.interlaced() && (n&1 == 1) == oddShift {
		lines -= 0.5
	}
	return b.at(n) + time.Duration(lines*b.lineDur)
}

// jitter is how late a wake-up is: usually tens of microseconds, sometimes much more.
func jitter(r *rand.Rand) time.Duration {
	d := 15 + r.ExpFloat64()*25
	if r.IntN(40) == 0 {
		d += r.Float64() * 7000
	}
	return time.Duration(d * float64(time.Microsecond))
}

func checkRaster(t *testing.T, c *rasterClock, b beam, n int64, wantField bool) {
	t.Helper()
	for _, frac := range []float64{0.1, 0.5, 0.9} {
		from, to := b.at(n), b.at(n+1)
		r := c.raster(from + time.Duration(frac*float64(to-from)))
		if r.Seq != uint64(n) {
			t.Fatalf("refresh %d at %.1f: Seq %d", n, frac, r.Seq)
		}
		if want := frac * float64(r.Lines); math.Abs(float64(r.Line)-want) > 6 {
			t.Fatalf("refresh %d at %.1f: line %d, want about %.0f", n, frac, r.Line, want)
		}
		if wantField && r.Field != b.field(n) {
			t.Fatalf("refresh %d: field %d, want %d", n, r.Field, b.field(n))
		}
	}
}

// stamps are the kinds of timestamp the clock has to cope with.
var stamps = map[string]func(b beam, n int64, r *rand.Rand) time.Duration{
	"6.12 even": func(b beam, n int64, r *rand.Rand) time.Duration { return b.stamp612(n, false, r) },
	"6.12 odd":  func(b beam, n int64, r *rand.Rand) time.Duration { return b.stamp612(n, true, r) },
	"6.18":      func(b beam, n int64, _ *rand.Rand) time.Duration { return b.stamp618(n) },
	"none":      func(beam, int64, *rand.Rand) time.Duration { return 0 },
}

func TestClockFollowsTheBeam(t *testing.T) {
	for _, p := range []Preset{Preset480i, Preset240p} {
		for kind, stamp := range stamps {
			for _, first := range []uint8{0, 1} {
				for _, speed := range []float64{1, 0.98, 1.02} {
					r := rand.New(rand.NewPCG(1, uint64(first)))
					b := newBeam(p, first, speed)
					c := newRasterClock(p)
					for n := int64(0); n < 1000; n++ {
						if n > 20 && r.IntN(10) == 0 {
							continue // missed event
						}
						c.observe(b.at(n)+jitter(r), stamp(b, n, r))
						if n > 200 {
							checkRaster(t, c, b, n, true)
						}
					}
					if p.interlaced() != c.parity.settled || c.parity.changes != 0 {
						t.Errorf("%s, stamps %s, first %d, speed %v: parity %+v", p.Name, kind, first, speed, c.parity)
					}
				}
			}
		}
	}
}

// Events can be read many refreshes late. The timestamp tells which refresh
// they belong to.
func TestClockNumbersLateEvents(t *testing.T) {
	for kind, stamp := range stamps {
		if kind == "none" {
			continue
		}
		b := newBeam(Preset480i, 0, 1.01)
		c := newRasterClock(Preset480i)
		r := rand.New(rand.NewPCG(7, 7))
		for n := int64(0); n < 200; n++ {
			c.observe(b.at(n)+jitter(r), stamp(b, n, r))
		}
		// 200 to 204 are all read 9 ms after 204 started.
		read := b.at(204) + 9*time.Millisecond
		for n := int64(200); n < 205; n++ {
			st := stamp(b, n, r)
			if got, isNew := c.observe(read, st); got != n || !isNew {
				t.Fatalf("stamps %s: event %d taken for %d, new %v", kind, n, got, isNew)
			}
			if got, isNew := c.observe(read, st); got != n || isNew {
				t.Fatalf("stamps %s: second event for %d taken for %d, new %v", kind, n, got, isNew)
			}
		}
		checkRaster(t, c, b, 205, true)
		// Then nothing for two minutes.
		for n := int64(7400); n < 7600; n++ {
			if got, _ := c.observe(b.at(n)+jitter(r), stamp(b, n, r)); got != n {
				t.Fatalf("stamps %s: after a gap, event %d taken for %d", kind, n, got)
			}
			if n > 7410 {
				checkRaster(t, c, b, n, true)
			}
		}
	}
}

func TestClockLines(t *testing.T) {
	for _, p := range []Preset{Preset480i, Preset240p} {
		c := newRasterClock(p)
		if r := c.raster(time.Hour); r != (Raster{Lines: p.lines()}) {
			t.Errorf("%s: before any event: %+v", p.Name, r)
		}
		c.observe(time.Hour, time.Hour)
		var top int
		for us := 0; us < 100_000; us += 7 {
			r := c.raster(time.Hour + time.Duration(us)*time.Microsecond)
			if r.Lines != p.lines() || r.Line < 0 || r.Line >= r.Lines {
				t.Fatalf("%s: %+v", p.Name, r)
			}
			top = max(top, r.Line)
		}
		if top != p.lines()-1 {
			t.Errorf("%s: last line seen is %d", p.Name, top)
		}
	}
}

func TestClockKeepsGoingWithoutEvents(t *testing.T) {
	b := newBeam(Preset480i, 0, 1.01)
	c := newRasterClock(Preset480i)
	r := rand.New(rand.NewPCG(2, 2))
	for n := int64(0); n < 300; n++ {
		c.observe(b.at(n)+jitter(r), b.stamp612(n, true, r))
	}
	for n := int64(300); n < 900; n++ {
		checkRaster(t, c, b, n, true)
	}
	c.observe(b.at(900)+jitter(r), b.stamp612(900, true, r))
	checkRaster(t, c, b, 900, true)
}

func TestClockNeverGoesBack(t *testing.T) {
	b := newBeam(Preset240p, 0, 0.99)
	c := newRasterClock(Preset240p)
	r := rand.New(rand.NewPCG(3, 3))
	var last Raster
	for n := int64(0); n < 500; n++ {
		from := b.at(n)
		if r.IntN(5) != 0 {
			c.observe(from+jitter(r), b.stamp618(n))
		}
		for us := 100; us < 16000; us += 500 {
			got := c.raster(from + time.Duration(us)*time.Microsecond)
			if got.Seq < last.Seq {
				t.Fatalf("refresh %d: %+v after %+v", n, got, last)
			}
			last = got
		}
	}
}

func TestClockRestart(t *testing.T) {
	b := newBeam(Preset480i, 1, 1)
	c := newRasterClock(Preset480i)
	for n := int64(0); n < 301; n++ {
		c.observe(b.at(n), b.stamp618(n))
	}
	c.restart(b.at(300) + 5*time.Millisecond)
	for n := int64(301); n < 310; n++ {
		c.observe(b.at(n), b.stamp618(n))
		r := c.raster(b.at(n) + time.Millisecond)
		if r.Seq != uint64(n-300) || r.Field != b.field(n) {
			t.Fatalf("refresh %d after restart at 300: %+v", n, r)
		}
	}
}

// If the fields turn out to be the same length there is nothing to go by, and
// the clock must say so rather than pick one at random.
func TestClockAdmitsUnknownParity(t *testing.T) {
	c := newRasterClock(Preset480i)
	r := rand.New(rand.NewPCG(5, 5))
	period := Preset480i.Modeline.FieldRate()
	for n := 0; n < 2000; n++ {
		at := time.Hour + time.Duration(float64(n)/period*float64(time.Second))
		c.observe(at+jitter(r), at)
		if got := c.raster(at + 2*time.Millisecond); got.Field != uint8(n)&1 {
			t.Fatalf("refresh %d: field %d is not the guess that refresh 0 is even", n, got.Field)
		}
	}
	if c.parity.settled || c.parity.undecided < kmsGiveUpParity {
		t.Errorf("parity %+v", c.parity)
	}
}

func BenchmarkClockObserve(b *testing.B) {
	beam := newBeam(Preset480i, 0, 1)
	c := newRasterClock(Preset480i)
	r := rand.New(rand.NewPCG(6, 6))
	n := int64(0)
	for b.Loop() {
		c.observe(beam.at(n)+jitter(r), beam.stamp618(n))
		n++
	}
}
