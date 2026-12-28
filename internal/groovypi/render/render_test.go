package render

import (
	"bytes"
	"testing"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
)

func TestPresetSizes(t *testing.T) {
	for _, c := range []struct {
		p                    Preset
		height, field, lines int
	}{
		{Preset480i, 480, 240, 262},
		{Preset240p, 240, 240, 263},
	} {
		if c.p.Height() != c.height || c.p.FieldHeight() != c.field || c.p.lines() != c.lines {
			t.Errorf("%s: height %d field %d lines %d", c.p.Name, c.p.Height(), c.p.FieldHeight(), c.p.lines())
		}
		if c.p.Modeline.HActive != Width {
			t.Errorf("%s: width %d", c.p.Name, c.p.Modeline.HActive)
		}
	}
}

// modeAt makes a modeline with the given field rate and active lines.
func modeAt(hz float64, vActive uint16, interlace uint8) groovy.Modeline {
	ml := groovy.Modeline{HActive: 640, HTotal: 800, VActive: vActive, VTotal: vActive + 25, Interlace: interlace}
	ml.PClock = hz * 800 * float64(ml.VTotal) / 1e6
	if interlace != 0 {
		ml.PClock /= 2
	}
	return ml
}

func TestSelectPreset(t *testing.T) {
	for _, c := range []struct {
		name string
		ml   groovy.Modeline
		want string // empty: unsupported
	}{
		{"relay 480i", groovy.NTSC480i60, "480i"},
		{"relay 240p", groovy.NTSC240p60, "240p"},
		{"relay 576i", groovy.PAL576i50, ""},
		{"relay 288p", groovy.PAL288p50, ""},
		{"forced-field interlace", modeAt(60, 480, 2), "480i"},
		{"480i slowest", modeAt(57, 480, 1), "480i"},
		{"480i fastest", modeAt(61, 480, 1), "480i"},
		{"480i too slow", modeAt(56.9, 480, 1), ""},
		{"480i too fast", modeAt(61.1, 480, 1), ""},
		{"480i fewest lines", modeAt(60, 400, 1), "480i"},
		{"480i most lines", modeAt(60, 525, 1), "480i"},
		{"480i too few lines", modeAt(60, 399, 1), ""},
		{"480i too many lines", modeAt(60, 526, 1), ""},
		{"240p slowest", modeAt(57, 240, 0), "240p"},
		{"240p fastest", modeAt(61, 240, 0), "240p"},
		{"240p too slow", modeAt(56.9, 240, 0), ""},
		{"240p too fast", modeAt(61.1, 240, 0), ""},
		{"240p fewest lines", modeAt(60, 200, 0), "240p"},
		{"240p most lines", modeAt(60, 288, 0), "240p"},
		{"240p too few lines", modeAt(60, 199, 0), ""},
		{"240p too many lines", modeAt(60, 289, 0), ""},
		{"480p", modeAt(60, 480, 0), ""},
		{"240 lines interlaced", modeAt(60, 240, 1), ""},
		{"nothing", groovy.Modeline{}, ""},
	} {
		p, ok := SelectPreset(c.ml)
		if ok != (c.want != "") || p.Name != c.want {
			t.Errorf("%s: got %q, %v; want %q", c.name, p.Name, ok, c.want)
		}
	}
}

// numbered makes a picture whose every pixel says where it came from.
func numbered(w, h int, tag byte) []byte {
	b := make([]byte, w*h*3)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			p := b[(y*w+x)*3:]
			p[0], p[1], p[2] = byte(x), byte(x>>8)|0x80, byte(y)^tag
		}
	}
	return b
}

func TestFit(t *testing.T) {
	const h = 240
	for _, c := range []struct {
		name       string
		srcW, srcH int
	}{
		{"exact", 720, 240},
		{"smaller", 640, 224},
		{"smaller by odd amounts", 319, 223},
		{"larger", 800, 262},
		{"larger by odd amounts", 723, 243},
		{"wide and short", 1000, 100},
		{"narrow and tall", 256, 262},
		{"one pixel", 1, 1},
	} {
		src := numbered(c.srcW, c.srcH, 0)
		dst := bytes.Repeat([]byte{0xee}, rowBytes*h)
		Fit(dst, src, c.srcW, c.srcH)

		// Source position of dst (0,0), rounding as fitAxis does.
		offset := func(dst, src int) int {
			if src <= dst {
				return -((dst - src) / 2)
			}
			return (src - dst) / 2
		}
		ox, oy := offset(Width, c.srcW), offset(h, c.srcH)
		for y := 0; y < h; y++ {
			for x := 0; x < Width; x++ {
				want := []byte{0, 0, 0}
				if sx, sy := x+ox, y+oy; sx >= 0 && sx < c.srcW && sy >= 0 && sy < c.srcH {
					want = src[(sy*c.srcW+sx)*3:][:3]
				}
				if got := dst[y*rowBytes+x*3:][:3]; !bytes.Equal(got, want) {
					t.Fatalf("%s: pixel %d,%d is %v, want %v", c.name, x, y, got, want)
				}
			}
		}
	}
}

func TestFitBadSourceIsBlack(t *testing.T) {
	for _, src := range [][]byte{nil, make([]byte, 10)} {
		dst := bytes.Repeat([]byte{0xee}, rowBytes*240)
		Fit(dst, src, 720, 240)
		if !bytes.Equal(dst, make([]byte, len(dst))) {
			t.Fatal("a short source must give a black field")
		}
	}
}

// line returns line y of a B,G,R picture.
func line(b []byte, y int) []byte { return b[y*rowBytes:][:rowBytes] }

func TestPictureKeepsBothFields(t *testing.T) {
	var p picture
	p.reset(Preset480i)
	even, odd := numbered(Width, 240, 0x11), numbered(Width, 240, 0x22)
	if err := p.presentField(0, even); err != nil {
		t.Fatal(err)
	}
	if err := p.presentField(1, odd); err != nil {
		t.Fatal(err)
	}
	s := &scanout{mem: make([]byte, 480*rowBytes), pitch: rowBytes, bpp: 3}
	if p.shownBy(s) {
		t.Fatal("a new buffer cannot be up to date")
	}
	p.flush(s)
	if !p.shownBy(s) {
		t.Fatal("not up to date after flush")
	}
	for y := 0; y < 240; y++ {
		if !bytes.Equal(line(s.mem, 2*y), line(even, y)) || !bytes.Equal(line(s.mem, 2*y+1), line(odd, y)) {
			t.Fatalf("field line %d is in the wrong place", y)
		}
	}
	// Only the changed field is copied again.
	clear(s.mem)
	if err := p.presentField(1, even); err != nil {
		t.Fatal(err)
	}
	p.flush(s)
	if !bytes.Equal(line(s.mem, 0), make([]byte, rowBytes)) || !bytes.Equal(line(s.mem, 1), line(even, 0)) {
		t.Fatal("flush should copy just the field that changed")
	}
}

func TestPictureFrameAndReset(t *testing.T) {
	var p picture
	for _, preset := range []Preset{Preset480i, Preset240p, Preset480i} {
		p.reset(preset)
		size := Width * preset.Height() * 3
		if !bytes.Equal(p.snapshot(), make([]byte, size)) {
			t.Fatalf("%s: reset must leave a black picture", preset.Name)
		}
		frame := numbered(Width, preset.Height(), 0x33)
		if err := p.presentFrame(frame); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(p.snapshot(), frame) {
			t.Fatalf("%s: frame not stored", preset.Name)
		}
		if p.presentFrame(frame[1:]) == nil || p.presentField(0, frame[1:]) == nil {
			t.Fatalf("%s: wrong sizes must be refused", preset.Name)
		}
	}
	if p.presentField(2, make([]byte, 240*rowBytes)) == nil {
		t.Fatal("field 2 must be refused in 480i")
	}
	p.reset(Preset240p)
	field := numbered(Width, 240, 0x44)
	if err := p.presentField(7, field); err != nil {
		t.Fatalf("240p ignores the field number: %v", err)
	}
	if !bytes.Equal(p.snapshot(), field) {
		t.Fatal("a 240p field is the whole picture")
	}
}

func TestPictureFlushFormats(t *testing.T) {
	var p picture
	p.reset(Preset240p)
	src := numbered(Width, 240, 0x55)
	if err := p.presentFrame(src); err != nil {
		t.Fatal(err)
	}
	for _, bpp := range []int{3, 4} {
		pitch := Width*bpp + 64
		s := &scanout{mem: make([]byte, 240*pitch), pitch: pitch, bpp: bpp}
		p.flush(s)
		for y := 0; y < 240; y++ {
			for x := 0; x < Width; x++ {
				if got, want := s.mem[y*pitch+x*bpp:][:3], src[(y*Width+x)*3:][:3]; !bytes.Equal(got, want) {
					t.Fatalf("%d bytes per pixel: pixel %d,%d is %v, want %v", bpp, x, y, got, want)
				}
			}
		}
	}
}

func BenchmarkFlushBothFields(b *testing.B) {
	for _, bpp := range []int{3, 4} {
		b.Run(map[int]string{3: "RGB888", 4: "XRGB8888"}[bpp], func(b *testing.B) {
			var p picture
			p.reset(Preset480i)
			s := &scanout{mem: make([]byte, 480*Width*bpp), pitch: Width * bpp, bpp: bpp}
			for b.Loop() {
				s.holding = [2]uint64{}
				p.flush(s)
			}
		})
	}
}
