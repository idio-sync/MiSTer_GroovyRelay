// Package idle draws the pictures the receiver shows when nobody is casting:
// the bouncing logo, the unsupported-mode screen and the field-order test.
//
// Every function writes B,G,R pixels into a caller-owned width*height*3 buffer
// and overwrites all of it. A buffer smaller than that is left untouched.
//
// Layouts are described on a 720x480 grid and scaled to the buffer, so in 240p
// (where each line is twice as tall on screen) vertical sizes halve and shapes
// keep their proportions.
package idle

const (
	designWidth  = 720
	designHeight = 480
)

type bgr struct{ b, g, r uint8 }

type canvas struct {
	pix  []byte
	w, h int
}

// newCanvas clears dst to black and returns it as a drawing surface; ok is false
// when dst cannot hold the picture.
func newCanvas(dst []byte, width, height int) (c canvas, ok bool) {
	if width <= 0 || height <= 0 || len(dst) < width*height*3 {
		return canvas{}, false
	}
	pix := dst[:width*height*3]
	clear(pix)
	return canvas{pix: pix, w: width, h: height}, true
}

// x and y convert design-grid coordinates to buffer columns and lines.
func (c canvas) x(v int) int { return v * c.w / designWidth }
func (c canvas) y(v int) int { return v * c.h / designHeight }

// fill paints a rectangle given in buffer coordinates, clipped to the canvas.
func (c canvas) fill(x0, y0, x1, y1 int, col bgr) {
	x0, y0 = max(x0, 0), max(y0, 0)
	x1, y1 = min(x1, c.w), min(y1, c.h)
	if x1 <= x0 || y1 <= y0 {
		return
	}
	first := c.pix[(y0*c.w+x0)*3 : (y0*c.w+x1)*3]
	for i := 0; i < len(first); i += 3 {
		first[i], first[i+1], first[i+2] = col.b, col.g, col.r
	}
	for y := y0 + 1; y < y1; y++ {
		copy(c.pix[(y*c.w+x0)*3:(y*c.w+x1)*3], first)
	}
}

// rect is fill in design-grid coordinates.
func (c canvas) rect(x, y, w, h int, col bgr) {
	c.fill(c.x(x), c.y(y), c.x(x+w), c.y(y+h), col)
}
