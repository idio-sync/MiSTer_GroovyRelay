package render

import (
	"fmt"
	"sync"
)

// picture is the full-height image that fields are composed into. Whoever
// presents writes here; the display goroutine copies what changed into the
// buffer it is about to show. Because each field owns its own lines, two fields
// arriving between refreshes are both kept.
//
// It is ordinary cached memory on purpose. The display's own buffers are
// write-combined: quick to fill, very slow to read back, so they are only ever
// written, never used as the place where the picture is built up.
type picture struct {
	mu         sync.Mutex
	interlaced bool
	height     int
	buf        []byte
	// gen counts writes to each field's lines (progressive uses gen[0] only).
	// It never goes backwards, so a display buffer is up to date exactly when
	// it carries the same numbers.
	gen [2]uint64
}

// scanout is one display buffer and the picture state it holds.
type scanout struct {
	mem     []byte
	pitch   int // bytes per line
	bpp     int // bytes per pixel: 3 (B,G,R) or 4 (B,G,R,x)
	fb      uint32
	handle  uint32
	holding [2]uint64
}

// reset makes the picture black at the preset's size.
func (p *picture) reset(preset Preset) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.interlaced = preset.interlaced()
	p.height = preset.Height()
	size := rowBytes * p.height
	if cap(p.buf) < size {
		p.buf = make([]byte, size)
	}
	p.buf = p.buf[:size]
	clear(p.buf)
	p.gen[0]++
	p.gen[1]++
}

func (p *picture) presentField(field uint8, bgr []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.interlaced {
		return p.replaceLocked(bgr)
	}
	if field > 1 {
		return fmt.Errorf("render: field %d is not 0 or 1", field)
	}
	if want := rowBytes * p.height / 2; len(bgr) != want {
		return fmt.Errorf("render: field is %d bytes, want %d", len(bgr), want)
	}
	for src, y := 0, int(field); y < p.height; y += 2 {
		copy(p.buf[y*rowBytes:][:rowBytes], bgr[src:])
		src += rowBytes
	}
	p.gen[field]++
	return nil
}

func (p *picture) presentFrame(bgr []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.replaceLocked(bgr)
}

func (p *picture) replaceLocked(bgr []byte) error {
	if len(bgr) != len(p.buf) {
		return fmt.Errorf("render: picture is %d bytes, want %d", len(bgr), len(p.buf))
	}
	copy(p.buf, bgr)
	p.gen[0]++
	p.gen[1]++
	return nil
}

// shownBy reports whether s already holds the current picture.
func (p *picture) shownBy(s *scanout) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return s.holding == p.gen
}

// flush brings s up to date, copying only the fields it is missing. Presenters
// wait while it runs, which is one copy of at most 1 MB (4/3 of that for the
// XRGB8888 fallback) and does not depend on the display's timing.
func (p *picture) flush(s *scanout) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.interlaced {
		if s.holding != p.gen {
			p.copyLines(s, 0, 1)
		}
	} else {
		for f := range p.gen {
			if s.holding[f] != p.gen[f] {
				p.copyLines(s, f, 2)
			}
		}
	}
	s.holding = p.gen
}

func (p *picture) copyLines(s *scanout, first, step int) {
	for y := first; y < p.height; y += step {
		src := p.buf[y*rowBytes:][:rowBytes]
		dst := s.mem[y*s.pitch:]
		if s.bpp == bytesPerPixel {
			copy(dst, src)
			continue
		}
		dst = dst[:Width*4]
		for x := 0; x < Width; x++ {
			d, c := dst[x*4:x*4+4:x*4+4], src[x*3:x*3+3:x*3+3]
			d[0], d[1], d[2], d[3] = c[0], c[1], c[2], 0xff
		}
	}
}

// snapshot returns a copy of the picture.
func (p *picture) snapshot() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]byte(nil), p.buf...)
}
