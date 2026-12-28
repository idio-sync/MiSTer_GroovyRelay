package audio

import (
	"errors"
	"fmt"
	"runtime"
	"time"
	"unsafe"
)

const (
	alsaPeriodTime = 10 * time.Millisecond
	alsaBufferTime = 80 * time.Millisecond
	// The device starts by itself once this much is written. Less than the
	// Player's prefill, so a start never has to wait for later audio.
	alsaStartTime = 20 * time.Millisecond

	alsaPollInterval = 5 * time.Millisecond
	// A running device frees space every period. After this long without any it
	// has hung, and reopening it is the only thing left to try.
	alsaStallLimit = time.Second
)

// Portable names for the errnos that mean something to alsaPCM.
var (
	errXrun        = errors.New("stream stopped by an underrun") // EPIPE, ESTRPIPE
	errFull        = errors.New("device buffer full")            // EAGAIN
	errUnsupported = errors.New("configuration not supported")   // EINVAL
)

// ioctlFunc performs a PCM ioctl, translating errnos to the errors above. arg
// is nil or points to the structure the request takes.
type ioctlFunc func(req uintptr, arg unsafe.Pointer) error

// alsaPCM is an ALSA playback stream, driven through ioctl so that everything
// but the system calls can be tested anywhere.
type alsaPCM struct {
	name       string // for errors
	ioctl      ioctlFunc
	closeFile  func() error
	sleep      func(time.Duration)
	frameBytes int

	bufferFrames, periodFrames uint32

	// needPrepare: the stream is stopped, and must be prepared before it takes
	// audio.
	needPrepare bool
}

// configure negotiates the format and buffering, and leaves the stream ready
// for the first Write.
func (a *alsaPCM) configure(rate, channels int) error {
	if (rate != 44100 && rate != 48000) || channels != 2 {
		return fmt.Errorf("audio device %s: %d Hz with %d channels is not supported; "+
			"need 44100 or 48000 Hz stereo", a.name, rate, channels)
	}
	a.frameBytes = channels * bytesPerSample

	hw := anyHWParams()
	hw.setMask(hwParamAccess, accessRWInterleaved)
	hw.setMask(hwParamFormat, formatS16LE)
	hw.setMask(hwParamSubformat, subformatStd)
	hw.setExact(hwParamChannels, uint32(channels))
	if err := a.refine(&hw); err != nil {
		return fmt.Errorf("audio device %s does not accept 16-bit stereo: %w", a.name, err)
	}
	// Settle the rate separately, so that the error can name it.
	rates := *hw.interval(hwParamRate)
	hw.setExact(hwParamRate, uint32(rate))
	if err := a.refine(&hw); err != nil {
		return fmt.Errorf("audio device %s does not accept %d Hz (its range is %d-%d Hz): %w",
			a.name, rate, rates.Min, rates.Max, err)
	}

	// Within the ranges given, the kernel picks the shortest period and then
	// the largest buffer (snd_pcm_hw_params_choose). So bound the period from
	// below and the buffer from above.
	want := hw
	period, buffer := want.interval(hwParamPeriodSize), want.interval(hwParamBufferSize)
	period.Min = clampFrames(alsaPeriodTime, rate, *period)
	buffer.Max = clampFrames(alsaBufferTime, rate, *buffer)
	err := a.ioctl(ioctlHWParams, unsafe.Pointer(&want))
	if errors.Is(err, errUnsupported) {
		// Take whatever buffering the driver insists on: the Player limits
		// latency itself.
		want = hw
		err = a.ioctl(ioctlHWParams, unsafe.Pointer(&want))
	}
	if err != nil {
		return fmt.Errorf("configure audio device %s for %d Hz stereo: %w", a.name, rate, err)
	}
	a.periodFrames = want.interval(hwParamPeriodSize).Min
	a.bufferFrames = want.interval(hwParamBufferSize).Min

	start := uint32(int64(alsaStartTime) * int64(rate) / int64(time.Second))
	sw := sndPCMSWParams{
		PeriodStep:     1,
		AvailMin:       uint64(max(1, a.periodFrames)),
		XferAlign:      1,
		StartThreshold: uint64(max(1, min(start, a.bufferFrames))),
		// Stop when empty, rather than replaying stale buffer contents.
		StopThreshold: uint64(a.bufferFrames),
	}
	if err := a.ioctl(ioctlSWParams, unsafe.Pointer(&sw)); err != nil {
		return fmt.Errorf("set start and stop levels of audio device %s: %w", a.name, err)
	}
	a.needPrepare = true
	return nil
}

func (a *alsaPCM) refine(hw *sndPCMHWParams) error {
	hw.Rmask = ^uint32(0) // reconsider everything; the kernel clears this
	return a.ioctl(ioctlHWRefine, unsafe.Pointer(hw))
}

func clampFrames(d time.Duration, rate int, allowed sndInterval) uint32 {
	n := uint32(int64(d) * int64(rate) / int64(time.Second))
	return max(allowed.Min, min(n, allowed.Max))
}

// Write queues whole frames, waiting for space. It returns ErrUnderrun if the
// device had stopped, in which case nothing more was queued.
func (a *alsaPCM) Write(pcm []byte) (int, error) {
	total := len(pcm) / a.frameBytes
	if total == 0 {
		return 0, nil
	}
	if a.needPrepare {
		// Prepared here rather than on opening or on the underrun, because the
		// Pi's headphone driver measures the delay from this moment until its
		// first progress report. Time spent waiting for audio would count as
		// audio played.
		if err := a.ioctl(ioctlPrepare, nil); err != nil {
			return 0, fmt.Errorf("prepare audio device %s: %w", a.name, err)
		}
		a.needPrepare = false
	}
	written := 0
	var waited time.Duration
	for written < total {
		x := sndXferi{
			Buf:    unsafe.Pointer(&pcm[written*a.frameBytes]),
			Frames: uint64(total - written),
		}
		err := a.ioctl(ioctlWriteI, unsafe.Pointer(&x))
		runtime.KeepAlive(pcm)
		switch {
		case err == nil && x.Result > 0:
			written += int(x.Result)
			waited = 0
		case err == nil || errors.Is(err, errFull):
			if waited >= alsaStallLimit {
				return written, fmt.Errorf("audio device %s stopped taking audio", a.name)
			}
			a.sleep(alsaPollInterval)
			waited += alsaPollInterval
		case errors.Is(err, errXrun):
			a.needPrepare = true
			return written, ErrUnderrun
		default:
			return written, fmt.Errorf("write to audio device %s: %w", a.name, err)
		}
	}
	return written, nil
}

// Delay reports the frames queued in the device; 0 only when it has stopped.
func (a *alsaPCM) Delay() (int, error) {
	if a.needPrepare {
		return 0, nil
	}
	var frames int64
	err := a.ioctl(ioctlDelay, unsafe.Pointer(&frames))
	if errors.Is(err, errXrun) {
		a.needPrepare = true
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("query audio device %s: %w", a.name, err)
	}
	// The Pi's headphone driver interpolates between progress reports and can
	// overshoot below zero while still playing. That is not an underrun.
	return int(max(1, frames)), nil
}

func (a *alsaPCM) Close() error {
	// Discard what is queued. Closing would do so too, but only once the last
	// reference to the file is gone.
	dropErr := a.ioctl(ioctlDrop, nil)
	if err := a.closeFile(); err != nil {
		return fmt.Errorf("close audio device %s: %w", a.name, err)
	}
	if dropErr != nil {
		return fmt.Errorf("stop audio device %s: %w", a.name, dropErr)
	}
	return nil
}
