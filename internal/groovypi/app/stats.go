package app

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/audio"
)

// maxMissing is how far a frame number may jump and still count as fields that
// did not arrive. More is a sender that numbers anew.
const maxMissing = 600

type fieldOutcome uint8

const (
	fieldNext    fieldOutcome = iota // visible at the next refresh
	fieldLater                       // its lines are scanned one refresh later
	fieldDropped                     // not shown
)

// sessionStats counts what became of a session's fields. What was lost on the
// way and the withheld ACKs are in the engine's own log lines.
type sessionStats struct {
	active, sound bool
	started       time.Time

	// next and later show the field relation. In 480i one of them stands still;
	// if both grow, fields arrive around the moment the display takes them.
	next, later, dropped uint64
	// missing counts frame numbers for which no field came: lost datagrams, but
	// also fields the sender skipped or repeated.
	missing   uint64
	lastFrame uint32
	haveFrame bool
}

func (a *App) countField(frame uint32, outcome fieldOutcome) {
	a.statsMu.Lock()
	defer a.statsMu.Unlock()
	st := &a.stats
	if step := frame - st.lastFrame; st.haveFrame && 1 < step && step <= maxMissing {
		st.missing += uint64(step - 1)
	}
	st.haveFrame, st.lastFrame = true, frame
	switch outcome {
	case fieldNext:
		st.next++
	case fieldLater:
		st.later++
	case fieldDropped:
		st.dropped++
	}
}

// logStats writes a line every now and then while a session runs, so that a log
// sent back by a user shows when something went wrong. It has a goroutine of
// its own to stay out of the receive goroutine's way.
func (a *App) logStats(ctx context.Context) {
	tick := time.NewTicker(a.statsEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		a.statsMu.Lock()
		st := a.stats
		a.statsMu.Unlock()
		if st.active {
			slog.Info("casting", a.statsAttrs(st)...)
		}
	}
}

func (a *App) statsAttrs(st sessionStats) []any {
	at := a.r.Raster()
	return []any{
		"seconds", int(time.Since(st.started).Seconds()),
		"fields_shown", st.next + st.later,
		"shown_next_refresh", st.next,
		"shown_one_later", st.later,
		"fields_missing", st.missing,
		"fields_dropped", st.dropped,
		"display_refreshes", at.Seq,
		"audio", a.sound.state(st.sound),
		"audio_underruns", a.sound.underruns.Load(),
	}
}

// soundWatch notes what happens to the sound output, which the Player itself
// only logs at the end of a session.
type soundWatch struct {
	opened, failed, playing atomic.Bool
	underruns               atomic.Uint64
}

func (w *soundWatch) begin() {
	w.opened.Store(false)
	w.failed.Store(false)
	w.playing.Store(false)
	w.underruns.Store(0)
}

func (w *soundWatch) state(wanted bool) string {
	switch {
	case !wanted:
		return "off"
	case w.failed.Load():
		return "no device"
	case w.playing.Load():
		return "playing"
	case w.opened.Load():
		return "waiting for sound"
	}
	return "opening"
}

func (w *soundWatch) opener(open audio.Opener) audio.Opener {
	return func(device string, rate, channels int) (audio.Output, error) {
		out, err := open(device, rate, channels)
		w.failed.Store(err != nil)
		if err != nil {
			return nil, err
		}
		w.opened.Store(true)
		return &watchedOutput{Output: out, w: w}, nil
	}
}

// watchedOutput passes everything on. Only the Player's goroutine uses it.
type watchedOutput struct {
	audio.Output
	w       *soundWatch
	running bool // written to since it last ran dry
}

func (o *watchedOutput) Write(pcm []byte) (int, error) {
	n, err := o.Output.Write(pcm)
	switch {
	case errors.Is(err, audio.ErrUnderrun):
		o.ranDry()
	case err != nil:
		o.w.failed.Store(true)
	case n > 0:
		o.running = true
		o.w.playing.Store(true)
	}
	return n, err
}

func (o *watchedOutput) Delay() (int, error) {
	n, err := o.Output.Delay()
	switch {
	case err != nil:
		o.w.failed.Store(true)
	case n <= 0 && o.running:
		o.ranDry()
	}
	return n, err
}

func (o *watchedOutput) ranDry() {
	o.running = false
	o.w.playing.Store(false)
	o.w.underruns.Add(1)
}
