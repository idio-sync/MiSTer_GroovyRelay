package render

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"syscall"
	"time"
	"unsafe"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
)

// The parts of the kernel's DRM interface the KMS renderer uses, from
// include/uapi/drm/drm.h, drm_mode.h and drm_fourcc.h. Field order, widths and
// padding must match the C structs exactly; drm_test.go checks them. They live
// in a portable file so that check runs on any machine.

const (
	drmCapDumbBuffer = 0x1

	drmModeFlagNHSync    = 1 << 1
	drmModeFlagNVSync    = 1 << 3
	drmModeFlagInterlace = 1 << 4
	drmModeTypeUserDef   = 1 << 5

	drmModePageFlipEvent = 0x01

	drmCrtcSequenceNextOnMiss = 0x2

	drmEventFlipComplete = 0x02
	drmEventCrtcSequence = 0x03

	drmFormatRGB888   = uint32('R') | 'G'<<8 | '2'<<16 | '4'<<24 // bytes B, G, R
	drmFormatXRGB8888 = uint32('X') | 'R'<<8 | '2'<<16 | '4'<<24 // bytes B, G, R, x

	drmConnectorVGA = 1
	drmConnectorDPI = 17
)

type drmModeInfo struct {
	Clock      uint32 // kHz
	HDisplay   uint16
	HSyncStart uint16
	HSyncEnd   uint16
	HTotal     uint16
	HSkew      uint16
	VDisplay   uint16
	VSyncStart uint16
	VSyncEnd   uint16
	VTotal     uint16
	VScan      uint16
	VRefresh   uint32
	Flags      uint32
	Type       uint32
	Name       [32]byte
}

type drmCardRes struct {
	FbIDPtr         uint64
	CrtcIDPtr       uint64
	ConnectorIDPtr  uint64
	EncoderIDPtr    uint64
	CountFbs        uint32
	CountCrtcs      uint32
	CountConnectors uint32
	CountEncoders   uint32
	MinWidth        uint32
	MaxWidth        uint32
	MinHeight       uint32
	MaxHeight       uint32
}

type drmCrtc struct {
	SetConnectorsPtr uint64
	CountConnectors  uint32
	CrtcID           uint32
	FbID             uint32
	X                uint32
	Y                uint32
	GammaSize        uint32
	ModeValid        uint32
	Mode             drmModeInfo
}

type drmGetEncoder struct {
	EncoderID      uint32
	EncoderType    uint32
	CrtcID         uint32
	PossibleCrtcs  uint32
	PossibleClones uint32
}

type drmGetConnector struct {
	EncodersPtr     uint64
	ModesPtr        uint64
	PropsPtr        uint64
	PropValuesPtr   uint64
	CountModes      uint32
	CountProps      uint32
	CountEncoders   uint32
	EncoderID       uint32
	ConnectorID     uint32
	ConnectorType   uint32
	ConnectorTypeID uint32
	Connection      uint32
	MmWidth         uint32
	MmHeight        uint32
	Subpixel        uint32
	Pad             uint32
}

type drmFbCmd2 struct {
	FbID        uint32
	Width       uint32
	Height      uint32
	PixelFormat uint32
	Flags       uint32
	Handles     [4]uint32
	Pitches     [4]uint32
	Offsets     [4]uint32
	_           uint32 // C pads here to align the 64-bit modifiers
	Modifier    [4]uint64
}

type drmPageFlip struct {
	CrtcID   uint32
	FbID     uint32
	Flags    uint32
	Reserved uint32
	UserData uint64
}

type drmCreateDumb struct {
	Height uint32
	Width  uint32
	Bpp    uint32
	Flags  uint32
	Handle uint32
	Pitch  uint32
	Size   uint64
}

type drmMapDumb struct {
	Handle uint32
	Pad    uint32
	Offset uint64
}

type drmDestroyDumb struct {
	Handle uint32
}

type drmGetCap struct {
	Capability uint64
	Value      uint64
}

type drmCrtcGetSequence struct {
	CrtcID     uint32
	Active     uint32
	Sequence   uint64
	SequenceNs int64
}

type drmCrtcQueueSequence struct {
	CrtcID   uint32
	Flags    uint32
	Sequence uint64
	UserData uint64
}

// ioctlSetMaster is DRM_IO(0x1e), which takes no argument.
const ioctlSetMaster = uint32('d'<<8 | 0x1e)

// drmIOWR is DRM_IOWR from drm.h: read and write, type 'd'. All of the other
// calls used here are of this kind. The layout is asm-generic/ioctl.h's, which arm64,
// arm and x86 share.
func drmIOWR(nr, size uintptr) uint32 {
	const readWrite = 3
	return uint32(readWrite<<30 | size<<16 | 'd'<<8 | nr)
}

var (
	ioctlGetCap            = drmIOWR(0x0c, unsafe.Sizeof(drmGetCap{}))
	ioctlCrtcGetSequence   = drmIOWR(0x3b, unsafe.Sizeof(drmCrtcGetSequence{}))
	ioctlCrtcQueueSequence = drmIOWR(0x3c, unsafe.Sizeof(drmCrtcQueueSequence{}))
	ioctlGetResources      = drmIOWR(0xa0, unsafe.Sizeof(drmCardRes{}))
	ioctlGetCrtc           = drmIOWR(0xa1, unsafe.Sizeof(drmCrtc{}))
	ioctlSetCrtc           = drmIOWR(0xa2, unsafe.Sizeof(drmCrtc{}))
	ioctlGetEncoder        = drmIOWR(0xa6, unsafe.Sizeof(drmGetEncoder{}))
	ioctlGetConnector      = drmIOWR(0xa7, unsafe.Sizeof(drmGetConnector{}))
	ioctlRmFb              = drmIOWR(0xaf, unsafe.Sizeof(uint32(0)))
	ioctlPageFlip          = drmIOWR(0xb0, unsafe.Sizeof(drmPageFlip{}))
	ioctlCreateDumb        = drmIOWR(0xb2, unsafe.Sizeof(drmCreateDumb{}))
	ioctlMapDumb           = drmIOWR(0xb3, unsafe.Sizeof(drmMapDumb{}))
	ioctlDestroyDumb       = drmIOWR(0xb4, unsafe.Sizeof(drmDestroyDumb{}))
	ioctlAddFb2            = drmIOWR(0xb8, unsafe.Sizeof(drmFbCmd2{}))
)

// modeInfoFor turns a modeline into the kernel's form. Vertical timings stay
// full-frame for interlaced modes; the kernel halves them. Both syncs are
// active low, as the PVM setup expects.
func modeInfoFor(name string, ml groovy.Modeline) drmModeInfo {
	m := drmModeInfo{
		Clock:      uint32(math.Round(ml.PClock * 1000)),
		HDisplay:   ml.HActive,
		HSyncStart: ml.HBegin,
		HSyncEnd:   ml.HEnd,
		HTotal:     ml.HTotal,
		VDisplay:   ml.VActive,
		VSyncStart: ml.VBegin,
		VSyncEnd:   ml.VEnd,
		VTotal:     ml.VTotal,
		VRefresh:   uint32(math.Round(ml.FieldRate())),
		Flags:      drmModeFlagNHSync | drmModeFlagNVSync,
		Type:       drmModeTypeUserDef,
	}
	if ml.Interlaced() {
		m.Flags |= drmModeFlagInterlace
	}
	copy(m.Name[:len(m.Name)-1], name)
	return m
}

// setModeError explains why a mode set failed. Only the DRM master may set
// modes, so a refusal for lack of permission means someone else is master.
// masterErr is what asking to become master gave.
func setModeError(err, masterErr error) error {
	if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
		if masterErr != nil {
			err = fmt.Errorf("%w (taking control: %w)", err, masterErr)
		}
		return fmt.Errorf("another program is using the display: %w", err)
	}
	return err
}

type eventKind int

const (
	eventRefresh eventKind = iota // a refresh started
	eventFlip                     // a flip took effect; its old buffer is free
)

// displayEvent is one event from the kernel.
type displayEvent struct {
	kind  eventKind
	token uint64        // what the request was tagged with
	count uint64        // refreshes only: the kernel's vblank count
	stamp time.Duration // refreshes only: the kernel's timestamp
}

// appendDRMEvents decodes what read() on a DRM device returned. Unknown events
// are skipped.
func appendDRMEvents(evs []displayEvent, b []byte) []displayEvent {
	const header, body = 8, 32 // both events used here are 32 bytes in all
	for len(b) >= header {
		kind := binary.NativeEndian.Uint32(b)
		size := int(binary.NativeEndian.Uint32(b[4:]))
		if size < header || size > len(b) {
			break
		}
		if size >= body {
			token := binary.NativeEndian.Uint64(b[8:])
			switch kind {
			case drmEventCrtcSequence:
				evs = append(evs, displayEvent{
					kind:  eventRefresh,
					token: token,
					stamp: time.Duration(binary.NativeEndian.Uint64(b[16:])),
					count: binary.NativeEndian.Uint64(b[24:]),
				})
			case drmEventFlipComplete:
				evs = append(evs, displayEvent{kind: eventFlip, token: token})
			}
		}
		b = b[size:]
	}
	return evs
}

// drmConnectorNames are the kernel's names for connector types, as seen under
// /sys/class/drm, for messages and for choosing a connector by name.
var drmConnectorNames = map[uint32]string{
	1: "VGA", 2: "DVI-I", 3: "DVI-D", 4: "DVI-A", 5: "Composite", 6: "SVIDEO",
	7: "LVDS", 8: "Component", 9: "DIN", 10: "DP", 11: "HDMI-A", 12: "HDMI-B",
	13: "TV", 14: "eDP", 15: "Virtual", 16: "DSI", 17: "DPI", 18: "Writeback",
	19: "SPI", 20: "USB",
}
