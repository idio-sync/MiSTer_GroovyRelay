package idle

const (
	barStep  = 6 // design units the bar moves per refresh
	barWidth = 24
	barLeft  = 48
	barRight = 672
	laneTop  = 210
	laneEnd  = 260

	// The parity marker. Its dots are 8 design lines tall so each field alone
	// still has four lines per dot and reads as a whole word.
	markLeft    = 240
	markRight   = 480
	markTop     = 108
	markEnd     = 180
	markTextTop = 116
	markDot     = 8

	slopeLeft  = 72
	slopeTop   = 362
	slopeRun   = 18 // columns per line of rise
	slopeLen   = 576
	slopeCount = 3
	slopeGap   = 10 // design lines between the parallel slopes
)

// 75% colour bars in the usual order.
var colourBars = [...]bgr{
	{191, 191, 191},
	{b: 0, g: 191, r: 191},
	{b: 191, g: 191, r: 0},
	{b: 0, g: 191, r: 0},
	{b: 191, g: 0, r: 191},
	{b: 0, g: 0, r: 191},
	{b: 191, g: 0, r: 0},
}

var (
	full      = bgr{255, 255, 255}
	markGreen = bgr{b: 0, g: 210, r: 0}
	markRed   = bgr{b: 0, g: 0, r: 220}
)

// barX is the moving bar's left edge at a refresh, in design units. It sweeps to
// and fro, so it is one step from its previous position at every refresh and
// never jumps unless something is wrong.
func barX(refresh uint64) int {
	const span = (barRight - barLeft - barWidth) / barStep
	return barLeft + bounce(refresh, span)*barStep
}

// markLine draws one buffer line of the parity marker: "OK" on green, or "LATE"
// on red.
func markLine(c canvas, y int, ok bool) {
	s, block, ink := "OK", markGreen, bgr{}
	if !ok {
		s, block, ink = "LATE", markRed, full
	}
	c.fill(c.x(markLeft), y, c.x(markRight), y+1, block)

	line := y*designHeight/c.h - markTextTop
	if line < 0 || line >= glyphH*markDot {
		return
	}
	row := line / markDot
	left := (markLeft + markRight - textWidth(len(s), markDot)) / 2
	for i := 0; i < len(s); i++ {
		for dot := range glyphW {
			if glyphs[s[i]][row*(glyphW+1)+dot] == '#' {
				x := left + (i*cellW+dot)*markDot
				c.fill(c.x(x), y, c.x(x+markDot), y+1, ink)
			}
		}
	}
}

// DrawFieldTest draws the screen a person uses to check field order on the CRT.
//
// The caller's side of the bargain: present the WHOLE frame (not one field of
// it) every refresh, and pass a refresh whose refresh&1 is the parity of the
// picture lines that will be visible during that refresh (0 is the even lines).
// Take that parity from what the renderer reports about the raster: if the
// report is inverted, the screen says so, which is the point of it.
//
// In 480i the lines of parity refresh&1 carry a green "OK" and the others a red
// "LATE". Interlace shows only one parity per refresh, so a person sees only
// green when the right lines are up at the right time, and red when the parity
// is inverted or a frame arrives a refresh late. The moving bar is likewise
// drawn at this refresh's position on the visible parity and the previous one on
// the other; it shows uneven or missed frames, but by itself cannot show an
// inverted parity, which only delays it evenly. The sloped lines break up if the
// two sets of lines land in each other's places. 240p has no fields, so it
// always shows "OK".
func DrawFieldTest(dst []byte, width, height int, refresh uint64) {
	c, ok := newCanvas(dst, width, height)
	if !ok {
		return
	}
	interlaced := height > designHeight/2
	// visible reports whether a buffer line is one that should be on screen.
	visible := func(y int) bool { return !interlaced || uint64(y&1) == refresh&1 }

	// Border on the 5% safe margin.
	c.rect(36, 24, 648, 4, white)
	c.rect(36, 452, 648, 4, white)
	c.rect(36, 24, 4, 432, white)
	c.rect(680, 24, 4, 432, white)

	title := "FIELD TEST 240P"
	if interlaced {
		title = "FIELD TEST 480I"
	}
	centred(c, 34, title, 4, 4, amber)

	for i, col := range colourBars {
		c.rect(66+i*84, 68, 84, 32, col)
	}

	for y := c.y(markTop); y < c.y(markEnd); y++ {
		markLine(c, y, visible(y))
	}
	text(c, 68, 126, "RIGHT IS", 3, 2, white)
	text(c, 68, 148, "GREEN OK", 3, 2, white)
	text(c, 511, 126, "WRONG IS", 3, 2, grey)
	text(c, 511, 148, "RED LATE", 3, 2, grey)

	// The moving bar, drawn line by line so each field can differ. At refresh 0
	// there is no earlier odd refresh; use the next one.
	for y := c.y(laneTop); y < c.y(laneEnd); y++ {
		at := refresh
		if !visible(y) {
			if at == 0 {
				at = 1
			} else {
				at--
			}
		}
		x := barX(at)
		c.fill(c.x(x), y, c.x(x+barWidth), y+1, full)
	}

	centred(c, 270, "RIGHT: BAR SWEEPS SMOOTHLY", 3, 2, white)
	centred(c, 290, "WRONG: BAR STUTTERS OR SHAKES", 3, 2, grey)
	centred(c, 320, "RIGHT: SLOPES ARE EVEN STEPS", 3, 2, white)
	centred(c, 340, "WRONG: SLOPES LOOK JAGGED", 3, 2, grey)

	// One-line steps, two lines thick. If each pair of lines is swapped, a step
	// starting on an even line stays put but one starting on an odd line splits
	// into two lines with a gap between, so every other step sprouts teeth.
	const thick = 2
	for n := range slopeCount {
		y0 := c.y(slopeTop + n*slopeGap)
		for i := 0; i*slopeRun < slopeLen; i++ {
			x := slopeLeft + i*slopeRun
			y := y0 + i
			if !interlaced {
				// Half as many lines, so rise half as fast to keep the angle.
				y = y0 + i/2
			}
			c.fill(c.x(x), y, c.x(x+slopeRun), y+thick, full)
		}
	}
	if !interlaced {
		centred(c, 430, "240P HAS NO FIELDS: ALL SHOULD LOOK RIGHT", 2, 2, grey)
	}
}
