package audio

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// fakeKernel answers the PCM ioctls the way sound/core/pcm_native.c does, for
// one stereo stream. Time passes only in sleep.
type fakeKernel struct {
	t *testing.T

	minRate, maxRate     uint32
	minPeriod, maxPeriod uint32
	minBuffer, maxBuffer uint32

	state          string // open, setup, prepared, running, xrun
	period, buffer uint32
	start          uint64
	queued         float64
	hung           bool  // running, but not consuming
	fail           error // returned by every request
	delayOffset    int64
	got            []byte
	prepares       int
	drops, closes  int
}

func newFakeKernel(t *testing.T) *fakeKernel {
	return &fakeKernel{t: t, minRate: 8000, maxRate: 192000,
		minPeriod: 444, maxPeriod: 65536, minBuffer: 888, maxBuffer: 131072, state: "open"}
}

func (k *fakeKernel) pcm() *alsaPCM {
	return &alsaPCM{
		name:      "test",
		ioctl:     k.ioctl,
		closeFile: func() error { k.closes++; return nil },
		sleep:     k.sleep,
	}
}

func (k *fakeKernel) sleep(d time.Duration) {
	if k.state != "running" || k.hung {
		return
	}
	k.queued -= d.Seconds() * 48000
	if k.queued <= 0 {
		k.queued, k.state = 0, "xrun"
	}
}

func narrow(iv *sndInterval, lo, hi uint32) error {
	iv.Min, iv.Max = max(iv.Min, lo), min(iv.Max, hi)
	if iv.Min > iv.Max {
		return errUnsupported
	}
	return nil
}

func (k *fakeKernel) refine(p *sndPCMHWParams) error {
	if p.Rmask != ^uint32(0) {
		k.t.Errorf("refine with rmask %#x", p.Rmask)
	}
	p.Rmask = 0
	return errors.Join(
		narrow(p.interval(hwParamRate), k.minRate, k.maxRate),
		narrow(p.interval(hwParamPeriodSize), k.minPeriod, k.maxPeriod),
		narrow(p.interval(hwParamBufferSize), k.minBuffer, k.maxBuffer))
}

func (k *fakeKernel) ioctl(req uintptr, arg unsafe.Pointer) error {
	if k.fail != nil {
		return k.fail
	}
	switch req {
	case ioctlHWRefine:
		return k.refine((*sndPCMHWParams)(arg))
	case ioctlHWParams:
		p := (*sndPCMHWParams)(arg)
		p.Rmask = ^uint32(0)
		if err := k.refine(p); err != nil {
			return err
		}
		if p.Masks[hwParamAccess][0] != 1<<3 || p.Masks[hwParamFormat][0] != 1<<2 || p.Masks[hwParamSubformat][0] != 1 {
			k.t.Errorf("masks = %v", p.Masks)
		}
		if ch := *p.interval(hwParamChannels); ch.Min != 2 || ch.Max != 2 {
			k.t.Errorf("channels = %v", ch)
		}
		period, buffer := p.interval(hwParamPeriodSize), p.interval(hwParamBufferSize)
		period.Max, buffer.Min = period.Min, buffer.Max
		k.period, k.buffer, k.state = period.Min, buffer.Min, "setup"
	case ioctlSWParams:
		p := (*sndPCMSWParams)(arg)
		if p.AvailMin == 0 || p.StopThreshold != uint64(k.buffer) {
			k.t.Errorf("sw params = %+v", p)
		}
		k.start = p.StartThreshold
	case ioctlPrepare:
		if k.state == "open" || k.state == "running" {
			k.t.Errorf("prepare while %s", k.state)
		}
		k.state, k.queued = "prepared", 0
		k.prepares++
	case ioctlDrop:
		k.state, k.queued = "setup", 0
		k.drops++
	case ioctlDelay:
		switch k.state {
		case "xrun":
			return errXrun
		case "prepared", "running":
			*(*int64)(arg) = int64(k.queued) + k.delayOffset
		default:
			k.t.Errorf("delay while %s", k.state)
		}
	case ioctlWriteI:
		x := (*sndXferi)(arg)
		switch k.state {
		case "xrun":
			return errXrun
		case "prepared", "running":
		default:
			k.t.Errorf("write while %s", k.state)
		}
		n := min(uint64(float64(k.buffer)-k.queued), x.Frames)
		if n == 0 {
			return errFull
		}
		k.got = append(k.got, unsafe.Slice((*byte)(x.Buf), n*4)...)
		k.queued += float64(n)
		x.Result = int64(n)
		if k.queued >= float64(k.start) {
			k.state = "running"
		}
	default:
		k.t.Errorf("unexpected ioctl %#x", req)
	}
	return nil
}

func TestALSANegotiatesBuffering(t *testing.T) {
	for _, c := range []struct {
		name           string
		rate           int
		change         func(*fakeKernel)
		period, buffer uint32
	}{
		{"pi headphones 48k", 48000, func(*fakeKernel) {}, 480, 3840},
		{"pi headphones 44.1k", 44100, func(*fakeKernel) {}, 444, 3528},
		{"only long periods", 48000, func(k *fakeKernel) { k.minPeriod = 1024 }, 1024, 3840},
		{"only big buffers", 48000, func(k *fakeKernel) { k.minBuffer = 8192 }, 480, 8192},
	} {
		k := newFakeKernel(t)
		c.change(k)
		a := k.pcm()
		if err := a.configure(c.rate, 2); err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if k.period != c.period || k.buffer != c.buffer {
			t.Errorf("%s: period %d buffer %d, want %d and %d", c.name, k.period, k.buffer, c.period, c.buffer)
		}
		if want := uint64(c.rate / 50); k.start != want {
			t.Errorf("%s: start threshold %d, want %d", c.name, k.start, want)
		}
	}
}

func TestALSARejectionsAreClear(t *testing.T) {
	k := newFakeKernel(t)
	k.maxRate = 44100
	err := k.pcm().configure(48000, 2)
	if err == nil || !strings.Contains(err.Error(), "test does not accept 48000 Hz") || !strings.Contains(err.Error(), "8000-44100") {
		t.Errorf("unsupported rate: %v", err)
	}
	for _, f := range [][2]int{{22050, 2}, {48000, 1}} {
		if err := newFakeKernel(t).pcm().configure(f[0], f[1]); err == nil || !strings.Contains(err.Error(), "not supported") {
			t.Errorf("%v: %v", f, err)
		}
	}
}

func openFake(t *testing.T, k *fakeKernel) *alsaPCM {
	t.Helper()
	a := k.pcm()
	if err := a.configure(48000, 2); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestALSAWritesEverythingAcrossFullBuffer(t *testing.T) {
	k := newFakeKernel(t)
	a := openFake(t, k)
	pcm := ramp(0, 10000) // more than two buffers
	n, err := a.Write(pcm)
	if n != 10000 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if !bytes.Equal(k.got, pcm) {
		t.Error("device did not receive the audio intact")
	}
}

func TestALSAUnderrunIsReportedThenRecovers(t *testing.T) {
	k := newFakeKernel(t)
	a := openFake(t, k)
	if d, err := a.Delay(); d != 0 || err != nil {
		t.Fatalf("Delay before audio = %d, %v", d, err)
	}
	if k.prepares != 0 {
		t.Error("prepared before the first audio")
	}
	if _, err := a.Write(ramp(0, 1920)); err != nil {
		t.Fatal(err)
	}
	if d, _ := a.Delay(); d != 1920 {
		t.Errorf("Delay = %d, want 1920", d)
	}
	k.delayOffset = -5000 // driver's interpolation overshooting
	if d, _ := a.Delay(); d != 1 {
		t.Errorf("Delay of a playing device = %d, want 1", d)
	}
	k.delayOffset = 0

	k.sleep(time.Second)
	if n, err := a.Write(ramp(0, 480)); n != 0 || !errors.Is(err, ErrUnderrun) {
		t.Fatalf("Write after underrun = %d, %v", n, err)
	}
	if d, err := a.Delay(); d != 0 || err != nil {
		t.Errorf("Delay after underrun = %d, %v", d, err)
	}
	if n, err := a.Write(ramp(0, 1920)); n != 1920 || err != nil {
		t.Fatalf("Write after recovery = %d, %v", n, err)
	}
	// The same, with Delay being the first to notice.
	k.sleep(time.Second)
	if d, err := a.Delay(); d != 0 || err != nil {
		t.Errorf("Delay at underrun = %d, %v", d, err)
	}
	if n, err := a.Write(ramp(0, 1920)); n != 1920 || err != nil {
		t.Fatalf("Write after Delay found the underrun = %d, %v", n, err)
	}
	if k.prepares != 3 {
		t.Errorf("prepared %d times, want 3", k.prepares)
	}
}

func TestALSAHungAndUnpluggedDevicesFail(t *testing.T) {
	k := newFakeKernel(t)
	a := openFake(t, k)
	k.hung = true
	if n, err := a.Write(ramp(0, 10000)); n != 3840 || err == nil || !strings.Contains(err.Error(), "stopped taking audio") {
		t.Errorf("Write to hung device = %d, %v", n, err)
	}
	k.fail = errors.New("no such device")
	if _, err := a.Write(ramp(0, 10)); !errors.Is(err, k.fail) {
		t.Errorf("Write to unplugged device: %v", err)
	}
	if _, err := a.Delay(); !errors.Is(err, k.fail) {
		t.Errorf("Delay of unplugged device: %v", err)
	}
	if err := a.Close(); err == nil || k.closes != 1 {
		t.Errorf("Close of unplugged device: %v, file closed %d times", err, k.closes)
	}
}

func TestALSACloseDropsQueuedAudio(t *testing.T) {
	k := newFakeKernel(t)
	a := openFake(t, k)
	a.Write(ramp(0, 1920))
	if err := a.Close(); err != nil || k.drops != 1 || k.closes != 1 {
		t.Errorf("Close = %v; drops %d, closes %d", err, k.drops, k.closes)
	}
}
