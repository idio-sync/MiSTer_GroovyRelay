package render

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// manualClock is a clock that a test cranks by hand.
type manualClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *manualClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *manualClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func TestFakeRaster(t *testing.T) {
	clk := &manualClock{t: time.Unix(1000, 0)}
	f := NewFake(clk.now)
	if f.Ready() || f.Raster() != (Raster{}) {
		t.Fatal("no mode yet")
	}
	if err := f.SetMode(Preset480i); err != nil {
		t.Fatal(err)
	}
	f.SetRefreshRate(50)
	for i, want := range []Raster{
		{Seq: 0, Line: 131, Lines: 262, Field: 0},
		{Seq: 1, Line: 131, Lines: 262, Field: 1},
		{Seq: 2, Line: 131, Lines: 262, Field: 0},
	} {
		if i == 0 {
			clk.advance(10 * time.Millisecond)
		} else {
			clk.advance(20 * time.Millisecond)
		}
		if got := f.Raster(); got != want {
			t.Fatalf("step %d: %+v, want %+v", i, got, want)
		}
	}
	// A rate change does not make the raster jump.
	f.SetRefreshRate(100)
	if got := f.Raster(); got.Seq != 2 || got.Line < 130 || got.Line > 132 {
		t.Fatalf("after the rate change: %+v", got)
	}
	clk.advance(10 * time.Millisecond)
	if got := f.Raster(); got.Seq != 3 {
		t.Fatalf("at the new rate: %+v", got)
	}
	if err := f.SetMode(Preset240p); err != nil {
		t.Fatal(err)
	}
	f.SetRefreshRate(0)
	clk.advance(time.Second)
	if got := f.Raster(); got.Seq != 59 || got.Lines != 263 || got.Field != 0 {
		t.Fatalf("240p at its own rate: %+v", got)
	}
}

func TestFakeRecords(t *testing.T) {
	clk := &manualClock{t: time.Unix(1000, 0)}
	f := NewFake(clk.now)
	field, frame := numbered(Width, 240, 1), numbered(Width, 480, 2)
	if err := f.PresentField(0, field); !errors.Is(err, ErrNoMode) {
		t.Fatalf("before SetMode: %v", err)
	}
	if err := f.SetMode(Preset480i); err != nil {
		t.Fatal(err)
	}
	var hooked int
	f.OnPresent(func(Presentation) { hooked++ })
	f.SetHistory(2)
	for _, err := range []error{f.PresentField(0, field), f.PresentFrame(frame), f.PresentField(1, field)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, total := f.Presented()
	if total != 3 || hooked != 3 || len(got) != 2 || !got[0].Frame || got[1].Frame || got[1].Field != 1 {
		t.Fatalf("recorded %d of %d, %d hooked", len(got), total, hooked)
	}
	if !bytes.Equal(got[1].BGR, field) || &got[1].BGR[0] == &field[0] {
		t.Fatal("the recording must be a copy")
	}
	pic := f.Picture()
	if !bytes.Equal(line(pic, 0), line(frame, 0)) || !bytes.Equal(line(pic, 3), line(field, 1)) {
		t.Fatal("the composed picture is wrong")
	}
	if f.PresentField(0, field[1:]) == nil {
		t.Fatal("a short field must be refused")
	}
}

func TestFakeSetModeHook(t *testing.T) {
	f := NewFake(time.Now)
	boom := errors.New("boom")
	f.OnSetMode(func(p Preset) error {
		if f.Ready() {
			t.Error("not ready while a mode is being set")
		}
		if p.Name == "240p" {
			return boom
		}
		return nil
	})
	if err := f.SetMode(Preset480i); err != nil {
		t.Fatal(err)
	}
	if err := f.SetMode(Preset240p); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if modes := f.Modes(); len(modes) != 1 || !f.Ready() || f.Raster().Lines != 262 {
		t.Fatal("a failed SetMode must leave the old mode active")
	}
	f.SetReady(false)
	if f.Ready() {
		t.Fatal("SetReady(false)")
	}
}

func TestFakeWaitRefresh(t *testing.T) {
	clk := &manualClock{t: time.Unix(1000, 0)}
	f := NewFake(clk.now)
	if err := f.WaitRefresh(context.Background()); !errors.Is(err, ErrNoMode) {
		t.Fatal(err)
	}
	if err := f.SetMode(Preset240p); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if err := f.WaitRefresh(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the clock has not moved: %v", err)
	}
	wait := func() chan error {
		ch := make(chan error, 1)
		go func() { ch <- f.WaitRefresh(context.Background()) }()
		time.Sleep(5 * time.Millisecond) // let it start waiting
		return ch
	}
	ch := wait()
	clk.advance(17 * time.Millisecond)
	if err := <-ch; err != nil {
		t.Fatal(err)
	}
	ch = wait()
	f.Close()
	if err := <-ch; !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if !errors.Is(f.SetMode(Preset480i), ErrClosed) {
		t.Fatal("SetMode after Close")
	}
}
