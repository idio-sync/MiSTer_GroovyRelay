package groovyrecv

// Status is what an ACK reports about the display, in display terms.
type Status struct {
	Seq   uint64 // render.Raster.Seq: refreshes since the mode was set
	Line  int    // render.Raster.Line: line within this refresh
	Lines int    // lines per refresh, rounded down (262 for 480i)
	// ActiveStart is the line within the refresh where the picture starts;
	// Raster.Line 0 is the first blanking line. 0 if blanking comes last.
	ActiveStart int
	RasterField uint8 // field being scanned: 0 even lines, 1 odd
	VideoReady  bool
	AudioReady  bool
}

const (
	// reanchorAfter is how many fields in a row must be a whole refresh or
	// more out of step before the sender's numbering is taken as moved. The
	// relay catches up a stall of about three fields by itself within this
	// many, which keeps its field relation; anything longer would hold its
	// correction at the limit.
	reanchorAfter = 6
	// reanchorAtOnce is how many refreshes out of step cannot be a hiccup.
	reanchorAtOnce = 30
)

// frameClock turns the display's own refresh count and line into the
// FPGAFrame/FPGAVCount pair of an ACK.
//
// # Units
//
// They are those of the original core (psakhis/Groovy_MiSTer at 109908c):
//
//   - rtl/vga.v: vga_frame goes up by one per REFRESH, so once per field when
//     interlaced ("if (... v_cnt <= interlaced) vga_vblanks <= vga_vblanks+1").
//   - rtl/vga.v: vcount counts lines of the full FRAME. Progressive it steps
//     by 1 through 0..VTotal-1. Interlaced it steps by 2 ("v_cnt <= interlaced
//     ? v_cnt + 2 : v_cnt + 1"), over even values while vga_f1 is 0 and odd
//     values while it is 1.
//   - vga_frame, vga_f1 and vcount all wrap together, and vcount 0 is the
//     first line of the PICTURE; blanking is at the end of the count.
//   - groovy.cpp sendACK passes both on as they are.
//
// So a display line is 1 progressive unit but 2 interlaced units, and one
// refresh is VTotal units in both cases: 525 half-steps make the 262.5 lines
// of a 480i field. The sender (upstream DiffTimeRaster, and the relay's
// rasterCorrection, which copies it) compares
//
//	(FrameEcho-1)*VTotal + VCountEcho   where it aimed
//	FPGAFrame*VTotal     + FPGAVCount   where the beam was
//
// halves both when interlaced to get back to lines, and moves its next send by
// half the difference. In step therefore means that the header of frame N
// arrives while the counter reads N-1 and the beam is at the line it asked
// for. The relay always asks for line 0; upstream's sender asks for others.
//
// # Origin
//
// Our display counts a refresh, and flips RasterField, from the first BLANKING
// line, ActiveStart lines before the picture. Until the picture starts, the
// position therefore still belongs to the end of the refresh before.
//
// Besides matching the core's meaning, this is what keeps the field bit
// steady: in step, headers arrive around the start of the picture, some 22
// lines after RasterField changed, so jitter does not make it flutter.
//
// VTotal is the sender's, from SWITCHRES. Our raster may have a line more or
// less than the sender's, so the position is scaled to its VTotal; otherwise
// the count would jump at each wrap.
//
// # Numbering
//
// The core's counter restarts with the session and the sender steers itself
// onto it. Our refresh counter has an origin of its own, so the first field
// after SWITCHRES fixes an offset: the one that puts the beam closest to where
// the sender aimed, at most half a refresh away. From then on FPGAFrame only
// advances with the display, which is what lets the relay follow our clock.
type frameClock struct {
	interlaced bool
	vTotal     int

	anchored  bool
	offset    uint32 // FPGAFrame = refresh + offset, modulo 2^32; see beam
	lastSeq   uint64
	lastFrame uint32
	outOfStep int // consecutive fields a refresh or more out of step
}

func newFrameClock(interlaced bool, vTotal uint16) frameClock {
	return frameClock{interlaced: interlaced, vTotal: int(vTotal)}
}

// beam converts the display position to vcount units: the refresh it belongs to,
// counted from picture start to picture start, and the line within that.
func (c *frameClock) beam(st Status) (refresh uint32, v int) {
	refresh = uint32(st.Seq)
	if c.vTotal <= 0 || st.Lines <= 0 {
		return refresh, 0
	}
	line := min(max(st.Line, 0), st.Lines-1) - min(max(st.ActiveStart, 0), st.Lines-1)
	units := st.Lines
	v = line
	if c.interlaced {
		// Lines is rounded down from a half-line count, which is always odd
		// for an interlaced raster: 262 stands for 262.5, so 525 units.
		units = 2*st.Lines + 1
		v = 2*line + int(st.RasterField&1)
	}
	if line < 0 {
		// Blanking before the picture. RasterField is already the new field's;
		// because units is odd, v gets the parity of the old one, as on the
		// core.
		refresh--
		v += units
	}
	return refresh, min(v*c.vTotal/units, c.vTotal-1)
}

// observe takes the header of one field and returns the position to report in
// its ACK, moving the offset when the sender's numbering has jumped.
func (c *frameClock) observe(frame uint32, vsync uint16, st Status) (fpgaFrame uint32, fpgaVCount uint16) {
	if !st.VideoReady || c.vTotal <= 0 {
		// Nothing is being displayed, so there is no clock to follow. Report
		// "in step" and let the sender run at its own rate; any other answer
		// would steer it by a number that means nothing.
		c.anchored = false
		return c.inStep(frame, vsync)
	}
	refresh, v := c.beam(st)
	if !c.anchored || st.Seq < c.lastSeq || int32(frame-c.lastFrame) <= 0 {
		// New stream, display restarted its count, or numbering went back.
		c.anchor(frame, vsync, v, refresh, false)
	} else {
		off := c.ahead(frame, vsync, v, refresh)
		if off < 0 {
			off = -off
		}
		if off >= int64(c.vTotal) {
			c.outOfStep++
		} else {
			c.outOfStep = 0
		}
		if c.outOfStep >= reanchorAfter || off >= reanchorAtOnce*int64(c.vTotal) {
			c.anchor(frame, vsync, v, refresh, true)
		}
	}
	c.lastSeq, c.lastFrame = st.Seq, frame

	fpgaFrame = refresh + c.offset
	if int64(frame)+int64(int32(fpgaFrame-frame)) < 0 {
		// Frame 1 arriving late in a refresh belongs to refresh -1, which an
		// unsigned counter cannot say: it would read as four billion.
		return c.inStep(frame, vsync)
	}
	return fpgaFrame, uint16(v)
}

// position is the current reading outside a field, for INIT and GET_STATUS.
func (c *frameClock) position(st Status) (uint32, uint16) {
	if !c.anchored || !st.VideoReady {
		return 0, 0
	}
	refresh, v := c.beam(st)
	return refresh + c.offset, uint16(v)
}

func (c *frameClock) inStep(frame uint32, vsync uint16) (uint32, uint16) {
	if frame == 0 {
		return 0, vsync
	}
	return frame - 1, vsync
}

// ahead is how far the sender is ahead of the beam in vcount units; negative
// when it is late.
func (c *frameClock) ahead(frame uint32, vsync uint16, v int, refresh uint32) int64 {
	refreshes := int32(frame - 1 - (refresh + c.offset))
	return int64(refreshes)*int64(c.vTotal) + int64(vsync) - int64(v)
}

// anchor picks the offset that puts the beam closest to where the sender aimed.
//
// With keepParity an interlaced offset only moves by an even number of
// refreshes, so that a sender which stalled keeps the field relation it had;
// that leaves it up to one refresh out of step instead of half, which it works
// off within a few fields.
func (c *frameClock) anchor(frame uint32, vsync uint16, v int, refresh uint32, keepParity bool) {
	old := c.offset
	c.offset = frame - 1 - refresh
	rest := c.ahead(frame, vsync, v, refresh)
	total := int64(c.vTotal)
	for ; 2*rest < -total; rest += total {
		c.offset--
	}
	for ; 2*rest > total; rest -= total {
		c.offset++
	}
	if keepParity && c.interlaced && (c.offset-old)&1 != 0 {
		if rest > 0 {
			c.offset++
		} else {
			c.offset--
		}
	}
	c.anchored, c.outOfStep = true, 0
}
