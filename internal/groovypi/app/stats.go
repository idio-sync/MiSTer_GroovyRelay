package app

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/audio"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovyrecv"
)

type fieldOutcome uint8

const (
	fieldNext    fieldOutcome = iota // visible at the next refresh
	fieldLater                       // its lines are scanned one refresh later
	fieldDropped                     // not shown
)

// sessionStats counts what became of a session's fields once they were here.
// What happened to them on the way is in groovyrecv.Stats.
type sessionStats struct {
	active  bool
	sender  netip.AddrPort
	started time.Time
	sound   *soundWatch // nil = the session has no sound

	// next and later show the field relation. In 480i one of them stands still;
	// if both grow, fields arrive around the moment the display takes them.
	next, later, dropped uint64
}

func (a *App) countField(outcome fieldOutcome) {
	a.statsMu.Lock()
	defer a.statsMu.Unlock()
	switch outcome {
	case fieldNext:
		a.stats.next++
	case fieldLater:
		a.stats.later++
	case fieldDropped:
		a.stats.dropped++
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
		active, attrs := a.stats.active, a.statsAttrs()
		a.statsMu.Unlock()
		if active {
			slog.Info("casting", attrs...)
		}
	}
}

// statsAttrs describes the running session. All figures count from its start,
// except refreshes_since_mode_set, as a mode often outlives a session. Call it
// with statsMu held: SessionEnd takes that too, and the engine's figures only
// start over after SessionEnd, so they belong to the same session.
func (a *App) statsAttrs() []any {
	st := a.stats
	var rx groovyrecv.Stats
	if a.recv != nil {
		rx = a.recv.Stats()
	}
	sound, underruns := "off", uint64(0)
	if st.sound != nil {
		sound, underruns = st.sound.state(), st.sound.underruns.Load()
	}
	return []any{
		"sender", st.sender.String(),
		"seconds", int(time.Since(st.started).Seconds()),
		"fields_shown", st.next + st.later,
		"shown_next_refresh", st.next,
		"shown_one_later", st.later,
		"fields_dropped", st.dropped,
		// These two rise when the network loses datagrams.
		"fields_damaged", rx.DamagedFields,
		"acks_withheld", rx.ACKsWithheld,
		// These two rise when the sender's source stalls or is slow, the first
		// also when a field is lost altogether.
		"frame_numbers_skipped", rx.SkippedFrames,
		"fields_repeated", rx.Duplicates,
		"refreshes_since_mode_set", a.r.Raster().Seq,
		"audio", sound,
		"audio_underruns", underruns,
	}
}

// soundWatch notes what happens to one session's sound output, which the Player
// itself only logs at the end of a session.
type soundWatch struct {
	now       atomic.Int32 // one of the sound constants
	underruns atomic.Uint64
}

const (
	soundOpening int32 = iota
	soundNoDevice
	soundWaiting
	soundPlaying
)

func (w *soundWatch) state() string {
	switch w.now.Load() {
	case soundNoDevice:
		return "no device"
	case soundWaiting:
		return "waiting for sound"
	case soundPlaying:
		return "playing"
	}
	return "opening"
}

// watched makes the outputs that open returns report to the soundWatch of the
// session they were opened for. The Player can still be busy with one session's
// output when the next session has begun.
//
// If it starts to open one for a session at the very moment the next begins, that
// reports to the new session, but only until the Player closes it unused and
// opens the right one.
func (a *App) watched(open audio.Opener) audio.Opener {
	return func(device string, rate, channels int) (audio.Output, error) {
		w := a.sound.Load()
		out, err := open(device, rate, channels)
		if err != nil {
			w.now.Store(soundNoDevice)
			return nil, err
		}
		w.now.Store(soundWaiting)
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
		o.w.now.Store(soundNoDevice)
	case n > 0:
		o.running = true
		o.w.now.Store(soundPlaying)
	}
	return n, err
}

func (o *watchedOutput) Delay() (int, error) {
	n, err := o.Output.Delay()
	switch {
	case err != nil:
		o.w.now.Store(soundNoDevice)
	case n <= 0 && o.running:
		o.ranDry()
	}
	return n, err
}

func (o *watchedOutput) ranDry() {
	o.running = false
	o.w.now.Store(soundWaiting)
	o.w.underruns.Add(1)
}
