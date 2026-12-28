package idle

import "math"

const (
	logoWidth = 400 // design columns, stroke to stroke
	// pixelAspect compensates for 720x480 pixels being narrower than they are
	// tall on a 4:3 screen, so the logo's circles come out round.
	pixelAspect = 1.125
	sampling    = 4 // supersamples per pixel in each direction
)

// Logo colours, as B,G,R. Each bounce moves to the next.
var logoColours = [...]bgr{
	{b: 24, g: 140, r: 240}, // orange
	{b: 40, g: 210, r: 235}, // yellow
	{b: 90, g: 215, r: 90},  // green
	{b: 215, g: 200, r: 30}, // teal
	{b: 245, g: 130, r: 130},
	{b: 180, g: 90, r: 240}, // pink
}

var logoWhite = bgr{b: 200, g: 230, r: 235}

// Logo is the bouncing GroovyPi mark. The artwork is rendered once by NewLogo;
// Draw only copies it into place.
type Logo struct {
	width, height int
	// mask holds coverage, one picture per vertical half-line phase. 480-line
	// output moves a whole line at a time and uses only the first; 240p needs
	// both to move at the same on-screen speed without stepping every other
	// refresh.
	mask   [2][]uint8
	mw, mh int
	// Pixels at or right of splitX and above splitY belong to "Pi".
	splitX, splitY int
	marginX        int
	marginY        int
	rangeX, rangeY int // travel in columns, and in lines (240p: half-lines)
	halfLines      bool
	lut            [len(logoColours)][256]bgr
	white          [256]bgr
}

// NewLogo prepares the logo for a picture of the given size. interlaced softens
// vertical edges over two lines so they do not flicker.
func NewLogo(width, height int, interlaced bool) *Logo {
	l := &Logo{width: width, height: height, halfLines: height <= designHeight/2}
	if width <= 0 || height <= 0 {
		return l
	}
	strokes, piLeft, waveTop := logoStrokes()

	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for _, s := range strokes {
		minX, maxX = min(minX, s.x0-s.r, s.x1-s.r), max(maxX, s.x0+s.r, s.x1+s.r)
		minY, maxY = min(minY, s.y0-s.r, s.y1-s.r), max(maxY, s.y0+s.r, s.y1+s.r)
	}
	// Columns and lines per artwork unit.
	ux := float64(logoWidth) / (maxX - minX) * float64(width) / designWidth
	uy := float64(logoWidth) / (maxX - minX) / pixelAspect * float64(height) / designHeight

	l.marginX = (width + 19) / 20 // 5%, rounded up
	l.marginY = (height + 19) / 20
	// One spare line above and below for the softened edges, one for the phase.
	const pad = 1
	l.mw = min(int(math.Ceil((maxX-minX)*ux)), width-2*l.marginX)
	l.mh = min(int(math.Ceil((maxY-minY)*uy))+2*pad+1, height-2*l.marginY)
	if l.mw <= 0 || l.mh <= 0 {
		l.mw, l.mh = 0, 0
		return l
	}

	phases := 1
	if l.halfLines {
		phases = 2
	}
	for p := range phases {
		l.mask[p] = rasterise(strokes, l.mw, l.mh, ux, uy, -minX*ux, -minY*uy+pad+float64(p)*0.5, interlaced)
	}
	l.splitX = int((piLeft - minX) * ux)
	l.splitY = int((waveTop-minY)*uy) + pad

	l.rangeX = width - 2*l.marginX - l.mw
	l.rangeY = height - 2*l.marginY - l.mh
	if l.halfLines {
		l.rangeY *= 2
	}
	for i := range 256 {
		scale := func(c bgr) bgr {
			return bgr{uint8(int(c.b) * i / 255), uint8(int(c.g) * i / 255), uint8(int(c.r) * i / 255)}
		}
		for n, col := range logoColours {
			l.lut[n][i] = scale(col)
		}
		l.white[i] = scale(logoWhite)
	}
	return l
}

// bounce folds a steadily increasing distance into 0..span..0.
func bounce(t uint64, span int) int {
	if span <= 0 {
		return 0
	}
	v := int(t % uint64(2*span))
	if v > span {
		v = 2*span - v
	}
	return v
}

// place returns the mask's top-left corner, mask phase and colour at a refresh.
// All are functions of refresh alone, so a skipped refresh changes nothing.
func (l *Logo) place(refresh uint64) (x, y, phase, colour int) {
	// Start away from a corner so the first thing seen is not a double bounce.
	tx := refresh + uint64(max(l.rangeX, 0))/3
	ty := refresh + uint64(max(l.rangeY, 0))*2/3
	x = l.marginX + bounce(tx, l.rangeX)
	y = bounce(ty, l.rangeY)
	if l.halfLines {
		phase, y = y&1, y/2
	}
	y += l.marginY

	var hits uint64
	if l.rangeX > 0 {
		hits += tx / uint64(l.rangeX)
	}
	if l.rangeY > 0 {
		hits += ty / uint64(l.rangeY)
	}
	return x, y, phase, int(hits % uint64(len(logoColours)))
}

// Draw renders the logo as it is at the given refresh on black.
func (l *Logo) Draw(dst []byte, refresh uint64) {
	c, ok := newCanvas(dst, l.width, l.height)
	if !ok || l.mw == 0 {
		return
	}
	x, y, phase, colour := l.place(refresh)
	for row := range l.mh {
		m := l.mask[phase][row*l.mw : (row+1)*l.mw]
		out := c.pix[((y+row)*c.w+x)*3:][:l.mw*3]
		for i, a := range m {
			if a == 0 {
				continue
			}
			col := l.lut[colour][a]
			if i >= l.splitX && row < l.splitY {
				col = l.white[a]
			}
			out[i*3], out[i*3+1], out[i*3+2] = col.b, col.g, col.r
		}
	}
}

// stroke is a line segment with round ends, in artwork units.
type stroke struct{ x0, y0, x1, y1, r float64 }

// logoStrokes describes the wordmark and the wave under it: cap height 100,
// x-height from 36, baseline 100. It also returns where "Pi" starts and where
// the wave begins vertically.
func logoStrokes() (strokes []stroke, piLeft, waveTop float64) {
	const (
		r   = 9.5
		gap = 27.0
	)
	x := 0.0
	line := func(x0, y0, x1, y1 float64) {
		strokes = append(strokes, stroke{x + x0, y0, x + x1, y1, r})
	}
	// arc runs from angle a to b (degrees, clockwise on screen) on an ellipse.
	arc := func(cx, cy, rx, ry, a, b float64) {
		const steps = 48
		pt := func(i int) (float64, float64) {
			t := (a + (b-a)*float64(i)/steps) * math.Pi / 180
			return cx + rx*math.Cos(t), cy + ry*math.Sin(t)
		}
		for i := range steps {
			x0, y0 := pt(i)
			x1, y1 := pt(i + 1)
			line(x0, y0, x1, y1)
		}
	}

	// G
	arc(40, 50, 40, 50, -42, -360)
	line(80, 50, 48, 50)
	x += 80 + gap
	// r
	line(0, 36, 0, 100)
	arc(25, 61, 25, 25, 180, 302)
	x += 38 + gap
	// oo
	for range 2 {
		arc(28, 68, 28, 32, 0, 360)
		x += 56 + gap
	}
	// v
	x -= 4
	line(0, 36, 24, 100)
	line(24, 100, 48, 36)
	x += 48 + gap - 8
	// y
	line(0, 36, 24, 100)
	line(48, 36, 11, 134)
	x += 48 + gap + 8
	// P
	piLeft = x - r - 4
	line(0, 0, 0, 100)
	line(0, 0, 26, 0)
	arc(26, 28, 28, 28, -90, 90)
	line(26, 56, 0, 56)
	x += 54 + gap
	// i
	line(0, 36, 0, 100)
	strokes = append(strokes, stroke{x, 8, x, 8, r + 2.5})

	// Wave, spanning the word.
	const (
		waveY, amp, waveR = 160.0, 8.0, 5.5
		humps             = 6.0
		steps             = 240
	)
	end := x
	pt := func(i int) (float64, float64) {
		f := float64(i) / steps
		return f * end, waveY + amp*math.Sin(f*humps*2*math.Pi)
	}
	for i := range steps {
		x0, y0 := pt(i)
		x1, y1 := pt(i + 1)
		strokes = append(strokes, stroke{x0, y0, x1, y1, waveR})
	}
	return strokes, piLeft, waveY - amp - waveR - 1
}

// rasterise renders strokes into a w by h coverage mask. A unit (x, y) lands at
// pixel (x*ux+ox, y*uy+oy). With soft set, each line also averages half of its
// neighbours, spreading vertical edges over at least two lines.
func rasterise(strokes []stroke, w, h int, ux, uy, ox, oy float64, soft bool) []uint8 {
	sw, sh := w*sampling, h*sampling
	hit := make([]bool, sw*sh)
	for _, s := range strokes {
		// Sample range covering the stroke.
		i0 := max(int((min(s.x0, s.x1)-s.r)*ux*sampling+ox*sampling), 0)
		i1 := min(int((max(s.x0, s.x1)+s.r)*ux*sampling+ox*sampling)+1, sw-1)
		j0 := max(int((min(s.y0, s.y1)-s.r)*uy*sampling+oy*sampling), 0)
		j1 := min(int((max(s.y0, s.y1)+s.r)*uy*sampling+oy*sampling)+1, sh-1)
		dx, dy := s.x1-s.x0, s.y1-s.y0
		len2 := dx*dx + dy*dy
		for j := j0; j <= j1; j++ {
			py := ((float64(j)+0.5)/sampling - oy) / uy
			for i := i0; i <= i1; i++ {
				px := ((float64(i)+0.5)/sampling - ox) / ux
				t := 0.0
				if len2 > 0 {
					t = min(max(((px-s.x0)*dx+(py-s.y0)*dy)/len2, 0), 1)
				}
				ex, ey := px-s.x0-t*dx, py-s.y0-t*dy
				if ex*ex+ey*ey <= s.r*s.r {
					hit[j*sw+i] = true
				}
			}
		}
	}

	spread := 0
	if soft {
		spread = sampling / 2
	}
	mask := make([]uint8, w*h)
	for y := range h {
		for x := range w {
			n := 0
			for j := y*sampling - spread; j < (y+1)*sampling+spread; j++ {
				if j < 0 || j >= sh {
					continue
				}
				for i := x * sampling; i < (x+1)*sampling; i++ {
					if hit[j*sw+i] {
						n++
					}
				}
			}
			mask[y*w+x] = uint8(n * 255 / (sampling * (sampling + 2*spread)))
		}
	}
	return mask
}
