package audio

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"
)

// ramp returns n stereo frames numbered from first, so that lost, repeated and
// channel-swapped frames can be recognised.
func ramp(first, n int) []byte {
	b := make([]byte, 0, n*4)
	for i := range n {
		v := uint32(first+i) & 0x7fffffff
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	return b
}

func frameNumbers(pcm []byte) []int {
	out := make([]int, 0, len(pcm)/4)
	for ; len(pcm) >= 4; pcm = pcm[4:] {
		out = append(out, int(binary.LittleEndian.Uint32(pcm)))
	}
	return out
}

// sim runs a Player against a sender and a device in simulated time. It calls
// step directly instead of running the Player's goroutine, and only when a
// chunk fits, which is when a real blocking Write would return.
type sim struct {
	t          *testing.T
	p          *Player
	now        time.Time
	rate       float64 // device frames per second
	capacity   float64
	level      float64 // in the device
	running    bool
	got        []int // frame numbers written
	sent       int
	sendCarry  float64
	lastArrive time.Duration
	elapsed    time.Duration
	ignoresACK bool
	underruns  int
	minT, maxT float64 // extremes of queue+device since the last resetRange
}

const (
	simTick  = time.Millisecond
	fieldGap = 16683 * time.Microsecond
)

func newSim(t *testing.T, extra time.Duration, ppm float64) *sim {
	s := &sim{t: t, now: time.Unix(0, 0), rate: 48000 * (1 + ppm/1e6), capacity: 3840}
	s.p = newPlayer(nil, "", extra)
	s.p.now = func() time.Time { return s.now }
	s.p.Start(48000, 2)
	s.resetRange()
	return s
}

func (s *sim) Write(pcm []byte) (int, error) {
	f := frameNumbers(pcm)
	s.got = append(s.got, f...)
	s.level += float64(len(f))
	s.running = true
	return len(f), nil
}
func (s *sim) Delay() (int, error) { return int(math.Ceil(s.level)), nil }
func (s *sim) Close() error        { return nil }

func (s *sim) resetRange() { s.minT, s.maxT = math.Inf(1), math.Inf(-1) }
func (s *sim) total() float64 {
	return s.level + float64(s.p.sess.q.frames())
}

// run advances time, with the sender delivering one field of audio per field
// while the Player is ready, as the relay does.
func (s *sim) run(d time.Duration, sending bool) {
	s.t.Helper()
	for end := s.elapsed + d; s.elapsed < end; {
		s.elapsed += simTick
		s.now = s.now.Add(simTick)
		if s.running {
			s.level -= simTick.Seconds() * s.rate
			if s.level <= 0 {
				s.level, s.running = 0, false
				s.underruns++
			}
		}
		if sending && s.elapsed-s.lastArrive >= fieldGap {
			s.lastArrive += fieldGap * ((s.elapsed - s.lastArrive) / fieldGap)
			s.sendCarry += fieldGap.Seconds() * 48000
			n := int(s.sendCarry)
			s.sendCarry -= float64(n)
			if s.ignoresACK || s.p.Ready() {
				s.p.Push(ramp(s.sent, n))
			}
			s.sent += n
		}
		for s.level+480 < s.capacity {
			wrote, err := s.p.step(s.p.sess, s)
			if err != nil {
				s.t.Fatal(err)
			}
			if !wrote {
				break
			}
		}
		s.minT, s.maxT = min(s.minT, s.total()), max(s.maxT, s.total())
	}
}

func ms(f float64) float64 { return f / 48 }

func TestReadyBeforeAudioAndPlaybackStartsAtPrefill(t *testing.T) {
	for _, extra := range []time.Duration{-time.Second, 0, 200 * time.Millisecond, 500 * time.Millisecond} {
		s := newSim(t, extra, 0)
		if !s.p.Ready() {
			t.Fatal("not ready at session start")
		}
		target := 40 + float64(max(0, extra)/time.Millisecond)
		s.run(time.Duration(target)*time.Millisecond-5*time.Millisecond, true)
		if len(s.got) != 0 {
			t.Errorf("extra %v: started early", extra)
		}
		s.run(30*time.Millisecond, true)
		if len(s.got) == 0 {
			t.Fatalf("extra %v: did not start", extra)
		}
		s.resetRange()
		s.run(2*time.Second, true)
		if s.underruns != 0 || ms(s.maxT) > target+5 || ms(s.minT) < target-25 {
			t.Errorf("extra %v: %d underruns, level %.1f-%.1f ms", extra, s.underruns, ms(s.minT), ms(s.maxT))
		}
	}
}

func TestReadyFollowsHighWaterMark(t *testing.T) {
	p := newPlayer(nil, "", 100*time.Millisecond)
	now := time.Unix(0, 0)
	p.now = func() time.Time { return now }
	if p.Ready() {
		t.Error("ready with no session")
	}
	p.Start(0, 0)
	if p.Ready() {
		t.Error("ready with audio off")
	}
	p.Start(48000, 2)
	p.Push(ramp(0, 9599))
	if !p.Ready() {
		t.Error("not ready just below 200 ms")
	}
	p.Push(ramp(0, 1))
	if p.Ready() {
		t.Error("ready at 200 ms")
	}
	// Audio in the device counts too, but plays out without being measured
	// again: the sender is waiting, so nothing is written.
	p.sess.q.clear()
	p.sess.deviceFrames, p.sess.deviceAt = 48000, now
	if p.Ready() {
		t.Error("ready with 1 s in the device")
	}
	now = now.Add(850 * time.Millisecond)
	if !p.Ready() {
		t.Error("device level did not drain")
	}
	p.Stop()
	if p.Ready() {
		t.Error("ready after Stop")
	}
}

func TestDriftIsAbsorbedByIsolatedCorrections(t *testing.T) {
	for _, ppm := range []float64{0, 100, -100, 1000, -1000} {
		t.Run(fmt.Sprintf("%v ppm", ppm), func(t *testing.T) {
			t.Parallel()
			testDrift(t, ppm)
		})
	}
}

func testDrift(t *testing.T, ppm float64) {
	s := newSim(t, 0, ppm)
	s.run(time.Minute, true)
	s.resetRange()
	settled := len(s.got)
	s.run(4*time.Minute, true)
	if s.underruns != 0 || s.p.sess.q.stats.resyncs != 0 {
		t.Fatalf("%v ppm: %d underruns, %d resyncs", ppm, s.underruns, s.p.sess.q.stats.resyncs)
	}
	// The level peaks as each field arrives. That peak is held at 40 ms,
	// give or take the offset that sustains the correction rate.
	if peak, want := ms(s.maxT), 40-ppm/100; math.Abs(peak-want) > 6 {
		t.Errorf("%v ppm: peak level %.1f ms", ppm, peak)
	}
	if ms(s.minT) < 10 {
		t.Errorf("%v ppm: level fell to %.1f ms", ppm, ms(s.minT))
	}
	dropped, repeated, last := 0, 0, 0
	for i := settled; i < len(s.got); i++ {
		switch step := s.got[i] - s.got[i-1]; step {
		case 1:
			continue
		case 0:
			repeated++
		case 2:
			dropped++
		default:
			t.Fatalf("%v ppm: jump of %d frames at %d", ppm, step, i)
		}
		if last != 0 && i-last < 480 {
			t.Fatalf("%v ppm: corrections %d frames apart", ppm, i-last)
		}
		last = i
	}
	got := float64(repeated-dropped) / float64(len(s.got)-settled) * 1e6
	if math.Abs(got-ppm) > 20 {
		t.Errorf("%v ppm: corrected %.0f ppm (%d repeated, %d dropped)", ppm, got, repeated, dropped)
	}
}

func TestPauseRefillsBeforeResuming(t *testing.T) {
	s := newSim(t, 0, 0)
	s.run(time.Second, true)
	s.run(time.Minute, false)
	if s.underruns != 1 {
		t.Fatalf("underruns = %d", s.underruns)
	}
	if !s.p.Ready() {
		t.Fatal("not ready while the sender is paused")
	}
	before := len(s.got)
	s.run(20*time.Millisecond, true)
	if len(s.got) != before {
		t.Error("resumed without refilling")
	}
	s.run(5*time.Second, true)
	if s.underruns != 1 || len(s.got) == before {
		t.Errorf("after resuming: %d underruns, %d frames played", s.underruns, len(s.got)-before)
	}
}

func TestHardResyncOnlyWhenSenderIgnoresReady(t *testing.T) {
	burst := func(ignore bool) *sim {
		s := newSim(t, 0, 0)
		s.ignoresACK = ignore
		s.run(time.Second, true)
		for range 20 { // a third of a second arrives at once
			if s.ignoresACK || s.p.Ready() {
				s.p.Push(ramp(s.sent, 800))
			}
			s.sent += 800
		}
		s.run(simTick, false)
		return s
	}
	s := burst(false)
	if s.p.sess.q.stats.resyncs != 0 {
		t.Error("resynced although the sender honoured Ready")
	}
	if ms(s.total()) > 120 {
		t.Errorf("level %.0f ms", ms(s.total()))
	}
	s = burst(true)
	if s.p.sess.q.stats.resyncs == 0 || ms(s.total()) > 200 {
		t.Errorf("%d resyncs, level %.0f ms", s.p.sess.q.stats.resyncs, ms(s.total()))
	}
	// What was kept is the newest audio.
	q := s.p.sess.q
	if f := frameNumbers(q.buf[q.head:]); len(f) == 0 || f[len(f)-1] != s.sent-1 {
		t.Error("resync did not keep the newest audio")
	}
}

func TestQueueDiscardsPartialFrameAndStaysBounded(t *testing.T) {
	q := newPCMQueue(48000, 2, 0)
	q.push(append(ramp(0, 10), 1, 2, 3))
	q.push(ramp(10, 10))
	if !bytes.Equal(q.buf, ramp(0, 20)) {
		t.Error("partial frame shifted what followed")
	}
	for i := range 1000 { // no device takes anything
		q.push(ramp(i, 800))
	}
	if q.frames() > q.hard || cap(q.buf) > 4*q.hard*q.frameBytes {
		t.Errorf("%d frames queued in %d bytes", q.frames(), cap(q.buf))
	}
}

// fakeOutput is for the tests that run the Player's goroutine.
type fakeOutput struct {
	mu       sync.Mutex
	writes   bytes.Buffer
	writeErr error
	block    chan struct{} // when set, Write waits for it to close
	wrote    chan struct{} // signalled when Write is entered
	closed   chan struct{}
}

func newFakeOutput() *fakeOutput {
	return &fakeOutput{wrote: make(chan struct{}, 100), closed: make(chan struct{})}
}

func (o *fakeOutput) Write(pcm []byte) (int, error) {
	o.wrote <- struct{}{}
	if o.block != nil {
		<-o.block
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.writeErr != nil {
		return 0, o.writeErr
	}
	o.writes.Write(pcm)
	return len(pcm) / 4, nil
}
func (o *fakeOutput) Delay() (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.writes.Len() / 4, nil // never plays
}
func (o *fakeOutput) Close() error { close(o.closed); return nil }

func await(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

type openCall struct{ rate, channels int }

// startPlayer runs a Player whose opens are answered by results in turn; the
// last one repeats.
func startPlayer(t *testing.T, results ...any) (*Player, chan openCall) {
	calls := make(chan openCall, 1000)
	i := 0
	p := newPlayer(func(device string, rate, channels int) (Output, error) {
		r := results[min(i, len(results)-1)]
		i++
		calls <- openCall{rate, channels}
		if err, ok := r.(error); ok {
			return nil, err
		}
		return r.(*fakeOutput), nil
	}, "dev", 0)
	p.reopenAfter = 2 * time.Millisecond
	go p.run()
	t.Cleanup(func() { p.Close() })
	return p, calls
}

func TestStopSilencesAndStartReopensWithNewFormat(t *testing.T) {
	first, second := newFakeOutput(), newFakeOutput()
	first.block = make(chan struct{})
	p, calls := startPlayer(t, first, second)

	p.Start(48000, 2)
	if c := <-calls; c != (openCall{48000, 2}) {
		t.Errorf("opened with %v", c)
	}
	p.Push(ramp(0, 4000))
	await(t, first.wrote, "first write")
	// The device is busy with one chunk. None of these may wait for it.
	p.Push(ramp(0, 800))
	p.Ready()
	p.Stop()
	p.Start(44100, 2)
	close(first.block)
	await(t, first.closed, "first device to close")
	if n := first.writes.Len() / 4; n != 480 {
		t.Errorf("%d frames written, want only the chunk in progress", n)
	}
	if c := <-calls; c != (openCall{44100, 2}) {
		t.Errorf("reopened with %v", c)
	}
	p.Push(ramp(7000, 4000))
	await(t, second.wrote, "write to second device")

	if err := p.Close(); err != nil {
		t.Error(err)
	}
	await(t, second.closed, "second device to close")
	if f := frameNumbers(second.writes.Bytes()); f[0] < 7000 {
		t.Errorf("old session's audio (frame %d) played in the new one", f[0])
	}
	p.Close() // again, harmlessly
	p.Start(48000, 2)
	p.Push(ramp(0, 10))
	if p.Ready() {
		t.Error("ready after Close")
	}
}

func TestReadyAndDiscardingWhileDeviceIsUnusable(t *testing.T) {
	p := newPlayer(func(string, int, int) (Output, error) {
		return nil, errors.New("no device")
	}, "dev", 0)
	p.reopenAfter = time.Hour
	go p.run()
	defer p.Close() // must not wait for the retry
	p.Start(48000, 2)
	failed := func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.sess.failed
	}
	for deadline := time.Now().Add(5 * time.Second); !failed(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("failure not noticed")
		}
	}
	for range 100 {
		p.Push(ramp(0, 800))
		if !p.Ready() {
			t.Fatal("not ready while the device is unusable")
		}
	}
	if n := p.sess.q.frames(); n != 0 {
		t.Errorf("%d frames queued for a missing device", n)
	}
}

func TestDeviceIsRetriedAfterOpenAndWriteFailures(t *testing.T) {
	broken, good := newFakeOutput(), newFakeOutput()
	broken.writeErr = errors.New("unplugged")
	p, _ := startPlayer(t, errors.New("no device"), broken, good)
	p.Start(48000, 2)
	// Keep sending, as the relay would, until it works again.
	for deadline := time.Now().Add(5 * time.Second); ; {
		p.Push(ramp(0, 800))
		select {
		case <-good.wrote:
			await(t, broken.closed, "broken device to close")
			return
		case <-time.After(time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("never recovered")
		}
	}
}

func TestUnderrunReportedByWriteRefills(t *testing.T) {
	s := newSim(t, 0, 0)
	s.p.Push(ramp(0, 2400))
	out := &underrunOnce{sim: s}
	if wrote, err := s.p.step(s.p.sess, out); !wrote || err != nil {
		t.Fatalf("step = %v, %v", wrote, err)
	}
	if q := s.p.sess.q; q.playing || q.stats.underruns != 1 {
		t.Errorf("playing %v, underruns %d", q.playing, q.stats.underruns)
	}
	if wrote, _ := s.p.step(s.p.sess, out); wrote {
		t.Error("resumed below the prefill level")
	}
	s.p.Push(ramp(0, 800))
	if wrote, _ := s.p.step(s.p.sess, out); !wrote {
		t.Error("did not resume once refilled")
	}
}

type underrunOnce struct {
	*sim
	done bool
}

func (u *underrunOnce) Write(pcm []byte) (int, error) {
	if !u.done {
		u.done = true
		return 0, ErrUnderrun
	}
	return u.sim.Write(pcm)
}

// Exercises every method concurrently; meant for the race detector, and
// catches deadlocks without it.
func TestConcurrentUse(t *testing.T) {
	p := newPlayer(func(string, int, int) (Output, error) { return sinkOutput{}, nil }, "", 0)
	p.reopenAfter = time.Millisecond
	go p.run()
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for i := range 500 {
				switch (i + g) % 8 {
				case 0:
					p.Start(48000, 2)
				case 1:
					p.Stop()
				default:
					p.Push(ramp(0, 800))
					p.Ready()
				}
			}
		})
	}
	wg.Wait()
	if err := p.Close(); err != nil {
		t.Error(err)
	}
}

// sinkOutput consumes everything at once.
type sinkOutput struct{}

func (sinkOutput) Write(pcm []byte) (int, error) { return len(pcm) / 4, nil }
func (sinkOutput) Delay() (int, error)           { return 0, nil }
func (sinkOutput) Close() error                  { return nil }
