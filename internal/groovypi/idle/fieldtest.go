package idle

const (
	barStep  = 6 // design units the bar moves per refresh
	barWidth = 24
	barLeft  = 48
	barRight = 672
	laneTop  = 160
	laneEnd  = 250

	slopeLeft = 72
	slopeTop  = 342
	slopeRun  = 18 // columns per line of rise
	slopeLen  = 576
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

var full = bgr{255, 255, 255}

// barX is the moving bar's left edge at a refresh, in design units.
func barX(refresh uint64) int {
	const positions = (barRight - barLeft - barWidth) / barStep
	return barLeft + int(refresh%(positions+1))*barStep
}

// DrawFieldTest draws the screen a person uses to check field order on the CRT.
// refresh numbers the refresh the picture will be seen in; even refreshes are
// field 0, the even lines.
//
// With two or more fields' worth of lines (480i), even lines carry the bar where
// it was at the latest even refresh and odd lines where it was at the latest odd
// one, as interlaced video would. Each field therefore shows the newest position
// only if it reaches the matching raster field on time. The sloped line catches
// the other fault, the two sets of lines landing in each other's place.
func DrawFieldTest(dst []byte, width, height int, refresh uint64) {
	c, ok := newCanvas(dst, width, height)
	if !ok {
		return
	}
	interlaced := height > designHeight/2

	// Border on the 5% safe margin.
	c.rect(36, 24, 648, 4, white)
	c.rect(36, 452, 648, 4, white)
	c.rect(36, 24, 4, 432, white)
	c.rect(680, 24, 4, 432, white)

	title := "FIELD TEST 240P"
	if interlaced {
		title = "FIELD TEST 480I"
	}
	centred(c, 40, title, 4, 4, amber)

	for i, col := range colourBars {
		c.rect(66+i*84, 80, 84, 64, col)
	}

	// The moving bar, drawn line by line so each field can differ. At refresh 0
	// there is no previous odd refresh; use the next one.
	top, end := c.y(laneTop), c.y(laneEnd)
	for y := top; y < end; y++ {
		at := refresh
		if interlaced && uint64(y&1) != refresh&1 {
			if at == 0 {
				at = 1
			} else {
				at--
			}
		}
		x := barX(at)
		c.fill(c.x(x), y, c.x(x+barWidth), y+1, full)
	}

	centred(c, 260, "RIGHT: BAR GLIDES SMOOTHLY", 3, 2, white)
	centred(c, 282, "WRONG: BAR SHAKES OR JUMPS BACK", 3, 2, grey)
	centred(c, 312, "RIGHT: SLOPE IS EVEN STEPS", 3, 2, white)
	centred(c, 396, "WRONG: SLOPE HAS JAGGED TEETH", 3, 2, grey)

	// One-line steps, two lines thick: swapping each pair of lines turns the
	// even staircase into a saw edge.
	const thick = 2
	y0 := c.y(slopeTop)
	for i := 0; i*slopeRun < slopeLen; i++ {
		x := slopeLeft + i*slopeRun
		y := y0 + i
		if !interlaced {
			// Half as many lines, so rise half as fast to keep the angle.
			y = y0 + i/2
		}
		c.fill(c.x(x), y, c.x(x+slopeRun), y+thick, full)
	}
	if !interlaced {
		centred(c, 426, "240P HAS NO FIELDS: BOTH SHOULD LOOK RIGHT", 2, 2, grey)
	}
}
