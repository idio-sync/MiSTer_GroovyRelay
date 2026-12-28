package audio

import (
	"testing"
	"unsafe"
)

// The expected numbers were printed by clang for aarch64-linux-gnu from the
// rpi-6.12.y include/uapi/sound/asound.h and asm-generic/ioctl.h.
func TestALSALayoutMatchesKernelHeader(t *testing.T) {
	var (
		iv sndInterval
		hw sndPCMHWParams
		sw sndPCMSWParams
		x  sndXferi
	)
	for _, c := range []struct {
		name      string
		got, want uintptr
	}{
		{"sizeof snd_interval", unsafe.Sizeof(iv), 12},
		{"sizeof snd_mask", unsafe.Sizeof(sndMask{}), 32},
		{"sizeof snd_pcm_hw_params", unsafe.Sizeof(hw), 608},
		{"sizeof snd_pcm_sw_params", unsafe.Sizeof(sw), 136},
		{"sizeof snd_xferi", unsafe.Sizeof(x), 24},
		{"hw masks", unsafe.Offsetof(hw.Masks), 4},
		{"hw mres", unsafe.Offsetof(hw.Mres), 100},
		{"hw intervals", unsafe.Offsetof(hw.Intervals), 260},
		{"hw ires", unsafe.Offsetof(hw.Ires), 404},
		{"hw rmask", unsafe.Offsetof(hw.Rmask), 512},
		{"hw cmask", unsafe.Offsetof(hw.Cmask), 516},
		{"hw info", unsafe.Offsetof(hw.Info), 520},
		{"hw msbits", unsafe.Offsetof(hw.Msbits), 524},
		{"hw rate_num", unsafe.Offsetof(hw.RateNum), 528},
		{"hw rate_den", unsafe.Offsetof(hw.RateDen), 532},
		{"hw fifo_size", unsafe.Offsetof(hw.FifoSize), 536},
		{"hw sync", unsafe.Offsetof(hw.Sync), 544},
		{"hw reserved", unsafe.Offsetof(hw.Reserved), 560},
		{"sw period_step", unsafe.Offsetof(sw.PeriodStep), 4},
		{"sw sleep_min", unsafe.Offsetof(sw.SleepMin), 8},
		{"sw avail_min", unsafe.Offsetof(sw.AvailMin), 16},
		{"sw xfer_align", unsafe.Offsetof(sw.XferAlign), 24},
		{"sw start_threshold", unsafe.Offsetof(sw.StartThreshold), 32},
		{"sw stop_threshold", unsafe.Offsetof(sw.StopThreshold), 40},
		{"sw silence_threshold", unsafe.Offsetof(sw.SilenceThreshold), 48},
		{"sw silence_size", unsafe.Offsetof(sw.SilenceSize), 56},
		{"sw boundary", unsafe.Offsetof(sw.Boundary), 64},
		{"sw proto", unsafe.Offsetof(sw.Proto), 72},
		{"sw tstamp_type", unsafe.Offsetof(sw.TstampType), 76},
		{"sw reserved", unsafe.Offsetof(sw.Reserved), 80},
		{"xferi buf", unsafe.Offsetof(x.Buf), 8},
		{"xferi frames", unsafe.Offsetof(x.Frames), 16},
		{"HW_REFINE", ioctlHWRefine, 0xc2604110},
		{"HW_PARAMS", ioctlHWParams, 0xc2604111},
		{"SW_PARAMS", ioctlSWParams, 0xc0884113},
		{"DELAY", ioctlDelay, 0x80084121},
		{"PREPARE", ioctlPrepare, 0x4140},
		{"DROP", ioctlDrop, 0x4143},
		{"WRITEI_FRAMES", ioctlWriteI, 0x40184150},
	} {
		if c.got != c.want {
			t.Errorf("%s = %#x, want %#x", c.name, c.got, c.want)
		}
	}
}
