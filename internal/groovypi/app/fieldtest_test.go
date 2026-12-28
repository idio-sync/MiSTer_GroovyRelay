package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/idle"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/render"
)

// steppedDisplay is a display that a test moves refresh by refresh. Its Seq and
// Field are independent, as on the real one.
type steppedDisplay struct {
	render.Renderer // nil: only what is below is used

	at       render.Raster
	odd      uint8 // Field = (Seq + odd) & 1
	frames   int   // how many refreshes to run
	frame    []byte
	presents int
	seen     func(at render.Raster, frame []byte) // each refresh with a new frame
	stop     context.CancelFunc
	closed   bool
}

func (s *steppedDisplay) SetMode(p render.Preset) error {
	s.at = render.Raster{Lines: 262}
	s.setField()
	return nil
}
func (s *steppedDisplay) setField() { s.at.Field = uint8(s.at.Seq+uint64(s.odd)) & 1 }
func (s *steppedDisplay) Raster() render.Raster {
	return s.at
}
func (s *steppedDisplay) PresentFrame(b []byte) error {
	s.presents++
	s.frame = bytes.Clone(b)
	return nil
}
func (s *steppedDisplay) WaitRefresh(ctx context.Context) error {
	if s.at.Seq >= uint64(s.frames) {
		s.stop()
		return ctx.Err()
	}
	s.at.Seq++
	s.setField()
	s.seen(s.at, s.frame)
	return nil
}
func (s *steppedDisplay) Close() error { s.closed = true; return nil }

// markerIsGreen reports whether the picture lines of one parity carry the green
// OK block; ok is false if they carry neither block throughout.
func markerIsGreen(frame []byte, parity int) (green, ok bool) {
	const x, top, end = 244, 112, 176 // the left edge of the block, clear of the lettering
	greens, reds := 0, 0
	for y := top + parity; y < end; y += 2 {
		px := frame[y*rowBytes+x*3:][:3]
		switch {
		case px[1] > 100 && px[2] < 50:
			greens++
		case px[2] > 100 && px[1] < 50:
			reds++
		}
	}
	return greens > 0, (greens == 0) != (reds == 0)
}

// The marker on the lines that are visible is green at every refresh, whatever
// the parity of Seq is, and with swap_fields.
func TestFieldTest_480iShowsGreen(t *testing.T) {
	for _, swap := range []bool{false, true} {
		for odd := range uint8(2) {
			ctx, cancel := context.WithCancel(context.Background())
			seen := 0
			d := &steppedDisplay{odd: odd, frames: 40, stop: cancel}
			d.seen = func(at render.Raster, frame []byte) {
				seen++
				green, ok := markerIsGreen(frame, int(at.Field))
				if !ok || !green {
					t.Errorf("swap %v, offset %d, refresh %d: green %v, readable %v", swap, odd, at.Seq, green, ok)
				}
				// The lines that are not visible must say LATE, or the test
				// proves nothing.
				if green, ok := markerIsGreen(frame, int(at.Field^1)); !ok || green {
					t.Errorf("the hidden lines do not say LATE")
				}
			}
			if err := RunFieldTest(ctx, d, render.Preset480i, swap); err != nil {
				t.Fatal(err)
			}
			if seen != 40 || d.presents != 41 || !d.closed {
				t.Errorf("%d refreshes, %d frames, closed %v", seen, d.presents, d.closed)
			}
			cancel()
		}
	}
}

// If the display's report of the field is inverted, or a frame is one refresh
// late, the marker is red.
func TestFieldTest_WrongParityShowsRed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reds := 0
	d := &steppedDisplay{frames: 10, stop: cancel}
	d.seen = func(at render.Raster, frame []byte) {
		if green, ok := markerIsGreen(frame, int(at.Field^1)); ok && !green {
			reds++
		}
	}
	if err := RunFieldTest(ctx, d, render.Preset480i, false); err != nil {
		t.Fatal(err)
	}
	if reds != 10 {
		t.Errorf("red at %d refreshes, want 10", reds)
	}
}

// swap_fields exchanges the lines of each pair of the pattern.
func TestFieldTest_SwapExchangesLines(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &steppedDisplay{stop: cancel}
	if err := RunFieldTest(ctx, d, render.Preset480i, true); err != nil {
		t.Fatal(err)
	}
	want := make([]byte, len(d.frame))
	// Refresh 1 scans the odd lines, where the pattern's even ones are.
	idle.DrawFieldTest(want, render.Width, 480, 2)
	swapLines(want, make([]byte, rowBytes))
	if !bytes.Equal(d.frame, want) {
		t.Error("the frame is not the pattern with its line pairs exchanged")
	}
}

// 240p has no parity, so the count must not be adjusted: the bar would hesitate
// at every other refresh.
func TestPatternRefresh_240pIsEven(t *testing.T) {
	for seq := range uint64(10) {
		at := render.Raster{Seq: seq, Lines: 263}
		if got := patternRefresh(at, render.Preset240p, false); got != seq+1 {
			t.Errorf("refresh %d follows %d", got, seq)
		}
	}
}

func TestFieldTest_OnFake(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := render.NewFake(time.Now)
	n := 0
	fake.OnPresent(func(p render.Presentation) {
		if n++; n == 10 {
			cancel()
		}
	})
	if err := RunFieldTest(ctx, fake, render.Preset240p, false); err != nil {
		t.Fatal(err)
	}
	if len(fake.Modes()) != 1 || fake.Modes()[0] != render.Preset240p {
		t.Error("wrong mode")
	}
	broken := errors.New("broken")
	fake = render.NewFake(time.Now)
	fake.OnSetMode(func(render.Preset) error { return broken })
	if err := RunFieldTest(context.Background(), fake, render.Preset480i, false); !errors.Is(err, broken) {
		t.Errorf("returned %v", err)
	}
}

// Where the kernel refuses 480i, the test says so on screen instead of failing,
// which would restart it every second in front of a black screen.
func TestFieldTest_StockKernelShowsMessage(t *testing.T) {
	var logged bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(old)

	refuse := func(p render.Preset) error {
		if p == render.Preset480i {
			return render.ErrNeedsPatchedKernel
		}
		return nil
	}
	fake := render.NewFake(time.Now)
	fake.OnSetMode(refuse)
	shown := make(chan []byte, 100)
	fake.OnPresent(func(render.Presentation) {
		select {
		case shown <- bytes.Clone(fake.Picture()):
		default:
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- RunFieldTest(ctx, fake, render.Preset480i, true) }()

	want := make([]byte, rowBytes*render.Preset240p.Height())
	idle.DrawUnsupported(want, render.Width, render.Preset240p.Height(), refusal(render.Preset480i, render.ErrNeedsPatchedKernel))
	select {
	case pic := <-shown:
		if !bytes.Equal(pic, want) {
			t.Error("the screen does not show the message")
		}
	case err := <-done:
		t.Fatalf("stopped: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("nothing on screen")
	}
	select {
	case err := <-done:
		t.Fatalf("did not stay: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if fake.Modes()[0] != render.Preset240p {
		t.Error("not in 240p")
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	if n := strings.Count(logged.String(), "480i is not available"); n != 1 {
		t.Errorf("logged %d times: %s", n, logged.String())
	}

	// A display that refuses 240p as well, or goes away, is still an error.
	broken := errors.New("broken")
	fake = render.NewFake(time.Now)
	fake.OnSetMode(func(p render.Preset) error {
		if err := refuse(p); err != nil {
			return err
		}
		return broken
	})
	if err := RunFieldTest(context.Background(), fake, render.Preset480i, false); !errors.Is(err, broken) {
		t.Errorf("returned %v", err)
	}
	fake = render.NewFake(time.Now)
	fake.OnSetMode(refuse)
	go func() { done <- RunFieldTest(context.Background(), fake, render.Preset480i, false) }()
	time.Sleep(50 * time.Millisecond)
	fake.Close()
	select {
	case err := <-done:
		if !errors.Is(err, render.ErrClosed) {
			t.Errorf("returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still running without a display")
	}
}
