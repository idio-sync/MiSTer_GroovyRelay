// Package render puts decoded fields on the CRT. It holds the two output
// presets, the picture that fields are composed into, the clock that says where
// the beam is, and a KMS renderer for the Pi plus a fake one for tests.
package render

import (
	"context"
	"errors"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
)

// Width is the active width of both presets, in pixels.
const Width = 720

const (
	bytesPerPixel = 3 // B, G, R
	rowBytes      = Width * bytesPerPixel
)

var (
	// ErrNoMode is returned by calls that need an output mode before SetMode
	// has succeeded, and by presents that arrive while a mode is being set.
	ErrNoMode = errors.New("render: no output mode is active")
	// ErrClosed is returned after Close.
	ErrClosed = errors.New("render: renderer is closed")
	// ErrNeedsPatchedKernel is returned by SetMode when the kernel refuses
	// 480i, which is what a stock Raspberry Pi kernel does on this output.
	ErrNeedsPatchedKernel = errors.New("render: the kernel refused 480i on this output; the GroovyPi patched kernel is needed (stock vc4 rejects interlaced DPI modes)")
)

// Preset is one of the output modes the receiver can drive.
type Preset struct {
	Name     string          // "480i" or "240p"
	Modeline groovy.Modeline // groovy.NTSC480i60 / groovy.NTSC240p60
}

// The two presets. Both use the relay's own timings.
var (
	Preset480i = Preset{Name: "480i", Modeline: groovy.NTSC480i60}
	Preset240p = Preset{Name: "240p", Modeline: groovy.NTSC240p60}
)

// Height is the number of lines in the full picture: 480 or 240.
func (p Preset) Height() int { return int(p.Modeline.VActive) }

// FieldHeight is the number of lines in one refresh: 240 for both presets.
func (p Preset) FieldHeight() int { return p.Modeline.FieldHeight() }

func (p Preset) interlaced() bool { return p.Modeline.Interlaced() }

// lines is the number of raster lines per refresh, blanking included. A 480i
// field is really 262.5 lines; Raster rounds it down.
func (p Preset) lines() int {
	return groovy.FieldLines(p.Modeline.VTotal, p.Modeline.Interlace)
}

// Limits of what a preset accepts, all inclusive.
const (
	minRate, maxRate                   = 57.0, 61.0
	min480iLines, max480iLines         = 400, 525
	min240pLines, max240pLines         = 200, 288
	rateSlack                  float64 = 1e-6 // so 57 and 61 Hz survive float rounding
)

// SelectPreset picks the output preset for a sender's mode. ok is false when
// the mode is unsupported.
func SelectPreset(ml groovy.Modeline) (p Preset, ok bool) {
	rate := ml.FieldRate()
	if rate < minRate-rateSlack || rate > maxRate+rateSlack || ml.HActive == 0 {
		return Preset{}, false
	}
	switch {
	case ml.Interlaced() && ml.VActive >= min480iLines && ml.VActive <= max480iLines:
		return Preset480i, true
	case !ml.Interlaced() && ml.VActive >= min240pLines && ml.VActive <= max240pLines:
		return Preset240p, true
	}
	return Preset{}, false
}

// Raster is where the output beam is now.
//
// A refresh starts where the previous one's picture ends, so its first lines
// are vertical blanking and its last 240 are the picture. That is the moment
// the display hardware reports, and the moment a newly presented picture takes
// over, so Seq and Field change exactly when what is shown can change.
type Raster struct {
	Seq   uint64 // refreshes since SetMode; one per field in 480i
	Line  int    // line within this refresh, 0..Lines-1
	Lines int    // lines per refresh, rounded down: 262 for 480i, 263 for 240p
	Field uint8  // field being scanned (0 even lines, 1 odd); 0 in 240p
}

// Renderer drives the CRT. All methods are safe for concurrent use.
type Renderer interface {
	// SetMode switches output, clears to black and restarts Raster.Seq. It may
	// block. If the output refuses the mode, the one before it stays active.
	SetMode(p Preset) error
	// PresentField stores one field (Width*FieldHeight*3 bytes, B,G,R) into its
	// own lines of the picture; it is visible from the next refresh. It copies,
	// and never blocks on the display. In 240p field is ignored.
	PresentField(field uint8, bgr []byte) error
	// PresentFrame replaces the whole picture (Width*Height*3 bytes, B,G,R).
	PresentFrame(bgr []byte) error
	// Raster reports where the beam is now.
	Raster() Raster
	// Ready reports whether a mode is active and the display is refreshing.
	Ready() bool
	// WaitRefresh returns after the next refresh starts, or ctx ends.
	WaitRefresh(ctx context.Context) error
	// Close puts the display back as it was found and releases it.
	Close() error
}
