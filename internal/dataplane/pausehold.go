package dataplane

import (
	"errors"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/osd"
)

// Pause hold keeps the last frame on the CRT while a session is paused.
//
// A plain pause cancels the plane, whose exit sends CMD_CLOSE; the Groovy
// core then resets its video and may bring up its screensaver. HoldStill
// instead turns the running plane into a still: it stops the ffmpeg child
// (no more audio, no more decoding), freezes Position, and keeps sending
// the last frame it pulled every field, with the live OSD stamped on top.
// The core never sees a CLOSE or a new INIT, so the picture stays put.
//
// A held plane ends one of three ways:
//   - cancelled after SkipCloseOnCancel: no CLOSE, so the next session's
//     INIT (resume, seek, or another cast) takes over from the still;
//   - cancelled without it (Stop): CLOSE, as for any cancelled plane;
//   - its hold limit runs out: CLOSE, and Run returns ErrPauseHoldExpired,
//     handing the CRT back to the core before a static picture can mark
//     the tube.

// ErrPauseHoldExpired is Run's result when a pause hold reached its limit
// and released the CRT. The session it belonged to is still paused.
var ErrPauseHoldExpired = errors.New("pause hold expired")

// holdRequestTimeout bounds how long HoldStill waits for the tick loop,
// which serves requests between fields (a few ms, or one congestion wait).
const holdRequestTimeout = 250 * time.Millisecond

type holdRequest struct {
	maxHold time.Duration
	reply   chan bool // buffered(1): the tick loop never blocks on it
}

// HoldStill asks the running plane to hold its last frame on the CRT for up
// to maxHold (0 = no limit) and reports whether it did. It fails, leaving
// the plane playing, before the tick loop has started or pulled a frame (a
// pause during startup), after Run has exited, or if the tick loop does
// not answer in time. Calling it on a plane that is already holding
// reports true and leaves the original limit in place.
func (p *Plane) HoldStill(maxHold time.Duration) bool {
	if !p.inTickLoop.Load() {
		return false
	}
	req := holdRequest{maxHold: maxHold, reply: make(chan bool, 1)}
	timeout := time.NewTimer(holdRequestTimeout)
	defer timeout.Stop()
	select {
	case p.holdReq <- req:
	case <-p.done:
		return false
	case <-timeout.C:
		return false
	}
	select {
	case ok := <-req.reply:
		return ok
	case <-p.done:
		return false
	}
}

// SkipCloseOnCancel makes a held plane exit without sending CLOSE when its
// context is cancelled, so the still stays on the CRT until the next
// session's INIT. It has no effect on a plane that is not holding.
func (p *Plane) SkipCloseOnCancel() { p.keepRasterOnExit.Store(true) }

// retainLastFrame keeps fb as the frame a pause hold would show and returns
// the frame it replaces to the pool. Tick goroutine only.
func (p *Plane) retainLastFrame(fb *FrameBuf) {
	if p.lastFrame != nil {
		p.framePool.Put(p.lastFrame)
	}
	p.lastFrame = fb
}

// fieldPayload returns the BLIT payload for one field of frame with the OSD
// stamped on it, without modifying frame: an interlaced field is extracted
// into fieldScratch and stamped there; a progressive frame is copied into
// osdScratch only when the OSD has something to draw. Keeping frame clean
// is what lets a pause hold reuse it without baking in a stale overlay.
func (p *Plane) fieldPayload(frame []byte, videoHeight int, field uint8, now time.Time) []byte {
	if p.cfg.Modeline.Interlaced() {
		ExtractFieldFromFrameInto(p.fieldScratch, frame,
			p.cfg.FieldWidth, videoHeight, p.cfg.BytesPerPixel, field)
		p.stampOSD(p.fieldScratch, now)
		return p.fieldScratch
	}
	if !p.osdWouldDraw(now) {
		return frame
	}
	if len(p.osdScratch) < len(frame) {
		p.osdScratch = make([]byte, len(frame))
	}
	payload := p.osdScratch[:len(frame)]
	copy(payload, frame)
	p.stampOSD(payload, now)
	return payload
}

// osdWouldDraw reports whether stampOSD would change a payload at now.
// The clock is drawn only under the channel banner, so Showing covers it.
func (p *Plane) osdWouldDraw(now time.Time) bool {
	if p.cfg.OSD == nil || p.cfg.BytesPerPixel != 3 || p.cfg.FieldWidth <= 0 {
		return false
	}
	return p.cfg.OSD.Showing(now) != (osd.Showing{})
}
