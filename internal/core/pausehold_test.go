package core

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/dataplane"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/ffmpeg"
)

// holdingPlane is a fake plane that implements stillHolder. It runs until
// cancelled and records the hold request and whether CLOSE was suppressed
// at that point.
type holdingPlane struct {
	contextDonePlane
	holdOK    bool
	pos       time.Duration
	holdCalls atomic.Int32
	maxHold   atomic.Int64
	skipClose atomic.Bool
	// closedOnExit is whether the plane "sent CLOSE": cancelled without
	// SkipCloseOnCancel.
	closedOnExit atomic.Bool
	exited       atomic.Bool
}

func (p *holdingPlane) Run(ctx context.Context) error {
	<-ctx.Done()
	p.closedOnExit.Store(!p.skipClose.Load())
	p.exited.Store(true)
	close(p.done)
	return ctx.Err()
}
func (p *holdingPlane) Position() time.Duration { return p.pos }
func (p *holdingPlane) HoldStill(maxHold time.Duration) bool {
	p.holdCalls.Add(1)
	p.maxHold.Store(int64(maxHold))
	return p.holdOK
}
func (p *holdingPlane) SkipCloseOnCancel() { p.skipClose.Store(true) }

type holdingPlaneFactory struct {
	mu     sync.Mutex
	planes []*holdingPlane
	holdOK bool
}

func (f *holdingPlaneFactory) plane(i int) *holdingPlane {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.planes[i]
}

func (f *holdingPlaneFactory) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.planes)
}

// newPauseHoldManager wires a manager whose planes are holdingPlanes, with
// pause hold set to holdMinutes.
func newPauseHoldManager(t *testing.T, holdMinutes int, holdOK bool) (*Manager, *holdingPlaneFactory) {
	t.Helper()
	origProbe, origCrop, origNewPlane := probeInputFn, probeCropFn, newPlane
	t.Cleanup(func() {
		probeInputFn, probeCropFn, newPlane = origProbe, origCrop, origNewPlane
	})
	probeInputFn = func(context.Context, string, ffmpeg.ProbeInputSpec) (*ffmpeg.ProbeResult, error) {
		return &ffmpeg.ProbeResult{Width: 640, Height: 480, FrameRate: 30, Duration: 600}, nil
	}
	probeCropFn = func(context.Context, string, ffmpeg.CropProbeSpec) (*ffmpeg.CropRect, error) {
		return nil, nil
	}
	f := &holdingPlaneFactory{holdOK: holdOK}
	newPlane = func(dataplane.PlaneConfig) planeRunner {
		f.mu.Lock()
		defer f.mu.Unlock()
		p := &holdingPlane{
			contextDonePlane: contextDonePlane{done: make(chan struct{})},
			holdOK:           f.holdOK,
			pos:              42 * time.Second,
		}
		f.planes = append(f.planes, p)
		return p
	}
	m := newTestManager(t)
	m.bridge.Video.PauseHoldMinutes = holdMinutes
	t.Cleanup(func() { _ = m.Stop() })
	req := SessionRequest{
		StreamURL:    "http://example.test/movie.mp4",
		AdapterRef:   "url:movie",
		Source:       "url",
		DirectPlay:   true,
		Capabilities: Capabilities{CanSeek: true, CanPause: true},
	}
	if err := m.StartSession(req); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	return m, f
}

func (m *Manager) heldPlaneForTest() *heldPlane {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.held
}

func TestManager_PauseHoldKeepsPlaneRunningAsStill(t *testing.T) {
	m, f := newPauseHoldManager(t, 5, true)
	if err := m.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	p := f.plane(0)
	if got := p.holdCalls.Load(); got != 1 {
		t.Fatalf("HoldStill calls = %d, want 1", got)
	}
	if got := time.Duration(p.maxHold.Load()); got != 5*time.Minute {
		t.Fatalf("HoldStill maxHold = %v, want 5m", got)
	}
	if p.exited.Load() {
		t.Fatal("held plane was cancelled on pause, want it kept running")
	}
	if m.heldPlaneForTest() == nil {
		t.Fatal("manager has no held plane after a hold pause")
	}
	st := m.Status()
	if st.State != StatePaused {
		t.Fatalf("state = %v, want paused", st.State)
	}
	if st.Position != 42*time.Second {
		t.Fatalf("paused position = %v, want the held plane's 42s", st.Position)
	}
	if m.AudioScopes() != nil {
		t.Fatal("AudioScopes non-nil while paused; a held plane must not count as playing")
	}
}

func TestManager_ResumeFromHoldReplacesStillWithoutClose(t *testing.T) {
	m, f := newPauseHoldManager(t, 5, true)
	if err := m.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := m.Play(); err != nil {
		t.Fatalf("Play: %v", err)
	}
	held := f.plane(0)
	if !held.exited.Load() {
		t.Fatal("held plane still running after resume")
	}
	if held.closedOnExit.Load() {
		t.Fatal("held plane sent CLOSE on resume, want the still left for the new INIT")
	}
	if f.count() != 2 {
		t.Fatalf("planes = %d, want a new plane for the resume", f.count())
	}
	if m.heldPlaneForTest() != nil {
		t.Fatal("held plane not cleared after resume")
	}
	if st := m.Status(); st.State != StatePlaying {
		t.Fatalf("state = %v, want playing", st.State)
	}
}

func TestManager_SeekFromHoldReplacesStillWithoutClose(t *testing.T) {
	m, f := newPauseHoldManager(t, 5, true)
	if err := m.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := m.SeekTo(10_000); err != nil {
		t.Fatalf("SeekTo: %v", err)
	}
	held := f.plane(0)
	if !held.exited.Load() || held.closedOnExit.Load() {
		t.Fatalf("held plane exited=%v closed=%v after seek, want exited without CLOSE",
			held.exited.Load(), held.closedOnExit.Load())
	}
}

func TestManager_StopFromHoldClosesVideo(t *testing.T) {
	m, f := newPauseHoldManager(t, 5, true)
	if err := m.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := m.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	held := f.plane(0)
	if !held.exited.Load() {
		t.Fatal("held plane still running after stop")
	}
	if !held.closedOnExit.Load() {
		t.Fatal("held plane exited without CLOSE on stop, want the video closed")
	}
	if m.heldPlaneForTest() != nil {
		t.Fatal("held plane not cleared after stop")
	}
	if st := m.Status(); st.State != StateIdle {
		t.Fatalf("state = %v, want idle", st.State)
	}
}

func TestManager_PauseWithoutHoldCancelsPlane(t *testing.T) {
	m, f := newPauseHoldManager(t, 0, true)
	if err := m.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	p := f.plane(0)
	if got := p.holdCalls.Load(); got != 0 {
		t.Fatalf("HoldStill calls = %d with pause hold off, want 0", got)
	}
	if !p.exited.Load() || !p.closedOnExit.Load() {
		t.Fatal("plane not cancelled with CLOSE on a plain pause")
	}
	if m.heldPlaneForTest() != nil {
		t.Fatal("held plane set with pause hold off")
	}
}

func TestManager_PauseFallsBackWhenPlaneCannotHold(t *testing.T) {
	m, f := newPauseHoldManager(t, 5, false)
	if err := m.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	p := f.plane(0)
	if p.holdCalls.Load() != 1 {
		t.Fatal("HoldStill not attempted")
	}
	if !p.exited.Load() || !p.closedOnExit.Load() {
		t.Fatal("plane not cancelled after a refused hold; pause must fall back to the plain path")
	}
	if st := m.Status(); st.State != StatePaused || st.Position != 42*time.Second {
		t.Fatalf("status = %v at %v, want paused at 42s", st.State, st.Position)
	}
}
