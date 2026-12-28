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

func TestClockFollowsTheBeam(t *testing.T) {
	for _, p := range []Preset{Preset480i, Preset240p} {
		for _, first := range []uint8{0, 1} {
			for _, speed := range []float64{1, 0.98, 1.02} {
				r := rand.New(rand.NewPCG(1, uint64(first)))
				b := newBeam(p, first, speed)
				c := newRasterClock(p)
				for n := int64(0); n < 1000; n++ {
					if n > 20 && r.IntN(10) == 0 {
						continue // missed event
					}
					c.observe(uint64(5000+n), b.at(n)+jitter(r), 0)
					if n > 200 {
						checkRaster(t, c, b, n, true)
					}
				}
				if p.interlaced() != c.parity.settled || c.parity.changes != 0 {
					t.Errorf("%s first %d speed %v: parity %+v", p.Name, first, speed, c.parity)
				}
				if c.resyncs != 0 {
					t.Errorf("%s: %d needless count corrections", p.Name, c.resyncs)
				}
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
		c.observe(1, time.Hour, 0)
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
		c.observe(uint64(n), b.at(n)+jitter(r), 0)
	}
	for n := int64(300); n < 900; n++ {
		checkRaster(t, c, b, n, true)
	}
	c.observe(900, b.at(900)+jitter(r), 0)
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
			c.observe(uint64(n), from+jitter(r), 0)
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

func TestClockOverrulesAWrongCount(t *testing.T) {
	for _, off := range []int64{1, -1, 3} {
		b := newBeam(Preset480i, 0, 1)
		c := newRasterClock(Preset480i)
		r := rand.New(rand.NewPCG(4, 4))
		for n := int64(0); n < 600; n++ {
			count := 1000 + n
			if n >= 300 {
				count += off // the kernel miscounted at refresh 300
			}
			c.observe(uint64(count), b.at(n)+jitter(r), 0)
			if n > 200 && (n < 300 || n > 310) {
				checkRaster(t, c, b, n, true)
			}
		}
		if c.resyncs != 1 || c.parity.changes != 0 {
			t.Errorf("off by %d: %d corrections, parity %+v", off, c.resyncs, c.parity)
		}
	}
}

func TestClockRestart(t *testing.T) {
	b := newBeam(Preset480i, 1, 1)
	c := newRasterClock(Preset480i)
	for n := int64(0); n < 301; n++ {
		c.observe(uint64(n), b.at(n), 0)
	}
	c.restart(b.at(300) + 5*time.Millisecond)
	for n := int64(301); n < 310; n++ {
		c.observe(uint64(n), b.at(n), 0)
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
		c.observe(uint64(n), at+jitter(r), 0)
		if got := c.raster(at + 2*time.Millisecond); got.Field != uint8(n+1)&1 {
			t.Fatalf("refresh %d: field %d is not the even-field-first guess", n, got.Field)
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
		c.observe(uint64(n), beam.at(n)+jitter(r), 0)
		n++
	}
}
