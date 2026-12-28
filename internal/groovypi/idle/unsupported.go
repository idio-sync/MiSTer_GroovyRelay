package idle

import "unicode/utf8"

const (
	detailCols  = 34
	detailLines = 4
)

// wrapped is detail broken into screen lines. It is a fixed-size value so
// drawing it does not allocate.
type wrapped struct {
	line [detailLines][detailCols]byte
	n    [detailLines]int
	rows int
}

// wrapDetail breaks s at spaces into lines of at most detailCols characters,
// splitting only words longer than a line. Anything outside printable ASCII
// becomes '?', whitespace becomes a single break, and text past the last line
// is replaced by "..." so truncation is visible.
func wrapDetail(s string) wrapped {
	var w wrapped
	var word [detailCols]byte
	wordLen := 0

	// place appends the pending word; false means the screen is full.
	place := func() bool {
		if wordLen == 0 {
			return true
		}
		need := wordLen
		if w.rows > 0 && w.n[w.rows-1] > 0 {
			need += w.n[w.rows-1] + 1
		}
		if w.rows == 0 || need > detailCols {
			if w.rows == detailLines {
				last := &w.n[detailLines-1]
				*last = min(*last, detailCols-3)
				*last += copy(w.line[detailLines-1][*last:], "...")
				return false
			}
			w.rows++
		}
		r := w.rows - 1
		if w.n[r] > 0 {
			w.line[r][w.n[r]] = ' '
			w.n[r]++
		}
		w.n[r] += copy(w.line[r][w.n[r]:], word[:wordLen])
		wordLen = 0
		return true
	}

	for _, ch := range s {
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r':
			if !place() {
				return w
			}
			continue
		case ch < ' ' || ch >= utf8.RuneSelf || ch == 0x7f:
			ch = '?'
		}
		if wordLen == detailCols {
			if !place() {
				return w
			}
		}
		word[wordLen] = byte(ch)
		wordLen++
	}
	place()
	return w
}

var (
	amber = bgr{b: 30, g: 176, r: 235}
	white = bgr{b: 220, g: 220, r: 220}
	grey  = bgr{b: 150, g: 150, r: 150}
)

// DrawUnsupported draws the screen shown when the sender asks for a video mode
// or pixel format the receiver cannot display. detail says what was asked for.
func DrawUnsupported(dst []byte, width, height int, detail string) {
	c, ok := newCanvas(dst, width, height)
	if !ok {
		return
	}
	centred(c, 72, "VIDEO MODE", 6, 6, amber)
	centred(c, 126, "NOT SUPPORTED", 6, 6, amber)
	c.rect(60, 188, 600, 4, amber)

	w := wrapDetail(detail)
	for i := range w.rows {
		s := w.line[i][:w.n[i]]
		text(c, (designWidth-textWidth(len(s), 3))/2, 214+i*36, s, 3, 4, white)
	}

	centred(c, 374, "SET THE SENDER TO", 3, 4, grey)
	centred(c, 410, "NTSC 480I OR 240P, RGB888", 3, 4, grey)
}
