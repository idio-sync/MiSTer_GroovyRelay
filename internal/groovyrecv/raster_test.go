package groovyrecv

import (
	"fmt"
	"math"
	"math/rand"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
)

// ---- copies of the relay's timing code ----
//
// From internal/dataplane (plane.go, fieldparity.go), where they are
// unexported. The simulation below is only worth something while these match.

func rasterLinePeriod(ml groovy.Modeline) time.Duration {
	return time.Duration(float64(ml.HTotal) / (ml.PClock * 1_000_000) * float64(time.Second))
}

func fieldPeriod(ml groovy.Modeline) time.Duration {
	px := uint64(ml.HTotal) * uint64(ml.VTotal)
	if ml.Interlaced() {
		px /= 2
	}
	return time.Duration(px * 1_000_000_000 / uint64(ml.PClock*1_000_000))
}

func rasterCorrection(ack groovy.ACK, ml groovy.Modeline, linePeriod, fieldPeriod time.Duration, lastEcho uint32) (time.Duration, bool) {
	if linePeriod <= 0 || ack.FrameEcho == 0 || ack.FrameEcho == lastEcho || ml.VTotal == 0 {
		return 0, false
	}
	vCount1 := (uint64(ack.FrameEcho-1) * uint64(ml.VTotal)) + uint64(ack.VCountEcho)
	vCount2 := (uint64(ack.FPGAFrame) * uint64(ml.VTotal)) + uint64(ack.FPGAVCount)
	if ml.Interlaced() {
		vCount1 >>= 1
		vCount2 >>= 1
	}
	diffLines := int64(vCount1) - int64(vCount2)
	diffLines /= 2
	correction := time.Duration(diffLines) * linePeriod
	if correction > fieldPeriod/2 {
		correction = fieldPeriod / 2
	}
	if correction < -fieldPeriod/2 {
		correction = -fieldPeriod / 2
	}
	return correction, true
}

// parity is fieldParityTracker reduced to its lock and slip decisions.
type parity struct {
	stable, candidate int
	run, slips        int
	flutter           int // ACKs contradicting the locked relation
}

func (p *parity) observe(sent, vgaF1 uint8) {
	rel := int(sent ^ vgaF1)
	if rel == p.stable {
		p.candidate, p.run = -1, 0
		return
	}
	if p.stable >= 0 {
		p.flutter++
	}
	if rel != p.candidate {
		p.candidate, p.run = rel, 0
	}
	if p.run++; p.run < 30 {
		return
	}
	if p.stable >= 0 {
		p.slips++
	}
	p.stable, p.candidate, p.run = rel, -1, 0
}

// ---- simulation ----

// castSim couples the relay's field clock to the engine and a display running
// at its own rate. Time is virtual.
type castSim struct {
	*rig
	ml              groovy.Modeline
	line, period    time.Duration
	refresh         float64 // display refresh, ns
	displayOrigin   time.Time
	latency, jitter time.Duration // jitter is added in both directions
	activeStart     int
	rng             *rand.Rand

	slot, next time.Time // relay's fieldClock
	frame      uint32
	field      uint8
	lastEcho   uint32
	parity     parity

	// Range of header arrivals, in lines from the start of the picture.
	early, late int

	// Filled in per field.
	correction time.Duration
	ack        groovy.ACK
}

// limit is how large a correction may get once settled. The relay applies half
// of what it measures, so its own error stays below the jitter and a
// measurement below twice that; three lines are for the rate difference and
// for rounding.
func (s *castSim) limit() time.Duration { return s.jitter + 3*s.line }

// newCastSim starts a cast; the display runs faster than the sender's
// modeline by the given fraction.
func newCastSim(t *testing.T, ml groovy.Modeline, faster float64, phase float64) *castSim {
	s := &castSim{
		rig: newRig(t), ml: ml, line: rasterLinePeriod(ml), period: fieldPeriod(ml),
		latency: 700 * time.Microsecond, jitter: 500 * time.Microsecond, activeStart: 22,
		rng: rand.New(rand.NewSource(1)), parity: parity{stable: -1, candidate: -1},
	}
	if !ml.Interlaced() {
		s.activeStart = 23
	}
	s.refresh = float64(s.period) / (1 + faster)
	s.slot = s.now
	s.displayOrigin = s.now.Add(-time.Duration((1000 + phase) * s.refresh)) // up for a while
	s.open(groovy.LZ4ModeOff, ml)
	return s
}

func (s *castSim) displayAt(now time.Time) {
	pos := float64(now.Sub(s.displayOrigin)) / s.refresh
	seq, frac := math.Modf(pos)
	lines, whole := float64(s.ml.VTotal), int(s.ml.VTotal)
	if s.ml.Interlaced() {
		lines, whole = lines/2, whole/2
	}
	s.status = Status{Seq: uint64(seq), Line: min(int(frac*lines), whole-1), Lines: whole, ActiveStart: s.activeStart, VideoReady: true}
	if s.ml.Interlaced() {
		s.status.RasterField = uint8(uint64(seq) & 1)
	}
}

func (s *castSim) wire() time.Duration {
	return s.latency + time.Duration((2*s.rng.Float64()-1)*float64(s.jitter))
}

// tick sends one field and applies the correction from its ACK, as the relay's
// tick loop does.
func (s *castSim) tick() {
	s.frame++
	s.now = s.slot.Add(s.wire())
	s.displayAt(s.now)
	s.replies = nil
	s.send(groovy.BuildBlitHeader(groovy.BlitOpts{Frame: s.frame, Field: s.field, Duplicate: true}))
	s.next = s.slot.Add(s.period)
	s.correction = 0
	if len(s.replies) == 1 {
		s.ack, _ = groovy.ParseACK(s.replies[0].data)
		if c, ok := rasterCorrection(s.ack, s.ml, s.line, s.period, s.lastEcho); ok {
			s.correction, s.lastEcho = c, s.ack.FrameEcho
			s.next = s.next.Add(c)
		}
		if s.ml.Interlaced() {
			s.parity.observe(s.field, uint8(s.ack.Status>>5&1))
		}
	}
	if s.ml.Interlaced() {
		s.field ^= 1
	}
	s.slot = s.next
}

// lead is how many whole refreshes FPGAFrame is away from where the sender
// expects it, FrameEcho-1.
func (s *castSim) lead() int32 { return int32(s.ack.FPGAFrame - (s.ack.FrameEcho - 1)) }

func abs[T time.Duration | int32](v T) T {
	if v < 0 {
		return -v
	}
	return v
}

// settled runs n fields and fails if any is out of step.
func (s *castSim) settled(t *testing.T, n int, limit time.Duration) {
	t.Helper()
	var worst time.Duration
	s.early, s.late = math.MaxInt, math.MinInt
	for i := 0; i < n; i++ {
		s.tick()
		at := s.status.Line - s.activeStart
		s.early, s.late = min(s.early, at), max(s.late, at)
		worst = max(worst, abs(s.correction))
		// -1 is the last lines of the refresh before: a field that came a
		// moment early.
		if s.lead() < -1 || s.lead() > 0 {
			t.Fatalf("field %d: FPGAFrame %d for echo %d", i, s.ack.FPGAFrame, s.ack.FrameEcho)
		}
	}
	if worst > limit {
		t.Errorf("correction reached %v, want at most %v", worst, limit)
	}
}

// TestCast_FollowsDisplay runs ten minutes of casting to displays 0.1% fast,
// 0.1% slow and nearly exact, on a quiet and on a busy network. The relay must
// settle, stay there, and see a steady field relation.
func TestCast_FollowsDisplay(t *testing.T) {
	for name, ml := range map[string]groovy.Modeline{"480i": groovy.NTSC480i60, "240p": groovy.NTSC240p60} {
		for _, faster := range []float64{0.001, -0.001, 0.00002, -0.00002, 0} {
			for _, phase := range []float64{0, 0.08, 0.3, 0.58, 0.97} {
				for _, jitter := range []time.Duration{0, 30 * time.Microsecond, 500 * time.Microsecond} {
					t.Run(fmt.Sprintf("%s/%+.3f%%/phase %.2f/jitter %v", name, faster*100, phase, jitter), func(t *testing.T) {
						t.Parallel()
						s := newCastSim(t, ml, faster, phase)
						s.jitter = jitter
						for i := 0; i < 60; i++ {
							s.tick()
							if abs(s.correction) > s.period/2 || s.lead() < -1 || s.lead() > 0 {
								t.Fatalf("start: correction %v, FPGAFrame %d for echo %d", s.correction, s.ack.FPGAFrame, s.ack.FrameEcho)
							}
						}
						offset, start := s.e.clock.offset, s.status.Seq
						first := s.frame
						s.parity.flutter = 0
						s.settled(t, 36000, s.limit())
						if s.e.clock.offset != offset {
							t.Errorf("numbering moved by %d during a steady cast", int32(s.e.clock.offset-offset))
						}
						// The sender ran at the display's rate, not its own.
						if d := int64(s.status.Seq-start) - int64(s.frame-first); d != 0 {
							t.Errorf("sender gained %d refreshes on the display", -d)
						}
						if ml.Interlaced() && s.parity.stable < 0 {
							t.Error("field relation never locked")
						}
						if s.parity.slips != 0 || s.parity.flutter != 0 {
							t.Errorf("%d field slips, %d flutters", s.parity.slips, s.parity.flutter)
						}
						// Header N belongs at the start of the picture.
						if s.early < -s.activeStart+2 || s.late > s.activeStart {
							t.Errorf("headers arrived %d..%d lines from the picture start", s.early, s.late)
						}
						if phase == 0 {
							t.Logf("headers arrived %d..%d lines from the picture start", s.early, s.late)
						}
					})
				}
			}
		}
	}
}

// TestCast_SenderStalls checks that the relay gets back in step after a pause
// in its ticks, does not stay at the correction limit, and keeps the field
// relation.
func TestCast_SenderStalls(t *testing.T) {
	for _, ml := range []groovy.Modeline{groovy.NTSC480i60, groovy.NTSC240p60} {
		for _, missed := range []int{1, 2, 3, 4, 5, 8, 29, 31, 500} {
			t.Run(fmt.Sprintf("%d lines/%d fields", ml.VTotal, missed), func(t *testing.T) {
				s := newCastSim(t, ml, 0.001, 0.2)
				for i := 0; i < 200; i++ {
					s.tick()
				}
				relation := s.parity.stable
				// The relay does not number the ticks it missed.
				s.slot = s.slot.Add(time.Duration(missed) * s.period)
				limited := 0
				for i := 0; i < 40; i++ {
					s.tick()
					if abs(s.correction) >= s.period/2 {
						limited++
					}
				}
				if limited > reanchorAfter+1 {
					t.Errorf("correction at its limit for %d fields", limited)
				}
				s.settled(t, 1000, s.limit())
				if s.parity.stable != relation {
					t.Error("field relation changed")
				}
			})
		}
	}
}

// TestCast_LateBatch delays the receiver, not the sender: a few headers wait
// in the socket and are handled at once. The numbering must not move.
func TestCast_LateBatch(t *testing.T) {
	s := newCastSim(t, groovy.NTSC480i60, 0, 0.2)
	for i := 0; i < 200; i++ {
		s.tick()
	}
	offset := s.e.clock.offset
	s.displayAt(s.slot.Add(3 * s.period))
	for i := uint32(1); i <= 4; i++ {
		s.send(groovy.BuildBlitHeader(groovy.BlitOpts{Frame: s.frame + i, Duplicate: true}))
	}
	if s.e.clock.offset != offset {
		t.Error("numbering moved")
	}
}

// TestCast_Jumps covers changes of numbering on either side.
func TestCast_Jumps(t *testing.T) {
	for name, jump := range map[string]func(*castSim){
		"numbering restarts":  func(s *castSim) { s.frame = 0 },
		"numbering jumps":     func(s *castSim) { s.frame += 100000 },
		"display count reset": func(s *castSim) { s.displayOrigin = s.slot.Add(-time.Duration(2.6 * s.refresh)) },
		"new mode": func(s *castSim) {
			s.send(groovy.BuildSwitchres(s.ml))
			s.frame = 0
			s.displayOrigin = s.slot.Add(-time.Duration(0.4 * s.refresh))
		},
	} {
		for _, ml := range []groovy.Modeline{groovy.NTSC480i60, groovy.NTSC240p60} {
			t.Run(fmt.Sprintf("%s/%d lines", name, ml.VTotal), func(t *testing.T) {
				s := newCastSim(t, ml, -0.001, 0.6)
				for i := 0; i < 500; i++ {
					s.tick()
				}
				jump(s)
				s.lastEcho = 0
				for i := 0; i < 40; i++ {
					s.tick()
				}
				s.settled(t, 1000, s.limit())
			})
		}
	}
}

// ---- conversion ----

func TestFrameClock_Units(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ml     groovy.Modeline
		line   int
		lines  int
		field  uint8
		vcount uint16
		start  int
		before bool // position still in the refresh before
	}{
		{"240p top", groovy.NTSC240p60, 0, 263, 0, 0, 0, false},
		{"240p", groovy.NTSC240p60, 100, 263, 0, 100, 0, false},
		{"240p end", groovy.NTSC240p60, 262, 263, 0, 262, 0, false},
		{"480i even", groovy.NTSC480i60, 100, 262, 0, 200, 0, false},
		{"480i odd", groovy.NTSC480i60, 100, 262, 1, 201, 0, false},
		{"480i even end", groovy.NTSC480i60, 261, 262, 0, 522, 0, false},
		{"480i odd end", groovy.NTSC480i60, 261, 262, 1, 523, 0, false},
		{"sender has fewer lines", groovy.Modeline{VTotal: 200}, 131, 263, 0, 99, 0, false},
		{"line out of range", groovy.NTSC240p60, 400, 263, 0, 262, 0, false},
		{"display not running", groovy.NTSC240p60, 5, 0, 0, 0, 0, false},
		{"240p blanking", groovy.NTSC240p60, 0, 263, 0, 240, 23, true},
		{"240p last blanking line", groovy.NTSC240p60, 22, 263, 0, 262, 23, true},
		{"240p picture", groovy.NTSC240p60, 23, 263, 0, 0, 23, false},
		{"240p last line", groovy.NTSC240p60, 262, 263, 0, 239, 23, false},
		// RasterField is the coming field's; vcount still counts the old one's.
		{"480i blanking before even", groovy.NTSC480i60, 0, 262, 0, 481, 22, true},
		{"480i blanking before odd", groovy.NTSC480i60, 0, 262, 1, 482, 22, true},
		{"480i last blanking before even", groovy.NTSC480i60, 21, 262, 0, 523, 22, true},
		{"480i last blanking before odd", groovy.NTSC480i60, 21, 262, 1, 524, 22, true},
		{"480i even picture", groovy.NTSC480i60, 22, 262, 0, 0, 22, false},
		{"480i odd picture", groovy.NTSC480i60, 22, 262, 1, 1, 22, false},
	} {
		c := newFrameClock(tc.ml.Interlaced(), tc.ml.VTotal)
		st := Status{Seq: 50, Line: tc.line, Lines: tc.lines, ActiveStart: tc.start, RasterField: tc.field, VideoReady: true}
		if _, got := c.observe(10, 0, st); got != tc.vcount {
			t.Errorf("%s: FPGAVCount = %d, want %d", tc.name, got, tc.vcount)
		}
		if refresh, _ := c.beam(st); (refresh == 49) != tc.before {
			t.Errorf("%s: position in refresh %d, display in 50", tc.name, refresh)
		}
	}
}

// The position must only ever go forward, by about one line per line, across the
// start of the picture, the start of the refresh, and both kinds of field,
// also when the sender's modeline has another number of lines.
func TestFrameClock_PositionIsMonotonic(t *testing.T) {
	for _, interlaced := range []bool{false, true} {
		for _, vTotal := range []int{263, 262, 264, 200, 525, 524, 625} {
			for _, start := range []int{0, 1, 22, 23, 261} {
				lines, unitsPerLine := 263, 1
				if interlaced {
					lines, unitsPerLine = 262, 2
				}
				c := newFrameClock(interlaced, uint16(vTotal))
				// Scaled size of a line, plus the half line that rounding
				// Lines down hides at the end of a field, plus rounding.
				most := int64((unitsPerLine+1)*2*vTotal/(lines*unitsPerLine) + 1)
				last, begin := int64(-1), int64(0)
				for seq := uint64(1000); seq < 1006; seq++ {
					for line := 0; line < lines; line++ {
						st := Status{Seq: seq, Line: line, Lines: lines, ActiveStart: start, VideoReady: true}
						if interlaced {
							st.RasterField = uint8(seq & 1)
						}
						refresh, v := c.beam(st)
						if v < 0 || v >= vTotal {
							t.Fatalf("vcount %d outside 0..%d", v, vTotal-1)
						}
						pos := int64(refresh)*int64(vTotal) + int64(v)
						if last >= 0 && (pos < last || pos-last > most) {
							t.Fatalf("interlaced %v, VTotal %d, start %d: position went from %d to %d at %d/%d",
								interlaced, vTotal, start, last, pos, seq, line)
						}
						if last < 0 {
							begin = pos
						}
						last = pos
						if line == start && (refresh != uint32(seq) || v > int(st.RasterField)) {
							t.Fatalf("picture starts at %d/%d, want %d/%d", refresh, v, seq, st.RasterField)
						}
					}
				}
				if got, want := last-begin, int64(6*vTotal); got < want-most || got > want+most {
					t.Errorf("6 refreshes moved the position by %d, want about %d", got, want)
				}
			}
		}
	}
}

func TestFrameClock_FirstFieldAnchorsNearest(t *testing.T) {
	for _, tc := range []struct {
		frame uint32
		vsync uint16
		line  int
		want  uint32 // FPGAFrame
	}{
		{100, 0, 0, 99},
		{100, 0, 130, 99},   // a little late
		{100, 0, 133, 98},   // rather early for the next refresh
		{100, 0, 262, 98},   // just before it
		{100, 131, 131, 99}, // upstream's sender aims mid-screen at first
		{100, 262, 1, 100},
		{1, 0, 10, 0},
	} {
		c := newFrameClock(false, 263)
		got, v := c.observe(tc.frame, tc.vsync, Status{Seq: 7, Line: tc.line, Lines: 263, VideoReady: true})
		if got != tc.want || int(v) != tc.line {
			t.Errorf("%+v: got %d/%d", tc, got, v)
		}
	}
	// Frame 1 late in a refresh would be refresh -1.
	c := newFrameClock(false, 263)
	if got, v := c.observe(1, 0, Status{Seq: 7, Line: 200, Lines: 263, VideoReady: true}); got != 0 || v != 0 {
		t.Errorf("first field: got %d/%d, want 0/0", got, v)
	}
	if got, v := c.observe(2, 0, Status{Seq: 8, Line: 200, Lines: 263, VideoReady: true}); got != 0 || v != 200 {
		t.Errorf("second field: got %d/%d, want 0/200", got, v)
	}
}

// Without a picture there is no clock to follow: the sender is told it is in
// step and runs at its own rate.
func TestFrameClock_NeutralWhileNotReady(t *testing.T) {
	c := newFrameClock(true, 525)
	for f := uint32(1); f < 5; f++ {
		if got, v := c.observe(f, 40, Status{Seq: 9, Line: 100, Lines: 262}); got != f-1 || v != 40 {
			t.Errorf("frame %d: got %d/%d", f, got, v)
		}
	}
	if got, _ := c.position(Status{Seq: 9, Lines: 262}); got != 0 {
		t.Errorf("position = %d", got)
	}
}

func TestGetStatus_ReportsPosition(t *testing.T) {
	r := newRig(t)
	r.open(0, groovy.NTSC240p60)
	r.status = Status{Seq: 500, Line: 3, Lines: 263, VideoReady: true}
	r.send(groovy.BuildBlitHeader(groovy.BlitOpts{Frame: 40, Duplicate: true}))
	r.status.Seq, r.status.Line = 510, 60
	r.send(groovy.BuildGetStatus())
	a := r.replies[1].ack(t)
	if a.FrameEcho != 0 || a.FPGAFrame != 49 || a.FPGAVCount != 60 {
		t.Errorf("ack = %+v", a)
	}
}
