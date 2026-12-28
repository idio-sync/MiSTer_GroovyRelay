package app

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/idle"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/render"
)

// RunFieldTest shows the field-order test pattern until ctx ends, which returns
// nil, or the display fails. It closes r.
func RunFieldTest(ctx context.Context, r render.Renderer, p render.Preset, swapFields bool) (err error) {
	defer func() {
		if closeErr := r.Close(); closeErr != nil {
			slog.Warn("closing the display", "err", closeErr)
		}
	}()
	if err := r.SetMode(p); err != nil {
		return fmt.Errorf("start the display: %w", err)
	}
	slog.Info("showing the field test", "mode", p.Name, "swap_fields", swapFields)

	swap := swapFields && p.Modeline.Interlaced()
	frame := make([]byte, rowBytes*p.Height())
	tmp := make([]byte, rowBytes)
	var last, skipped uint64
	lastLog := time.Now()
	for {
		at := r.Raster()
		if at.Seq > last+1 {
			skipped += at.Seq - last - 1 // these repeated an old picture
		}
		last = at.Seq
		idle.DrawFieldTest(frame, render.Width, p.Height(), patternRefresh(at, p, swap))
		if swap {
			swapLines(frame, tmp)
		}
		if err := r.PresentFrame(frame); err != nil {
			return fmt.Errorf("show the field test: %w", err)
		}
		if time.Since(lastLog) >= statsInterval {
			lastLog = time.Now()
			slog.Info("field test", "refreshes", at.Seq, "refreshes_skipped", skipped)
		}
		if err := r.WaitRefresh(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("wait for the display: %w", err)
		}
	}
}

// patternRefresh numbers the refresh after at, the one a frame presented now is
// seen in, such that its lowest bit is the parity of the pattern's lines that
// are visible then. It follows Raster.Field at every refresh and never assumes
// how Seq relates to it: Field can be corrected while running, and showing it
// to be wrong is what the test is for.
func patternRefresh(at render.Raster, p render.Preset, swap bool) uint64 {
	n := at.Seq + 1
	if !p.Modeline.Interlaced() {
		return n
	}
	visible := uint64(at.Field ^ 1)
	if swap {
		visible ^= 1 // the pattern's even lines are on the odd raster lines
	}
	if n&1 != visible {
		n++
	}
	return n
}
