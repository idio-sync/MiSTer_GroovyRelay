package dataplane

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/fakemister"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/ffmpeg"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovynet"
)

const (
	eosFieldWidth, eosFieldHeight = 8, 2
	eosFieldBytes                 = eosFieldWidth * eosFieldHeight * 3
	eosFrameBytes                 = eosFieldBytes * 2
	eosAudioRate, eosAudioChans   = 48000, 2
	eosLastChunkByte              = 0x11
)

// finiteProcess models ffmpeg playing a clip of a known length: it writes
// every frame to the video pipe, then closes the pipe and exits. Frame i is
// filled with byte i+1. Like the real child it runs ahead of the field
// clock, so it exits while the plane still has a queue of frames to show.
type finiteProcess struct {
	video *io.PipeReader
	audio io.Reader
	done  chan struct{}
}

func newFiniteProcess(frames int, audio io.Reader) *finiteProcess {
	r, w := io.Pipe()
	p := &finiteProcess{video: r, audio: audio, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		defer w.Close()
		for i := range frames {
			if _, err := w.Write(bytes.Repeat([]byte{byte(i + 1)}, eosFrameBytes)); err != nil {
				return
			}
		}
	}()
	return p
}

func (p *finiteProcess) VideoPipe() io.Reader  { return p.video }
func (p *finiteProcess) AudioPipe() io.Reader  { return p.audio }
func (p *finiteProcess) Done() <-chan struct{} { return p.done }
func (p *finiteProcess) Stop()                 { _ = p.video.Close() }

// clipAudio returns PCM covering exactly frames fields, silent except for
// the last field's chunk, which is filled with eosLastChunkByte.
func clipAudio(frames int) io.Reader {
	r := NewAudioPipeReader(eosAudioRate, eosAudioChans, groovy.NTSC480i60)
	var pcm []byte
	for i := range frames {
		n := r.NextChunkSize()
		fill := byte(0)
		if i == frames-1 {
			fill = eosLastChunkByte
		}
		pcm = append(pcm, bytes.Repeat([]byte{fill}, n)...)
		r.Advance(n)
	}
	return bytes.NewReader(pcm)
}

// eosReceived is what the fake MiSTer got from one Run.
type eosReceived struct {
	mu     sync.Mutex
	fields []byte // first payload byte of each field, i.e. frame number
	audio  [][]byte
}

// runToEnd runs proc through a plane against a fake MiSTer, never
// cancelling the context: the plane has to end by itself.
func runToEnd(t *testing.T, proc processHandle, withAudio bool) (*Plane, *eosReceived, error) {
	t.Helper()
	listener, err := fakemister.NewListener("127.0.0.1:0")
	requireUDPSockets(t, err)
	listener.EnableACKs(true)
	cmds := make(chan fakemister.Command, 1024)
	fields := make(chan fakemister.FieldEvent, 1024)
	audios := make(chan fakemister.AudioEvent, 1024)
	go listener.RunWithFields(cmds, fields, audios, func() uint32 { return eosFieldBytes })
	t.Cleanup(func() { _ = listener.Close() })
	closed := make(chan struct{}) // CLOSE arrived: everything before it has too
	got := &eosReceived{}
	go func() {
		for c := range cmds {
			if c.Type == groovy.CmdClose {
				close(closed)
			}
		}
	}()
	go func() {
		for f := range fields {
			got.mu.Lock()
			got.fields = append(got.fields, f.Payload[0])
			got.mu.Unlock()
		}
	}()
	go func() {
		for a := range audios {
			got.mu.Lock()
			got.audio = append(got.audio, a.PCM)
			got.mu.Unlock()
		}
	}()

	sender, err := groovynet.NewSender("127.0.0.1", listener.Addr().(*net.UDPAddr).Port, 0)
	requireUDPSockets(t, err)
	t.Cleanup(func() { _ = sender.Close() })

	origSpawn := spawnProcess
	spawnProcess = func(context.Context, ffmpeg.PipelineSpec) (processHandle, error) { return proc, nil }
	t.Cleanup(func() { spawnProcess = origSpawn })

	cfg := PlaneConfig{
		Sender:        sender,
		Modeline:      groovy.NTSC480i60,
		FieldWidth:    eosFieldWidth,
		FieldHeight:   eosFieldHeight,
		BytesPerPixel: 3,
		RGBMode:       groovy.RGBMode888,
	}
	if withAudio {
		cfg.AudioRate, cfg.AudioChans, cfg.OutputVolume = eosAudioRate, eosAudioChans, 100
	}
	plane := NewPlane(cfg)
	runErr := make(chan error, 1)
	go func() { runErr <- plane.Run(context.Background()) }()
	select {
	case err = <-runErr:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after the clip ended")
	}
	select {
	case <-closed:
		time.Sleep(20 * time.Millisecond) // let the collectors drain their channels
	case <-time.After(time.Second):
		t.Error("the MiSTer never received CLOSE")
	}
	return plane, got, err
}

func assertFramesShown(t *testing.T, got *eosReceived, frames int) {
	t.Helper()
	got.mu.Lock()
	defer got.mu.Unlock()
	seen := map[byte]bool{}
	for _, f := range got.fields {
		seen[f] = true
	}
	for i := 1; i <= frames; i++ {
		if !seen[byte(i)] {
			t.Fatalf("frame %d of %d never reached the MiSTer (%d fields received)", i, frames, len(got.fields))
		}
	}
}

// ffmpeg exits as soon as its last frame is written, ~0.4 s before the plane
// has worked through the video queue. Those frames are the end of the show.
func TestPlane_PlaysQueuedFramesAfterFFmpegExits(t *testing.T) {
	const frames = 60
	_, got, err := runToEnd(t, newFiniteProcess(frames, eofReader{}), false)
	if err != nil {
		t.Fatalf("Run() = %v, want nil at end of stream", err)
	}
	assertFramesShown(t, got, frames)
}

// A clip shorter than the startup prebuffer (6 fields) is over before the
// prebuffer target can be met; it must still play rather than error out.
func TestPlane_PlaysClipShorterThanPrebuffer(t *testing.T) {
	const frames = 3
	_, got, err := runToEnd(t, newFiniteProcess(frames, eofReader{}), false)
	if err != nil {
		t.Fatalf("Run() = %v, want nil at end of stream", err)
	}
	assertFramesShown(t, got, frames)
}

// Audio is held back a few fields to match the CRT's latency, so at the last
// video frame the final chunks are still waiting to be sent.
func TestPlane_SendsDelayedAudioAfterLastFrame(t *testing.T) {
	const frames = 30
	_, got, err := runToEnd(t, newFiniteProcess(frames, clipAudio(frames)), true)
	if err != nil {
		t.Fatalf("Run() = %v, want nil at end of stream", err)
	}
	got.mu.Lock()
	defer got.mu.Unlock()
	for _, pcm := range got.audio {
		if pcm[0] == eosLastChunkByte {
			return
		}
	}
	t.Fatalf("the last field's audio never reached the MiSTer (%d chunks received, want %d)", len(got.audio), frames)
}

// The video pipe normally reaches EOF when ffmpeg exits. If something else
// still holds it open, the plane must not hold the last field forever.
func TestPlane_EndsWhenVideoPipeOutlivesFFmpeg(t *testing.T) {
	t.Setenv("GROOVY_PREBUFFER_FIELDS", "0")
	done := make(chan struct{})
	close(done)
	proc := &startupExitProcess{video: newBlockingReadCloser(), audio: eofReader{}, done: done}
	if _, _, err := runToEnd(t, proc, false); err != nil {
		t.Fatalf("Run() = %v, want nil", err)
	}
}

// Run can end while its caller's context is still live (here a pause hold
// reaching its limit). The frame reader, blocked on the full video queue,
// must be released with it: it pins the whole frame pool, ~27 MB at 480i.
func TestPlane_ReleasesFrameReaderWhenRunEnds(t *testing.T) {
	rig := newHoldRig(t)
	time.Sleep(300 * time.Millisecond) // the instant source fills the queue
	if !rig.plane.HoldStill(50 * time.Millisecond) {
		t.Fatal("HoldStill() = false")
	}
	select {
	case err := <-rig.runErr:
		if !errors.Is(err, ErrPauseHoldExpired) {
			t.Fatalf("Run() = %v, want ErrPauseHoldExpired", err)
		}
		rig.runErr <- err // newHoldRig's cleanup reads it too
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return when the hold expired")
	}
	// The reader hands its in-flight buffer back to the pool as it exits.
	deadline := time.Now().Add(time.Second)
	for len(rig.plane.framePool.free) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("frame reader is still blocked after Run returned")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Position is where the picture is, not how long the session has run: a
// source stall freezes the last field, so it must freeze the position too.
// Otherwise pausing after a stall resumes past content nobody saw.
func TestPlane_PositionFreezesDuringUnderrun(t *testing.T) {
	proc := &stallingProcess{
		video: &stallingFrameReader{frameBytes: eosFrameBytes, stallAt: 40, stallFor: time.Second},
		done:  make(chan struct{}),
	}
	time.AfterFunc(2*time.Second, proc.Stop)
	plane, _, err := runToEnd(t, proc, false)
	if err != nil {
		t.Fatalf("Run() = %v, want nil", err)
	}
	underruns, frames := plane.Underruns(), plane.FramesTotal()
	if underruns < 10 {
		t.Fatalf("underruns = %d; the stall did not reach the field clock", underruns)
	}
	want := time.Duration(frames*1001/60) * time.Millisecond
	if got := plane.Position(); got != want {
		t.Errorf("Position() = %v after %d frames and %d underruns, want %v", got, frames, underruns, want)
	}
	// The meter's drop percentage and speed divide by BlitsTotal, which
	// keeps counting every field tick.
	if got := plane.BlitsTotal(); got != frames+underruns {
		t.Errorf("BlitsTotal() = %d, want %d frames + %d underruns", got, frames, underruns)
	}
}
