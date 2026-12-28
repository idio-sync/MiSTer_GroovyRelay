package groovyrecv

import (
	"bytes"
	"testing"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
)

func TestAddBytes_WrapsPerByte(t *testing.T) {
	for _, n := range []int{0, 1, 7, 8, 9, 4096 + 5} {
		a, b := noise(1, n), noise(2, n)
		want := make([]byte, n)
		for i := range want {
			want[i] = a[i] + b[i]
		}
		addBytes(a, b)
		if !bytes.Equal(a, want) {
			t.Errorf("length %d: wrong sum", n)
		}
	}
}

func TestDecodeLZ4(t *testing.T) {
	const n = 5000
	a, b := noise(1, n), noise(2, n)
	delta := make([]byte, n)
	for i := range delta {
		delta[i] = b[i] - a[i]
	}
	full := BlitHeader{Compressed: true}
	dlt := BlitHeader{Compressed: true, Delta: true}

	d := NewFieldDecoder()
	if _, err := d.DecodeLZ4(dlt, lz4Block(delta), n); err == nil {
		t.Error("delta without history decoded")
	}
	if got, err := d.DecodeLZ4(full, lz4Block(a), n); err != nil || !bytes.Equal(got, a) {
		t.Fatalf("full: %v", err)
	}
	if got, err := d.DecodeLZ4(dlt, lz4Block(delta), n); err != nil || !bytes.Equal(got, b) {
		t.Fatalf("delta: %v", err)
	}
	// A field that fails to decode takes the history with it.
	if _, err := d.DecodeLZ4(dlt, lz4Block(delta)[:100], n); err == nil {
		t.Error("truncated block decoded")
	}
	if d.HasHistory(0) {
		t.Error("history survived a failed field")
	}
	if _, err := d.DecodeLZ4(full, lz4Block(a[:n-1]), n); err == nil {
		t.Error("short field accepted")
	}
	// Each polarity has its own history.
	_, _ = d.DecodeLZ4(full, lz4Block(a), n)
	_, _ = d.DecodeLZ4(BlitHeader{Compressed: true, Field: 1}, lz4Block(b), n)
	d.Invalidate(1)
	if !d.HasHistory(0) || d.HasHistory(1) {
		t.Error("Invalidate(1) touched the wrong polarity")
	}
	d.Reset()
	if d.HasHistory(0) {
		t.Error("Reset left history")
	}
}

func TestReassembler_ResetReusesBuffer(t *testing.T) {
	r := NewReassembler(100)
	r.Write(make([]byte, 100))
	before := &r.Bytes()[0]
	r.Reset(50)
	if r.Remaining() != 50 || len(r.Bytes()) != 0 {
		t.Fatalf("after Reset: %d missing, %d held", r.Remaining(), len(r.Bytes()))
	}
	if !r.Write(make([]byte, 50)) || &r.Bytes()[0] != before {
		t.Error("buffer not reused")
	}
}

func TestParseModeline_RoundTrip(t *testing.T) {
	for _, ml := range []groovy.Modeline{groovy.NTSC480i60, groovy.NTSC240p60, groovy.PAL576i50} {
		got, err := ParseModeline(groovy.BuildSwitchres(ml))
		if err != nil || got != ml {
			t.Errorf("got %+v, %v; want %+v", got, err, ml)
		}
	}
	if _, err := ParseModeline(make([]byte, 26)); err == nil {
		t.Error("wrong command accepted")
	}
	if _, err := ParseModeline(groovy.BuildSwitchres(groovy.NTSC480i60)[:25]); err == nil {
		t.Error("short packet accepted")
	}
}
