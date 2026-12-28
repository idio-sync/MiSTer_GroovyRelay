package audio

import "unsafe"

// The kernel's PCM interface for 64-bit little-endian Linux, from
// include/uapi/sound/asound.h (protocol 2.0.18, rpi-6.12.y). Kept in a portable
// file so that the layout is tested wherever the tests run. "unsigned long"
// fields are spelled uint64; alsa_linux.go is restricted to 64-bit builds.

const (
	hwParamAccess     = 0 // SNDRV_PCM_HW_PARAM_*: masks 0-2, intervals 8-19
	hwParamFormat     = 1
	hwParamSubformat  = 2
	hwParamFirstIntvl = 8
	hwParamChannels   = 10
	hwParamRate       = 11
	hwParamPeriodSize = 13
	hwParamBufferSize = 17
	hwParamLastIntvl  = 19

	accessRWInterleaved = 3 // SNDRV_PCM_ACCESS_RW_INTERLEAVED
	formatS16LE         = 2 // SNDRV_PCM_FORMAT_S16_LE
	subformatStd        = 0 // SNDRV_PCM_SUBFORMAT_STD
)

// sndInterval is struct snd_interval. Flags holds its bit-fields, lowest bit
// first: openmin, openmax, integer, empty.
type sndInterval struct {
	Min, Max uint32
	Flags    uint32
}

const intervalInteger = 1 << 2

type sndMask [8]uint32 // struct snd_mask

type sndPCMHWParams struct {
	Flags     uint32
	Masks     [3]sndMask
	Mres      [5]sndMask
	Intervals [hwParamLastIntvl - hwParamFirstIntvl + 1]sndInterval
	Ires      [9]sndInterval
	Rmask     uint32
	Cmask     uint32
	Info      uint32
	Msbits    uint32
	RateNum   uint32
	RateDen   uint32
	FifoSize  uint64
	Sync      [16]byte
	Reserved  [48]byte
}

type sndPCMSWParams struct {
	TstampMode       int32
	PeriodStep       uint32
	SleepMin         uint32
	_                uint32 // alignment
	AvailMin         uint64
	XferAlign        uint64
	StartThreshold   uint64
	StopThreshold    uint64
	SilenceThreshold uint64
	SilenceSize      uint64
	Boundary         uint64
	Proto            uint32
	TstampType       uint32
	Reserved         [56]byte
}

type sndXferi struct {
	Result int64
	Buf    unsafe.Pointer
	Frames uint64
}

// Request numbers, built as asm-generic/ioctl.h does: direction, argument size,
// type 'A' and number.
const (
	iocNone  = 0
	iocWrite = 1
	iocRead  = 2

	ioctlHWRefine = (iocRead|iocWrite)<<30 | unsafe.Sizeof(sndPCMHWParams{})<<16 | 'A'<<8 | 0x10
	ioctlHWParams = (iocRead|iocWrite)<<30 | unsafe.Sizeof(sndPCMHWParams{})<<16 | 'A'<<8 | 0x11
	ioctlSWParams = (iocRead|iocWrite)<<30 | unsafe.Sizeof(sndPCMSWParams{})<<16 | 'A'<<8 | 0x13
	ioctlDelay    = iocRead<<30 | unsafe.Sizeof(int64(0))<<16 | 'A'<<8 | 0x21
	ioctlPrepare  = iocNone<<30 | 'A'<<8 | 0x40
	ioctlDrop     = iocNone<<30 | 'A'<<8 | 0x43
	ioctlWriteI   = iocWrite<<30 | unsafe.Sizeof(sndXferi{})<<16 | 'A'<<8 | 0x50
)

// anyHWParams allows every configuration; HW_REFINE narrows it to what the
// hardware can do.
func anyHWParams() sndPCMHWParams {
	var p sndPCMHWParams
	for i := range p.Masks {
		for j := range p.Masks[i] {
			p.Masks[i][j] = ^uint32(0)
		}
	}
	for i := range p.Intervals {
		p.Intervals[i].Max = ^uint32(0)
	}
	p.Rmask = ^uint32(0)
	p.Info = ^uint32(0)
	return p
}

func (p *sndPCMHWParams) setMask(param int, value uint) {
	p.Masks[param] = sndMask{}
	p.Masks[param][value/32] = 1 << (value % 32)
}

func (p *sndPCMHWParams) interval(param int) *sndInterval {
	return &p.Intervals[param-hwParamFirstIntvl]
}

func (p *sndPCMHWParams) setExact(param int, value uint32) {
	*p.interval(param) = sndInterval{Min: value, Max: value, Flags: intervalInteger}
}
