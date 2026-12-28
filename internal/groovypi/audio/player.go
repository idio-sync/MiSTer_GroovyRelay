// Package audio plays the PCM a Groovy sender delivers. Player buffers it,
// keeps the buffered time steady against the drift between the sender's and
// the sound device's clocks, and carries on without sound when no device can
// be opened. OpenALSA is the real output, on Linux.
package audio

import (
	"errors"
	"log/slog"
	"sync"
	"time"
)

const (
	// maxExtraDelay is the top of the audio_delay_ms range. The queue is held
	// in memory, so an absurd setting must not size it.
	maxExtraDelay = 500 * time.Millisecond

	reopenInterval = 2 * time.Second
)

// ErrUnderrun is returned by Output.Write when the device ran out of audio and
// stopped. The output has recovered and accepts further writes; the Player
// refills its buffer first.
var ErrUnderrun = errors.New("audio device underrun")

// Output is an open sound device. The Player calls all methods from a single
// goroutine, so implementations need no locking.
type Output interface {
	Write(pcm []byte) (frames int, err error) // S16LE interleaved, may block
	// Delay reports the frames queued in the device. Zero means it has nothing
	// left to play.
	Delay() (frames int, err error)
	// Close silences the device at once, discarding what it still holds.
	Close() error
}

// Opener opens a sound device for one session's format.
type Opener func(device string, rate, channels int) (Output, error)

// Player plays one session's audio at a time. Its methods are safe for
// concurrent use and, except for Close, never wait for the device.
//
// One goroutine owns the Output: it opens, writes and closes it. Everything
// shared with that goroutine is guarded by mu, which is never held across a
// device call.
type Player struct {
	open        Opener
	device      string
	extraDelay  time.Duration
	now         func() time.Time
	reopenAfter time.Duration

	wake chan struct{} // capacity 1: a session started or audio arrived
	quit chan struct{}
	done chan struct{} // the goroutine has returned

	mu     sync.Mutex
	sess   *session // nil when no audio session is active
	closed bool
}

// session is one Start..Stop span. Fields are guarded by Player.mu, except
// over, which is only ever closed (once, under mu).
type session struct {
	rate, channels int
	over           chan struct{}
	q              *pcmQueue

	// failed: the device could not be used; audio is discarded until it can.
	failed bool
	// The device level when last measured. It is only measured before a write,
	// and drains by itself between measurements.
	deviceFrames int
	deviceAt     time.Time
}

// NewPlayer returns an idle Player. extraDelay postpones playback on top of
// the normal buffering; negative means none.
func NewPlayer(open Opener, device string, extraDelay time.Duration) *Player {
	p := newPlayer(open, device, extraDelay)
	go p.run()
	return p
}

func newPlayer(open Opener, device string, extraDelay time.Duration) *Player {
	if extraDelay > maxExtraDelay {
		slog.Warn("audio delay too large; using the maximum",
			"requested", extraDelay, "maximum", maxExtraDelay)
	}
	return &Player{
		open:        open,
		device:      device,
		extraDelay:  max(0, min(extraDelay, maxExtraDelay)),
		now:         time.Now,
		reopenAfter: reopenInterval,
		wake:        make(chan struct{}, 1),
		quit:        make(chan struct{}),
		done:        make(chan struct{}),
	}
}

// Start begins a session, ending any previous one. The device opens in the
// background. A zero rate or channel count means the session has no audio.
func (p *Player) Start(rate, channels int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.endLocked()
	if p.closed || rate <= 0 || channels <= 0 {
		return
	}
	p.sess = &session{
		rate:     rate,
		channels: channels,
		over:     make(chan struct{}),
		q:        newPCMQueue(rate, channels, p.extraDelay),
	}
	p.signal()
}

// Stop ends the session. Queued audio is dropped, and the device is closed as
// soon as a write in progress (at most ~10 ms of audio) returns.
func (p *Player) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.endLocked()
}

func (p *Player) endLocked() {
	if p.sess != nil {
		close(p.sess.over)
		p.sess = nil
	}
}

// Close ends the session, releases the device and stops the Player for good.
func (p *Player) Close() error {
	p.mu.Lock()
	p.endLocked()
	if !p.closed {
		p.closed = true
		close(p.quit)
	}
	p.mu.Unlock()
	<-p.done
	return nil
}

// Push queues S16LE interleaved PCM, copying it. It is ignored when there is
// no session, and discarded while the device is unusable.
func (p *Player) Push(pcm []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sess == nil || p.sess.failed {
		return
	}
	p.sess.q.push(pcm)
	p.signal()
}

// Ready reports whether the sender should send audio. It is true from Start,
// before any audio, because the sender waits for it; and while the device is
// unusable, because audio is then discarded rather than queued.
func (p *Player) Ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.sess
	if s == nil {
		return false
	}
	return s.failed || s.q.frames()+s.deviceLevel(p.now()) < s.q.high
}

// deviceLevel estimates the frames still in the device. While the sender is
// paused nothing is written and so nothing is measured; without letting the
// last figure drain, a device with a large buffer could hold Ready false
// forever.
func (s *session) deviceLevel(now time.Time) int {
	played := int64(now.Sub(s.deviceAt)) * int64(s.rate) / int64(time.Second)
	return int(max(0, int64(s.deviceFrames)-max(0, played)))
}

func (p *Player) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *Player) run() {
	defer close(p.done)
	for {
		p.mu.Lock()
		s := p.sess
		p.mu.Unlock()
		if s != nil {
			p.runSession(s)
			continue // the next session may already be waiting
		}
		select {
		case <-p.wake:
		case <-p.quit:
			return
		}
	}
}

// runSession returns when s is over. Until then it keeps trying to have the
// device open: a USB DAC may be unplugged and plugged back in.
func (p *Player) runSession(s *session) {
	defer p.logSession(s)
	complained, recovered := false, false
	for !s.isOver() {
		err := p.playOnce(s, func() {
			if complained && !recovered {
				recovered = true
				slog.Info("audio output available again", "device", p.device)
			}
		})
		if err == nil {
			return
		}
		p.mu.Lock()
		s.failed = true
		s.q.clear()
		s.deviceFrames = 0
		p.mu.Unlock()
		// Only once per session: this repeats for as long as it is broken.
		if !complained {
			complained = true
			slog.Warn("audio output unavailable; continuing without sound",
				"device", p.device, "rate", s.rate, "channels", s.channels,
				"retry_every", p.reopenAfter, "err", err)
		}
		retry := time.NewTimer(p.reopenAfter)
		select {
		case <-retry.C:
		case <-s.over:
			retry.Stop()
		}
	}
}

// playOnce opens the device and plays until the session is over (nil) or the
// device fails.
func (p *Player) playOnce(s *session, opened func()) error {
	out, err := p.open(p.device, s.rate, s.channels)
	if err != nil {
		return err
	}
	defer func() {
		if err := out.Close(); err != nil {
			slog.Debug("audio output close", "device", p.device, "err", err)
		}
	}()
	p.mu.Lock()
	s.failed = false
	p.mu.Unlock()
	opened()
	for !s.isOver() {
		wrote, err := p.step(s, out)
		if err != nil {
			return err
		}
		if wrote {
			continue
		}
		select {
		case <-p.wake:
		case <-s.over:
		}
	}
	return nil
}

// step writes the next chunk, if one is due.
func (p *Player) step(s *session, out Output) (wrote bool, err error) {
	device, err := out.Delay()
	if err != nil {
		return false, err
	}
	p.mu.Lock()
	if p.sess != s {
		p.mu.Unlock()
		return false, nil
	}
	pcm := s.q.next(device) // q.out, which only this goroutine touches
	// Count the chunk as in the device from now on: it has left the queue, and
	// Ready must not lose sight of it while Write blocks.
	s.deviceFrames = device + len(pcm)/s.q.frameBytes
	s.deviceAt = p.now()
	p.mu.Unlock()

	for rest := pcm; len(rest) > 0 && !s.isOver(); {
		n, err := out.Write(rest)
		if errors.Is(err, ErrUnderrun) {
			// The remainder is dropped with the gap it belongs to.
			p.mu.Lock()
			s.q.underrun()
			s.deviceFrames = 0
			p.mu.Unlock()
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if n <= 0 {
			return false, errors.New("audio device accepted no data")
		}
		rest = rest[min(len(rest), n*s.q.frameBytes):]
	}
	return len(pcm) > 0, nil
}

func (s *session) isOver() bool {
	select {
	case <-s.over:
		return true
	default:
		return false
	}
}

func (p *Player) logSession(s *session) {
	p.mu.Lock()
	st := s.q.stats
	p.mu.Unlock()
	slog.Info("audio session ended", "rate", s.rate, "channels", s.channels,
		"frames", st.pushed, "drift_dropped", st.dropped, "drift_repeated", st.repeated,
		"underruns", st.underruns, "resyncs", st.resyncs)
}
