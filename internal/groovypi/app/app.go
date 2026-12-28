// Package app is the GroovyPi receiver program: it joins the Groovy receive
// engine to the display and the sound output, and shows a logo while nobody is
// casting.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/audio"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/render"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovyrecv"
)

const (
	// logoDelay is how long the last picture stays after a sender closes. A
	// relay closes and starts again within this when it seeks.
	logoDelay = time.Second

	bindRetry    = 2 * time.Second
	bindLogEvery = time.Minute

	// audioCloseLimit bounds the wait for the sound device at shutdown. If the
	// Pi's firmware hangs, a call into its driver returns only after about 10 s.
	audioCloseLimit = 2 * time.Second

	statsInterval = 10 * time.Second

	// wantReceiveBuffer holds 16 uncompressed fields, about a quarter second.
	wantReceiveBuffer = 8 << 20
)

// Options adjusts an App. The zero value is what the appliance uses.
type Options struct {
	// Timeout is the silence that ends a session; 0 = the engine's default.
	Timeout time.Duration
	// IP is the address to receive on; nil = all of them.
	IP net.IP
}

// App is the receiver. It implements groovyrecv.Handler; those methods run on
// the receive goroutine and must not wait for anything, because while one runs
// no ACK goes out, and the sender steers by when ACKs arrive.
type App struct {
	cfg    Config
	opts   Options
	r      render.Renderer
	disp   *display
	player *audio.Player
	sound  *soundWatch

	logoDelay, bindRetry, statsEvery, audioLimit time.Duration

	addrMu sync.Mutex
	addr   net.Addr

	statsMu sync.Mutex
	stats   sessionStats

	// The rest belongs to the receive goroutine.
	conn     *net.UDPConn
	bufferOK bool // conn has our receive buffer size
	session  groovyrecv.Session
	fitted   []byte
}

var _ groovyrecv.Handler = (*App)(nil)

// New returns an App that takes ownership of r: Run closes it.
func New(cfg Config, r render.Renderer, openAudio audio.Opener, opts Options) *App {
	sound := &soundWatch{}
	return &App{
		cfg:        cfg,
		opts:       opts,
		r:          r,
		disp:       newDisplay(r, cfg.SwapFields),
		player:     audio.NewPlayer(sound.opener(openAudio), cfg.AudioDevice, cfg.AudioDelay),
		sound:      sound,
		logoDelay:  logoDelay,
		bindRetry:  bindRetry,
		statsEvery: statsInterval,
		audioLimit: audioCloseLimit,
		fitted:     make([]byte, rowBytes*render.Preset480i.FieldHeight()),
	}
}

// Run shows the logo and receives until ctx ends, which returns nil, or the
// display fails. The network cannot make it fail. Call it once.
func (a *App) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var background sync.WaitGroup
	var dispErr error
	background.Go(func() {
		defer cancel()
		dispErr = a.disp.run(ctx)
	})
	background.Go(func() { a.logStats(ctx) })

	a.serve(ctx)
	background.Wait()

	// Sound last: closing it is the only step that can hang.
	if err := a.r.Close(); err != nil {
		slog.Warn("closing the display", "err", err)
	}
	a.closePlayer()
	return dispErr
}

func (a *App) closePlayer() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.player.Close()
	}()
	select {
	case <-done:
	case <-time.After(a.audioLimit):
		slog.Warn("the sound device does not respond; leaving without closing it")
	}
}

// Addr is the address the App receives on, or nil while it has none.
func (a *App) Addr() net.Addr {
	a.addrMu.Lock()
	defer a.addrMu.Unlock()
	return a.addr
}

func (a *App) setAddr(addr net.Addr) {
	a.addrMu.Lock()
	defer a.addrMu.Unlock()
	a.addr = addr
}

// serve runs the receiver until ctx ends, starting over if the socket cannot be
// opened or fails.
func (a *App) serve(ctx context.Context) {
	var lastLog time.Time
	complain := func(what string, err error) {
		if lastLog.IsZero() || time.Since(lastLog) >= bindLogEvery {
			lastLog = time.Now()
			slog.Error(what, "port", a.cfg.Port, "retry_every", a.bindRetry, "err", err)
		}
	}
	for ctx.Err() == nil {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: a.opts.IP, Port: a.cfg.Port})
		if err != nil {
			complain("cannot open the network port", err)
		} else {
			lastLog = time.Time{}
			slog.Info("waiting for a sender", "addr", conn.LocalAddr().String())
			a.conn, a.bufferOK = conn, false
			a.setAddr(conn.LocalAddr())
			err = groovyrecv.New(conn, a, groovyrecv.Options{Timeout: a.opts.Timeout}).Run(ctx)
			a.setAddr(nil)
			if ctx.Err() != nil {
				return
			}
			complain("the network socket failed", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(a.bindRetry):
		}
	}
}

// SessionStart implements groovyrecv.Handler.
func (a *App) SessionStart(s groovyrecv.Session) {
	if a.conn != nil && !a.bufferOK {
		// Not when binding: the engine sets a smaller size when it starts. No
		// video can have arrived before this.
		a.bufferOK = true
		growReceiveBuffer(a.conn)
	}
	a.session = s
	a.sound.begin()
	a.player.Start(s.SampleRate, s.Channels) // opens the device in the background
	a.statsMu.Lock()
	a.stats = sessionStats{active: true, sound: s.SampleRate > 0, started: time.Now()}
	a.statsMu.Unlock()
	if s.RGBMode != groovy.RGBMode888 {
		a.unsupported("pixel format " + pixelFormat(s.RGBMode))
		return
	}
	a.disp.begin()
}

// Mode implements groovyrecv.Handler.
func (a *App) Mode(ml groovy.Modeline) {
	a.statsMu.Lock()
	a.stats.haveFrame = false
	a.statsMu.Unlock()
	if a.session.RGBMode != groovy.RGBMode888 {
		return // already said so
	}
	preset, ok := render.SelectPreset(ml)
	if !ok {
		a.unsupported(describe(ml))
		return
	}
	a.disp.show(&scene{
		kind:   sceneVideo,
		preset: preset,
		srcW:   int(ml.HActive),
		srcH:   ml.FieldHeight(),
	})
}

func (a *App) unsupported(what string) {
	slog.Warn("the sender uses something this receiver cannot show", "what", what)
	a.disp.show(&scene{kind: sceneUnsupported, detail: what})
}

// Field implements groovyrecv.Handler.
func (a *App) Field(f groovyrecv.Field) {
	sc := a.disp.video()
	if sc == nil {
		// The output is still changing mode. Keeping the field for later would
		// only show it at the wrong time.
		a.countField(f.Frame, fieldDropped)
		return
	}
	bgr := f.BGR
	if sc.srcW != render.Width || sc.srcH != sc.preset.FieldHeight() {
		render.Fit(a.fitted, bgr, sc.srcW, sc.srcH)
		bgr = a.fitted
	}
	lines := f.Field
	if a.disp.swapped(sc.preset) {
		lines ^= 1
	}
	if err := a.r.PresentField(lines, bgr); err != nil {
		a.countField(f.Frame, fieldDropped)
		if errors.Is(err, render.ErrClosed) {
			a.disp.fail(fmt.Errorf("show a field: %w", err))
		}
		return
	}
	outcome := fieldNext
	// The next refresh scans the other field's lines.
	if sc.preset.Modeline.Interlaced() && lines == a.r.Raster().Field {
		outcome = fieldLater
	}
	a.countField(f.Frame, outcome)
}

// Audio implements groovyrecv.Handler.
func (a *App) Audio(pcm []byte) { a.player.Push(pcm) }

// SessionEnd implements groovyrecv.Handler.
func (a *App) SessionEnd(reason string) {
	a.player.Stop()
	a.statsMu.Lock()
	st := a.stats
	a.stats = sessionStats{}
	a.statsMu.Unlock()
	slog.Info("cast ended", a.statsAttrs(st)...)

	switch reason {
	case groovyrecv.EndRestart, groovyrecv.EndReplaced:
		// The next SessionStart follows at once.
	case groovyrecv.EndClosed:
		a.disp.logoAfter(a.logoDelay)
	default:
		a.disp.logoAfter(0)
	}
}

// Status implements groovyrecv.Handler. It speaks of the sender's fields: with
// swap_fields its field 0 is on the odd lines, so while those are scanned the
// field being shown is 0.
func (a *App) Status() groovyrecv.Status {
	mode, ready := a.disp.status()
	at := a.r.Raster()
	if a.disp.swapped(mode) {
		at.Field ^= 1
	}
	st := groovyrecv.Status{
		Seq:         at.Seq,
		Line:        at.Line,
		Lines:       at.Lines,
		RasterField: at.Field,
		VideoReady:  ready && a.r.Ready(),
		AudioReady:  a.player.Ready(),
	}
	if at.Lines > 0 {
		st.ActiveStart = at.Lines - mode.FieldHeight()
	}
	return st
}

func describe(ml groovy.Modeline) string {
	scan := "progressive"
	if ml.Interlaced() {
		scan = "interlaced"
	}
	return fmt.Sprintf("%dx%d %s, %.2f Hz", ml.HActive, ml.VActive, scan, ml.FieldRate())
}

func pixelFormat(mode byte) string {
	switch mode {
	case groovy.RGBMode8888:
		return "RGBA8888"
	case groovy.RGBMode565:
		return "RGB565"
	}
	return fmt.Sprintf("number %d", mode)
}
