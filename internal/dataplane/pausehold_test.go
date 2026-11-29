package dataplane

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/fakemister"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/ffmpeg"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovynet"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/osd"
)

// countingFrameReader fills each frame with the next byte value, so every
// field the plane sends names the frame it came from.
type countingFrameReader struct {
	frameBytes int
	next       atomic.Uint32
	closed     atomic.Bool
}

func (r *countingFrameReader) Read(p []byte) (int, error) {
	if r.closed.Load() {
		return 0, io.EOF
	}
	n := min(len(p), r.frameBytes)
	v := byte(r.next.Add(1))
	for i := range p[:n] {
		p[i] = v
	}
	return n, nil
}

// countingProcess is a processHandle over countingFrameReader that records
// whether the plane stopped it.
type countingProcess struct {
	video   *countingFrameReader
	done    chan struct{}
	once    sync.Once
	stopped atomic.Bool
}

func newCountingProcess(frameBytes int) *countingProcess {
	return &countingProcess{video: &countingFrameReader{frameBytes: frameBytes}, done: make(chan struct{})}
}

func (p *countingProcess) VideoPipe() io.Reader  { return p.video }
func (p *countingProcess) AudioPipe() io.Reader  { return eofReader{} }
func (p *countingProcess) Done() <-chan struct{} { return p.done }
func (p *countingProcess) Stop() {
	p.once.Do(func() {
		p.stopped.Store(true)
		p.video.closed.Store(true)
		close(p.done)
	})
}

// holdRig runs a raw-codec 480i plane against a fake MiSTer and records
// every field payload and command type the MiSTer receives.
type holdRig struct {
	plane  *Plane
	proc   *countingProcess
	cancel context.CancelFunc
	runErr chan error

	mu     sync.Mutex
	fields [][]byte
	cmds   []byte
}

const (
	holdFieldWidth, holdFieldHeight = 240, 120
	holdFieldBytes                  = holdFieldWidth * holdFieldHeight * 3
	holdFrameBytes                  = holdFieldBytes * 2
)

func newHoldRig(t *testing.T) *holdRig {
	t.Helper()
	t.Setenv("GROOVY_PREBUFFER_FIELDS", "0")
	listener, err := fakemister.NewListener("127.0.0.1:0")
	requireUDPSockets(t, err)
	listener.EnableACKs(false)

	addr := listener.Addr().(*net.UDPAddr)
	sender, err := groovynet.NewSender("127.0.0.1", addr.Port, 0)
	requireUDPSockets(t, err)

	rig := &holdRig{proc: newCountingProcess(holdFrameBytes), runErr: make(chan error, 1)}
	cmds := make(chan fakemister.Command, 256)
	fields := make(chan fakemister.FieldEvent, 64)
	audios := make(chan fakemister.AudioEvent, 8)
	listenerDone := make(chan struct{})
	go func() {
		defer close(listenerDone)
		listener.RunWithFields(cmds, fields, audios, func() uint32 { return holdFieldBytes })
	}()
	go func() {
		for c := range cmds {
			rig.mu.Lock()
			rig.cmds = append(rig.cmds, c.Type)
			rig.mu.Unlock()
		}
	}()
	go func() {
		for f := range fields {
			rig.mu.Lock()
			rig.fields = append(rig.fields, f.Payload)
			rig.mu.Unlock()
		}
	}()
	go func() {
		for range audios {
		}
	}()

	origSpawn := spawnProcess
	spawnProcess = func(context.Context, ffmpeg.PipelineSpec) (processHandle, error) { return rig.proc, nil }

	rig.plane = NewPlane(PlaneConfig{
		Sender:              sender,
		SpawnSpec:           ffmpeg.PipelineSpec{SourceProbe: &ffmpeg.ProbeResult{}, SuppressAudioOutput: true},
		Modeline:            groovy.NTSC480i60,
		FieldWidth:          holdFieldWidth,
		FieldHeight:         holdFieldHeight,
		BytesPerPixel:       3,
		RGBMode:             groovy.RGBMode888,
		SuppressAudioOutput: true,
	})
	ctx, cancel := context.WithCancel(context.Background())
	rig.cancel = cancel
	go func() { rig.runErr <- rig.plane.Run(ctx) }()

	t.Cleanup(func() {
		cancel()
		select {
		case <-rig.plane.Done():
		case <-time.After(2 * time.Second):
			t.Error("plane did not exit")
		}
		spawnProcess = origSpawn
		_ = sender.Close()
		_ = listener.Close()
		<-listenerDone
	})
	return rig
}

func (r *holdRig) fieldCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.fields)
}

func (r *holdRig) fieldsFrom(i int) [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]byte(nil), r.fields[i:]...)
}

func (r *holdRig) closeCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.cmds {
		if c == groovy.CmdClose {
			n++
		}
	}
	return n
}

func (r *holdRig) waitFields(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for r.fieldCount() < n {
		if time.Now().After(deadline) {
			t.Fatalf("got %d fields, want at least %d", r.fieldCount(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// engageHold waits for playback, holds, and returns the index of the first
// field recorded after the hold had settled.
func (r *holdRig) engageHold(t *testing.T, maxHold time.Duration) int {
	t.Helper()
	r.waitFields(t, 4)
	if !r.plane.HoldStill(maxHold) {
		t.Fatal("HoldStill() = false on a playing plane, want true")
	}
	// Fields already on the wire when the hold engaged may still land.
	time.Sleep(100 * time.Millisecond)
	return r.fieldCount()
}

func TestPlane_HoldStillResendsLastFrameAndStopsSource(t *testing.T) {
	rig := newHoldRig(t)
	start := rig.engageHold(t, 0)
	pos := rig.plane.Position()

	rig.waitFields(t, start+6)
	held := rig.fieldsFrom(start)
	for i, f := range held {
		if len(f) != holdFieldBytes {
			t.Fatalf("held field %d is %d bytes, want %d", i, len(f), holdFieldBytes)
		}
		if !bytes.Equal(f, held[0]) {
			t.Fatalf("held field %d differs from the first held field; the hold must repeat one frame", i)
		}
	}
	if !rig.proc.stopped.Load() {
		t.Error("source process still running during the hold, want it stopped")
	}
	if got := rig.plane.Position(); got != pos {
		t.Errorf("Position advanced during the hold: %v -> %v", pos, got)
	}
	if !rig.plane.HoldStill(0) {
		t.Error("HoldStill() on a holding plane = false, want true")
	}
	if n := rig.closeCount(); n != 0 {
		t.Errorf("CLOSE sent %d times during the hold, want 0", n)
	}
}

func TestPlane_HeldPlaneCancelledAfterSkipCloseSendsNoClose(t *testing.T) {
	rig := newHoldRig(t)
	rig.engageHold(t, 0)
	rig.plane.SkipCloseOnCancel()
	rig.cancel()
	if err := <-rig.runErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() = %v, want context.Canceled", err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := rig.closeCount(); n != 0 {
		t.Errorf("CLOSE sent %d times, want 0 so the still stays for the next INIT", n)
	}
}

func TestPlane_HeldPlaneCancelledSendsClose(t *testing.T) {
	rig := newHoldRig(t)
	rig.engageHold(t, 0)
	rig.cancel()
	if err := <-rig.runErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() = %v, want context.Canceled", err)
	}
	deadline := time.Now().Add(time.Second)
	for rig.closeCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no CLOSE after cancelling a held plane, want one (a stop closes the video)")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPlane_HoldStillExpiresAndCloses(t *testing.T) {
	rig := newHoldRig(t)
	rig.engageHold(t, 150*time.Millisecond)
	select {
	case err := <-rig.runErr:
		if !errors.Is(err, ErrPauseHoldExpired) {
			t.Fatalf("Run() = %v, want ErrPauseHoldExpired", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hold did not expire")
	}
	deadline := time.Now().Add(time.Second)
	for rig.closeCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no CLOSE after the hold expired, want the CRT handed back")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPlane_HoldStillBeforeRunFails(t *testing.T) {
	p := NewPlane(PlaneConfig{Modeline: groovy.NTSC480i60, FieldWidth: 240, FieldHeight: 120, BytesPerPixel: 3})
	if p.HoldStill(time.Minute) {
		t.Fatal("HoldStill() = true before Run, want false")
	}
}

// A progressive frame is sent in place, so the OSD must go onto a copy:
// the frame a pause hold keeps must not carry a stale overlay.
func TestPlane_FieldPayloadKeepsProgressiveFrameClean(t *testing.T) {
	now := time.Now()
	const w, h = 240, 120
	frame := bytes.Repeat([]byte{stubFill}, w*h*3)

	p := NewPlane(PlaneConfig{Modeline: groovy.NTSC240p60, FieldWidth: w, FieldHeight: h, BytesPerPixel: 3, OSD: volumeDisplay(now)})
	payload := p.fieldPayload(frame, h, 0, now)
	if countNonFill(payload) == 0 {
		t.Fatal("payload carries no OSD, want the volume bar")
	}
	if n := countNonFill(frame); n != 0 {
		t.Fatalf("source frame modified in %d bytes, want it untouched", n)
	}

	quiet := NewPlane(PlaneConfig{Modeline: groovy.NTSC240p60, FieldWidth: w, FieldHeight: h, BytesPerPixel: 3, OSD: osd.NewDisplay(osd.Options{Enabled: true})})
	if got := quiet.fieldPayload(frame, h, 0, now); &got[0] != &frame[0] {
		t.Error("with nothing on the OSD the frame should be sent as is, without a copy")
	}
}
