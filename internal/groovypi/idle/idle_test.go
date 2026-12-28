package idle

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var sizes = []struct {
	name       string
	w, h       int
	interlaced bool
}{
	{"480i", 720, 480, true},
	{"240p", 720, 240, false},
}

// drawers returns every screen for a size, each as a function of refresh.
func drawers(w, h int, interlaced bool) map[string]func([]byte, uint64) {
	logo := NewLogo(w, h, interlaced)
	detail := "1920x1080p 30.00 Hz, pixel format 7 " + strings.Repeat("x", 90)
	return map[string]func([]byte, uint64){
		"logo": logo.Draw,
		"unsupported": func(d []byte, _ uint64) {
			DrawUnsupported(d, w, h, detail)
		},
		"fieldtest": func(d []byte, r uint64) { DrawFieldTest(d, w, h, r) },
	}
}

var refreshes = []uint64{0, 1, 2, 3, 59, 100, 247, 248, 249, 600, 3599, 1 << 20, 1<<40 + 7, ^uint64(0) - 1000, ^uint64(0)}

func TestDrawOverwritesAndIsDeterministic(t *testing.T) {
	for _, s := range sizes {
		for name, draw := range drawers(s.w, s.h, s.interlaced) {
			n := s.w * s.h * 3
			a := bytes.Repeat([]byte{0xAA}, n+5)
			b := bytes.Repeat([]byte{0x55}, n+5)
			for _, r := range refreshes {
				draw(a, r)
				draw(b, r)
				if !bytes.Equal(a[:n], b[:n]) {
					t.Fatalf("%s %s refresh %d: result depends on old contents", name, s.name, r)
				}
			}
			if !bytes.Equal(a[n:], bytes.Repeat([]byte{0xAA}, 5)) {
				t.Errorf("%s %s wrote past width*height*3", name, s.name)
			}
		}
	}
}

func TestShortBufferAndOddSizesDoNotPanic(t *testing.T) {
	for _, sz := range [][2]int{{0, 0}, {1, 1}, {40, 30}, {320, 200}, {720, 576}} {
		for _, draw := range drawers(sz[0], sz[1], true) {
			draw(make([]byte, sz[0]*sz[1]*3), 5)
			draw(make([]byte, 2), 5)
		}
	}
}

// bounds returns the box around all non-black pixels.
func bounds(d []byte, w, h int) image.Rectangle {
	r := image.Rectangle{Min: image.Pt(w, h)}
	for y := range h {
		for x := range w {
			i := (y*w + x) * 3
			if d[i]|d[i+1]|d[i+2] != 0 {
				r.Min.X, r.Min.Y = min(r.Min.X, x), min(r.Min.Y, y)
				r.Max.X, r.Max.Y = max(r.Max.X, x+1), max(r.Max.Y, y+1)
			}
		}
	}
	return r
}

// litOnlyIn reports whether something is lit, and nothing outside area. It
// compares whole stretches, as bounds is slow for thousands of pictures.
func litOnlyIn(d []byte, w, h int, area image.Rectangle) bool {
	black := make([]byte, w*3)
	dark := func(b []byte) bool { return bytes.Equal(b, black[:len(b)]) }
	lit := false
	for y := range h {
		row := d[y*w*3 : (y+1)*w*3]
		if dark(row) {
			continue
		}
		lit = true
		if y < area.Min.Y || y >= area.Max.Y || !dark(row[:area.Min.X*3]) || !dark(row[area.Max.X*3:]) {
			return false
		}
	}
	return lit
}

func TestEverythingStaysInsideSafeMargin(t *testing.T) {
	for _, s := range sizes {
		safe := image.Rect(s.w/20, s.h/20, s.w-s.w/20, s.h-s.h/20)
		for name, draw := range drawers(s.w, s.h, s.interlaced) {
			t.Run(s.name+" "+name, func(t *testing.T) {
				t.Parallel()
				d := make([]byte, s.w*s.h*3)
				step := uint64(1)
				if name != "logo" {
					step = 37
				}
				for r := uint64(0); r < 1300; r += step {
					draw(d, r)
					if !litOnlyIn(d, s.w, s.h, safe) {
						t.Fatalf("refresh %d: lit area %v outside %v", r, bounds(d, s.w, s.h), safe)
					}
				}
			})
		}
	}
}

func TestLogoBouncesOffEveryEdgeAndChangesColour(t *testing.T) {
	for _, s := range sizes {
		l := NewLogo(s.w, s.h, s.interlaced)
		if l.rangeX <= 0 || l.rangeY <= 0 {
			t.Fatalf("%s: logo cannot move", s.name)
		}
		var left, right, top, bottom bool
		colours := map[int]bool{}
		px, py, pp, _ := l.place(0)
		for r := uint64(1); r < 5000; r++ {
			x, y, phase, c := l.place(r)
			colours[c] = true
			left = left || x == l.marginX
			right = right || x+l.mw == s.w-l.marginX
			top = top || y == l.marginY
			bottom = bottom || y+l.mh == s.h-l.marginY
			if abs(x-px) > 1 {
				t.Fatalf("%s refresh %d: jumped %d columns", s.name, r, x-px)
			}
			// Vertical motion is at most one design line (half a 240p line).
			now, before := y, py
			if l.halfLines {
				now, before = y*2+phase, py*2+pp
			}
			if abs(now-before) > 1 {
				t.Fatalf("%s refresh %d: jumped vertically", s.name, r)
			}
			px, py, pp = x, y, phase
		}
		if !left || !right || !top || !bottom {
			t.Errorf("%s: edges reached l=%v r=%v t=%v b=%v", s.name, left, right, top, bottom)
		}
		if len(colours) != len(logoColours) {
			t.Errorf("%s: saw %d colours", s.name, len(colours))
		}
	}
}

func abs(v int) int { return max(v, -v) }

func TestInterlacedLogoHasSoftVerticalEdges(t *testing.T) {
	l := NewLogo(720, 480, true)
	// No column may jump from unlit to fully lit between adjacent lines.
	for x := range l.mw {
		prev := 0
		for y := range l.mh {
			v := int(l.mask[0][y*l.mw+x])
			if abs(v-prev) > 192 {
				t.Fatalf("hard edge at %d,%d: %d -> %d", x, y, prev, v)
			}
			prev = v
		}
	}
}

func lines(w wrapped) []string {
	out := []string{}
	for i := range w.rows {
		out = append(out, string(w.line[i][:w.n[i]]))
	}
	return out
}

func TestWrapDetail(t *testing.T) {
	long := strings.Repeat("a", detailCols)
	tests := []struct {
		in   string
		want []string
	}{
		{"", []string{}},
		{"  \n ", []string{}},
		{"640x480i 50 Hz", []string{"640x480i 50 Hz"}},
		{"a\tb\nc", []string{"a b c"}},
		{"caf\u00e9 \x01\u2603", []string{"caf? ??"}},
		{long + " b", []string{long, "b"}},
		{long + "bb", []string{long, "bb"}},
		{"one " + long, []string{"one", long}},
	}
	for _, tc := range tests {
		if got := lines(wrapDetail(tc.in)); strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("wrapDetail(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, in := range []string{strings.Repeat("word ", 100), strings.Repeat("z", 1000)} {
		got := lines(wrapDetail(in))
		if len(got) != detailLines || !strings.HasSuffix(got[detailLines-1], "...") {
			t.Errorf("long detail not truncated visibly: %q", got)
		}
		for _, s := range got {
			if len(s) > detailCols {
				t.Errorf("line too long: %q", s)
			}
		}
	}
}

func TestFontCoversPrintableASCII(t *testing.T) {
	for ch := ' '; ch <= '~'; ch++ {
		if ch >= 'a' && ch <= 'z' {
			continue
		}
		if len(glyphs[ch]) != glyphH*(glyphW+1)-1 {
			t.Errorf("glyph %q is missing or malformed", ch)
		}
	}
}

// barStart is the first lit column of the moving bar on a line.
func barStart(d []byte, w, y int) int {
	for x := 48; x < w; x++ {
		if d[(y*w+x)*3] == 255 {
			return x
		}
	}
	return -1
}

func TestFieldTestBarFollowsFieldParity(t *testing.T) {
	d := make([]byte, 720*480*3)
	for _, r := range []uint64{1, 2, 57, 58, 100, 101, 200, 201} {
		DrawFieldTest(d, 720, 480, r)
		for _, y := range []int{laneTop, laneTop + 1} {
			want := barX(r)
			if uint64(y&1) != r&1 {
				want = barX(r - 1)
			}
			if got := barStart(d, 720, y); got != want {
				t.Errorf("refresh %d line %d: bar at %d, want %d", r, y, got, want)
			}
		}
	}
	p := make([]byte, 720*240*3)
	DrawFieldTest(p, 720, 240, 9)
	for _, y := range []int{laneTop / 2, laneTop/2 + 1} {
		if got := barStart(p, 720, y); got != barX(9) {
			t.Errorf("240p line %d: bar at %d, want %d", y, got, barX(9))
		}
	}
}

func TestBarMovesOneStepEveryRefresh(t *testing.T) {
	lo, hi := barRight, 0
	for r := uint64(1); r < 1000; r++ {
		x := barX(r)
		lo, hi = min(lo, x), max(hi, x)
		if d := abs(x - barX(r-1)); d != barStep {
			t.Fatalf("refresh %d: moved %d", r, d)
		}
	}
	if lo != barLeft || hi+barWidth != barRight {
		t.Errorf("bar sweeps %d..%d", lo, hi+barWidth)
	}
}

// markColours collects the colours used on one line of the parity marker.
func markColours(d []byte, y int) map[bgr]bool {
	seen := map[bgr]bool{}
	for x := markLeft; x < markRight; x++ {
		i := (y*720 + x) * 3
		seen[bgr{d[i], d[i+1], d[i+2]}] = true
	}
	return seen
}

// onlyMark reports whether a line's colours all belong to one marker state.
func onlyMark(seen map[bgr]bool, block, ink bgr) bool {
	for c := range seen {
		if c != block && c != ink {
			return false
		}
	}
	return seen[block]
}

func TestFieldTestMarkerFollowsParity(t *testing.T) {
	d := make([]byte, 720*480*3)
	for _, r := range []uint64{0, 1, 40, 41} {
		DrawFieldTest(d, 720, 480, r)
		inked := [2]int{}
		for y := markTop; y < markEnd; y++ {
			block, ink := markGreen, bgr{}
			visible := uint64(y&1) == r&1
			if !visible {
				block, ink = markRed, full
			}
			seen := markColours(d, y)
			if !onlyMark(seen, block, ink) {
				t.Fatalf("refresh %d line %d (visible %v): colours %v", r, y, visible, seen)
			}
			if seen[ink] {
				inked[y&1]++
			}
		}
		// Each field on its own carries the lettering.
		if inked[0] < 20 || inked[1] < 20 {
			t.Errorf("refresh %d: lettering on %v lines", r, inked)
		}
	}
	p := make([]byte, 720*240*3)
	for _, r := range []uint64{0, 1} {
		DrawFieldTest(p, 720, 240, r)
		for y := markTop / 2; y < markEnd/2; y++ {
			if seen := markColours(p, y); !onlyMark(seen, markGreen, bgr{}) {
				t.Fatalf("240p refresh %d line %d: colours %v", r, y, seen)
			}
		}
	}
}

// splitColumns counts columns of the slope region whose lit lines do not form
// the expected number of two-line strokes: the teeth a person would see.
func splitColumns(d []byte) int {
	split := 0
	for x := slopeLeft; x < slopeLeft+slopeLen; x++ {
		runs, length, bad := 0, 0, false
		for y := slopeTop - 4; y < 424; y++ {
			if d[(y*720+x)*3] != 0 {
				length++
				continue
			}
			if length > 0 {
				runs++
				bad = bad || length != 2
				length = 0
			}
		}
		if bad || runs != slopeCount {
			split++
		}
	}
	return split
}

func TestFieldTestSlopeShowsSwappedLines(t *testing.T) {
	const row = 720 * 3
	d := make([]byte, 480*row)
	DrawFieldTest(d, 720, 480, 0)
	if n := splitColumns(d); n != 0 {
		t.Fatalf("correct picture has %d broken columns", n)
	}
	swapped := make([]byte, len(d))
	for y := range 480 {
		copy(swapped[y*row:(y+1)*row], d[(y^1)*row:])
	}
	if n := splitColumns(swapped); n < slopeLen*2/5 {
		t.Errorf("swapped lines break only %d of %d columns", n, slopeLen)
	}
}

func TestDrawDoesNotAllocate(t *testing.T) {
	for _, s := range sizes {
		d := make([]byte, s.w*s.h*3)
		for name, draw := range drawers(s.w, s.h, s.interlaced) {
			var r uint64
			if n := testing.AllocsPerRun(20, func() { draw(d, r); r++ }); n != 0 {
				t.Errorf("%s %s: %v allocations per draw", name, s.name, n)
			}
		}
	}
}

// TestWritePNGs saves sample screens for a person to look at:
//
//	IDLE_PNG_DIR=some/dir go test -run WritePNGs ./internal/groovypi/idle
//
// 240-line pictures are written with each line doubled, as a CRT shows them.
func TestWritePNGs(t *testing.T) {
	dir := os.Getenv("IDLE_PNG_DIR")
	if dir == "" {
		t.Skip("IDLE_PNG_DIR not set")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	save := func(name string, w, h int, draw func([]byte)) {
		d := make([]byte, w*h*3)
		draw(d)
		zoom := 480 / h
		img := image.NewRGBA(image.Rect(0, 0, w, h*zoom))
		for y := range h * zoom {
			for x := range w {
				i := (y/zoom*w + x) * 3
				img.Set(x, y, color.RGBA{d[i+2], d[i+1], d[i], 255})
			}
		}
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := png.Encode(f, img); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range sizes {
		suffix := s.name[:3] + ".png"
		save("logo-"+suffix, s.w, s.h, func(d []byte) { NewLogo(s.w, s.h, s.interlaced).Draw(d, 100) })
		save("unsupported-"+suffix, s.w, s.h, func(d []byte) {
			DrawUnsupported(d, s.w, s.h, "The sender asked for 640x576 interlaced at 50.00 Hz (pixel clock 12.500 MHz).")
		})
		save("fieldtest-"+suffix, s.w, s.h, func(d []byte) { DrawFieldTest(d, s.w, s.h, 40) })
	}
	// What each field of the 480i test looks like alone, when its parity is the
	// one being shown: refresh 40 on the even lines, 41 on the odd.
	for parity, name := range []string{"even", "odd"} {
		save("fieldtest-480-"+name+"-lines.png", 720, 240, func(d []byte) {
			full := make([]byte, 720*480*3)
			DrawFieldTest(full, 720, 480, uint64(40+parity))
			for y := range 240 {
				copy(d[y*720*3:(y+1)*720*3], full[(2*y+parity)*720*3:])
			}
		})
	}
	// And with the parity inverted: the even lines of a frame drawn for an odd
	// refresh.
	save("fieldtest-480-inverted.png", 720, 240, func(d []byte) {
		full := make([]byte, 720*480*3)
		DrawFieldTest(full, 720, 480, 41)
		for y := range 240 {
			copy(d[y*720*3:(y+1)*720*3], full[2*y*720*3:])
		}
	})
}

func BenchmarkDraw(b *testing.B) {
	for _, s := range sizes {
		for name, draw := range drawers(s.w, s.h, s.interlaced) {
			b.Run(name+"-"+s.name, func(b *testing.B) {
				d := make([]byte, s.w*s.h*3)
				b.ReportAllocs()
				for i := 0; b.Loop(); i++ {
					draw(d, uint64(i))
				}
			})
		}
	}
}

func BenchmarkNewLogo(b *testing.B) {
	for _, s := range sizes {
		b.Run(s.name, func(b *testing.B) {
			for b.Loop() {
				NewLogo(s.w, s.h, s.interlaced)
			}
		})
	}
}
