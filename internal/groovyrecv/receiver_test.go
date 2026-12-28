package groovyrecv

import (
	"bytes"
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovynet"
)

// syncHandler is a Handler that can be read while Run is running.
type syncHandler struct {
	mu     sync.Mutex
	fields [][]byte
	audio  int
	ends   chan string
}

func (h *syncHandler) SessionStart(Session) {}
func (h *syncHandler) Mode(groovy.Modeline) {}
func (h *syncHandler) Field(f Field) {
	h.mu.Lock()
	h.fields = append(h.fields, bytes.Clone(f.BGR))
	h.mu.Unlock()
}
func (h *syncHandler) Audio(pcm []byte) {
	h.mu.Lock()
	h.audio += len(pcm)
	h.mu.Unlock()
}
func (h *syncHandler) SessionEnd(reason string) { h.ends <- reason }
func (h *syncHandler) Status() Status {
	return Status{Seq: 1, Line: 1, Lines: 262, VideoReady: true, AudioReady: true}
}

func startReceiver(t *testing.T, o Options) (*syncHandler, int, func() error) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	h := &syncHandler{ends: make(chan string, 8)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- New(conn, h, o).Run(ctx) }()
	var once sync.Once
	var result error
	stop := func() error {
		once.Do(func() {
			cancel()
			select {
			case result = <-done:
			case <-time.After(2 * time.Second):
				t.Error("Run did not stop")
			}
		})
		return result
	}
	t.Cleanup(func() { _ = stop() })
	return h, conn.LocalAddr().(*net.UDPAddr).Port, stop
}

// The relay's own sender, over a real socket and with full-size fields.
func TestReceiver_WithRelaySender(t *testing.T) {
	h, port, stop := startReceiver(t, Options{})
	s, err := groovynet.NewSender("127.0.0.1", port, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v, err := s.ProbeVersion(time.Second); err != nil || v != 1 {
		t.Fatalf("version = %d, %v", v, err)
	}
	ack, err := s.SendInitAwaitACK(initPkt(1), time.Second)
	if err != nil || !ack.AudioReady() {
		t.Fatalf("INIT: %+v, %v", ack, err)
	}
	acks := make(chan groovy.ACK, 8)
	d := groovynet.NewDrainer(s, acks)
	go d.Run()
	defer d.Stop()

	_ = s.Send(groovy.BuildSwitchres(groovy.NTSC480i60))
	pic := noise(1, 720*240*3)
	p := lz4Block(pic)
	_ = s.Send(groovy.BuildBlitHeader(groovy.BlitOpts{Frame: 1, Compressed: true, CompressedSize: uint32(len(p))}))
	select {
	case a := <-acks:
		if a.FrameEcho != 1 {
			t.Errorf("echo = %d", a.FrameEcho)
		}
	case <-time.After(time.Second):
		t.Fatal("no ACK before the payload")
	}
	_ = s.SendPayload(p)
	_ = s.Send(groovy.BuildAudioHeader(3200))
	_ = s.SendPayload(make([]byte, 3200))
	_ = s.Send(groovy.BuildClose())
	select {
	case reason := <-h.ends:
		if reason != EndClosed {
			t.Errorf("reason = %q", reason)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CLOSE not seen")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.fields) != 1 || !bytes.Equal(h.fields[0], pic) || h.audio != 3200 {
		t.Errorf("%d fields, %d bytes of audio", len(h.fields), h.audio)
	}
	if err := stop(); err != nil {
		t.Errorf("Run = %v", err)
	}
}

func TestReceiver_TimeoutAndShutdown(t *testing.T) {
	h, port, stop := startReceiver(t, Options{Timeout: 20 * time.Millisecond})
	c, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write(initPkt(0))
	select {
	case reason := <-h.ends:
		if reason != EndTimeout {
			t.Errorf("reason = %q", reason)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no timeout")
	}
	if err := stop(); err != nil {
		t.Errorf("Run = %v", err)
	}
}

func TestReceiver_ShutdownEndsSession(t *testing.T) {
	h, port, stop := startReceiver(t, Options{})
	s, err := groovynet.NewSender("127.0.0.1", port, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.SendInitAwaitACK(initPkt(0), time.Second); err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil {
		t.Errorf("Run = %v", err)
	}
	if reason := <-h.ends; reason != EndShutdown {
		t.Errorf("reason = %q", reason)
	}
}

func BenchmarkDeltaField(b *testing.B) {
	const n = 720 * 240 * 3
	d := NewFieldDecoder()
	if _, err := d.DecodeLZ4(BlitHeader{Compressed: true}, lz4Block(noise(1, n)), n); err != nil {
		b.Fatal(err)
	}
	delta := make([]byte, n)
	copy(delta[1000:], noise(2, n/5))
	payload := lz4Block(delta)
	hdr := BlitHeader{Compressed: true, Delta: true}
	b.ReportAllocs()
	b.SetBytes(n)
	for b.Loop() {
		if _, err := d.DecodeLZ4(hdr, payload, n); err != nil {
			b.Fatal(err)
		}
	}
}
