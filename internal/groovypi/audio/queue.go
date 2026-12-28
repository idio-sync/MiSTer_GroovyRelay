package audio

import "time"

const (
	bytesPerSample = 2 // S16LE

	// Queue levels, before extraDelay is added. The sender delivers audio in
	// bursts of one field (~17 ms), so the level swings by that much between
	// arrivals; prefillTime leaves room for one burst plus network jitter.
	prefillTime   = 40 * time.Millisecond
	highWaterTime = 100 * time.Millisecond
	// A sender that honours the audio-ready bit overshoots the high-water mark
	// by a field or two at most. Beyond this limit it is not listening, and
	// correcting one frame at a time would take minutes.
	hardLimitTime = 200 * time.Millisecond

	// chunkTime is how much is handed to the device per write. It bounds how
	// long a write blocks, and so how long Stop takes to silence the device.
	chunkTime = 10 * time.Millisecond

	// Drift correction drops or repeats single frames, at most one in
	// minCorrectionSpacing. The rate is proportional to the level error and
	// saturates at fullCorrectionTime, so an ordinary clock mismatch
	// (~100 ppm) settles about 1 ms from the target.
	minCorrectionSpacing = 500
	fullCorrectionTime   = 20 * time.Millisecond

	// levelSmoothing is the weight of one arrival in the averaged level: about
	// half a second at 60 arrivals per second, long enough that late or
	// bunched packets are not mistaken for drift.
	levelSmoothing = 1.0 / 32
)

// queueStats counts what the queue did to the audio, for the session log.
type queueStats struct {
	pushed, dropped, repeated uint64 // frames; dropped and repeated by drift control
	underruns, resyncs        uint64 // events
}

// pcmQueue holds received PCM until the device needs it and decides how much
// to release, so that queue plus device stays at the target level. It knows
// nothing of locking, time or devices: the Player supplies those.
//
// All levels are in frames (one sample for every channel).
type pcmQueue struct {
	frameBytes int
	target     int // level at which playback starts, and which drift control holds
	high       int // sender is told to pause above this
	hard       int // audio is discarded above this
	chunk      int // most frames released at once
	fullError  float64

	buf  []byte // queued PCM is buf[head:]
	head int

	playing  bool    // false while filling to target
	released bool    // something was released since playback (re)started
	arrived  bool    // audio arrived since the level was last sampled
	level    float64 // averaged queue+device level just after an arrival
	debt     float64 // corrections owed: +1 = drop a frame, -1 = repeat one

	out   []byte // returned by next; reused
	stats queueStats
}

func newPCMQueue(rate, channels int, extraDelay time.Duration) *pcmQueue {
	frames := func(d time.Duration) int {
		return int(int64(d) * int64(rate) / int64(time.Second))
	}
	return &pcmQueue{
		frameBytes: channels * bytesPerSample,
		target:     frames(prefillTime + extraDelay),
		high:       frames(highWaterTime + extraDelay),
		hard:       frames(hardLimitTime + extraDelay),
		chunk:      max(1, frames(chunkTime)),
		fullError:  float64(max(1, frames(fullCorrectionTime))),
	}
}

func (q *pcmQueue) frames() int { return (len(q.buf) - q.head) / q.frameBytes }

func (q *pcmQueue) clear() {
	q.buf, q.head = q.buf[:0], 0
	q.playing = false
}

// push copies pcm into the queue. A trailing partial frame is discarded so
// that it cannot swap the channels of everything after it.
func (q *pcmQueue) push(pcm []byte) {
	n := len(pcm) / q.frameBytes
	if n == 0 {
		return
	}
	if q.head > 0 {
		// Reclaim the consumed space, or buf would grow for the whole session.
		q.buf = q.buf[:copy(q.buf, q.buf[q.head:])]
		q.head = 0
	}
	q.buf = append(q.buf, pcm[:n*q.frameBytes]...)
	q.arrived = true
	q.stats.pushed += uint64(n)
	// next applies the hard limit too, but is not called while the device is
	// still opening or has stopped taking data.
	if q.frames() > q.hard {
		q.resync(q.frames() - q.target)
	}
}

// dropOldest discards up to n frames from the front of the queue.
func (q *pcmQueue) dropOldest(n int) {
	n = max(0, min(n, q.frames()))
	q.head += n * q.frameBytes
}

func (q *pcmQueue) resync(excess int) {
	q.dropOldest(excess)
	q.stats.resyncs++
	q.level, q.debt = float64(q.target), 0
}

// underrun returns to filling. The device has run dry, so resuming with
// whatever arrives next would leave it on the edge of running dry again.
func (q *pcmQueue) underrun() {
	q.stats.underruns++
	q.playing = false
}

// next returns the PCM to write now, given how many frames the device still
// holds, or nil if there is nothing to write until more audio arrives. The
// result is valid until the following call.
func (q *pcmQueue) next(device int) []byte {
	if q.playing && q.released && device <= 0 {
		q.underrun()
	}
	total := q.frames() + device
	if !q.playing {
		if q.frames() == 0 || total < q.target {
			return nil
		}
		// Start with exactly the target queued, whatever built up meanwhile:
		// it is silent now, so nobody hears the cut.
		q.dropOldest(total - q.target)
		q.playing, q.released = true, false
		q.arrived = false
		q.level, q.debt = float64(q.target), 0
	} else if total > q.hard {
		q.resync(total - q.target)
	} else if q.arrived {
		q.arrived = false
		q.level += (float64(total) - q.level) * levelSmoothing
	}

	n := min(q.frames(), q.chunk)
	if n == 0 {
		return nil
	}
	q.released = true
	pcm := q.buf[q.head : q.head+n*q.frameBytes]
	q.head += len(pcm)

	// Accumulating the fractional corrections averages out measurement noise
	// and spaces the audible ones evenly.
	errFrac := max(-1, min(1, (q.level-float64(q.target))/q.fullError))
	q.debt += errFrac * float64(n) / minCorrectionSpacing
	switch {
	case q.debt >= 1 && n > 1:
		q.debt--
		q.stats.dropped++
		pcm = pcm[:len(pcm)-q.frameBytes]
		q.out = append(q.out[:0], pcm...)
	case q.debt <= -1:
		q.debt++
		q.stats.repeated++
		q.out = append(q.out[:0], pcm...)
		q.out = append(q.out, pcm[len(pcm)-q.frameBytes:]...)
	default:
		q.out = append(q.out[:0], pcm...)
	}
	return q.out
}
