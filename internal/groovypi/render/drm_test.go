package render

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
)

// Sizes and offsets worked out by hand from the C structs in
// include/uapi/drm/drm.h and drm_mode.h.
func TestDRMStructLayout(t *testing.T) {
	var (
		mode drmModeInfo
		res  drmCardRes
		crtc drmCrtc
		conn drmGetConnector
		fb   drmFbCmd2
		flip drmPageFlip
		dumb drmCreateDumb
		mp   drmMapDumb
		get  drmCrtcGetSequence
		q    drmCrtcQueueSequence
	)
	for _, c := range []struct {
		name      string
		got, want uintptr
	}{
		{"drm_mode_modeinfo", unsafe.Sizeof(mode), 68},
		{"drm_mode_modeinfo.vdisplay", unsafe.Offsetof(mode.VDisplay), 14},
		{"drm_mode_modeinfo.vscan", unsafe.Offsetof(mode.VScan), 22},
		{"drm_mode_modeinfo.vrefresh", unsafe.Offsetof(mode.VRefresh), 24},
		{"drm_mode_modeinfo.flags", unsafe.Offsetof(mode.Flags), 28},
		{"drm_mode_modeinfo.name", unsafe.Offsetof(mode.Name), 36},
		{"drm_mode_card_res", unsafe.Sizeof(res), 64},
		{"drm_mode_card_res.count_fbs", unsafe.Offsetof(res.CountFbs), 32},
		{"drm_mode_crtc", unsafe.Sizeof(crtc), 104},
		{"drm_mode_crtc.crtc_id", unsafe.Offsetof(crtc.CrtcID), 12},
		{"drm_mode_crtc.mode_valid", unsafe.Offsetof(crtc.ModeValid), 32},
		{"drm_mode_crtc.mode", unsafe.Offsetof(crtc.Mode), 36},
		{"drm_mode_get_encoder", unsafe.Sizeof(drmGetEncoder{}), 20},
		{"drm_mode_get_connector", unsafe.Sizeof(conn), 80},
		{"drm_mode_get_connector.count_modes", unsafe.Offsetof(conn.CountModes), 32},
		{"drm_mode_get_connector.connection", unsafe.Offsetof(conn.Connection), 60},
		{"drm_mode_fb_cmd2", unsafe.Sizeof(fb), 104},
		{"drm_mode_fb_cmd2.handles", unsafe.Offsetof(fb.Handles), 20},
		{"drm_mode_fb_cmd2.modifier", unsafe.Offsetof(fb.Modifier), 72},
		{"drm_mode_crtc_page_flip", unsafe.Sizeof(flip), 24},
		{"drm_mode_crtc_page_flip.user_data", unsafe.Offsetof(flip.UserData), 16},
		{"drm_mode_create_dumb", unsafe.Sizeof(dumb), 32},
		{"drm_mode_create_dumb.size", unsafe.Offsetof(dumb.Size), 24},
		{"drm_mode_map_dumb", unsafe.Sizeof(mp), 16},
		{"drm_mode_map_dumb.offset", unsafe.Offsetof(mp.Offset), 8},
		{"drm_mode_destroy_dumb", unsafe.Sizeof(drmDestroyDumb{}), 4},
		{"drm_get_cap", unsafe.Sizeof(drmGetCap{}), 16},
		{"drm_crtc_get_sequence", unsafe.Sizeof(get), 24},
		{"drm_crtc_get_sequence.sequence", unsafe.Offsetof(get.Sequence), 8},
		{"drm_crtc_queue_sequence", unsafe.Sizeof(q), 24},
		{"drm_crtc_queue_sequence.sequence", unsafe.Offsetof(q.Sequence), 8},
		{"drm_crtc_queue_sequence.user_data", unsafe.Offsetof(q.UserData), 16},
	} {
		if c.got != c.want {
			t.Errorf("%s: %d, want %d", c.name, c.got, c.want)
		}
	}
}

// 0xc0000000 | size<<16 | 'd'<<8 | number, with the numbers from drm.h.
func TestDRMIoctlNumbers(t *testing.T) {
	for _, c := range []struct {
		name      string
		got, want uint32
	}{
		{"GET_CAP", ioctlGetCap, 0xc010640c},
		{"CRTC_GET_SEQUENCE", ioctlCrtcGetSequence, 0xc018643b},
		{"CRTC_QUEUE_SEQUENCE", ioctlCrtcQueueSequence, 0xc018643c},
		{"MODE_GETRESOURCES", ioctlGetResources, 0xc04064a0},
		{"MODE_GETCRTC", ioctlGetCrtc, 0xc06864a1},
		{"MODE_SETCRTC", ioctlSetCrtc, 0xc06864a2},
		{"MODE_GETENCODER", ioctlGetEncoder, 0xc01464a6},
		{"MODE_GETCONNECTOR", ioctlGetConnector, 0xc05064a7},
		{"MODE_RMFB", ioctlRmFb, 0xc00464af},
		{"MODE_PAGE_FLIP", ioctlPageFlip, 0xc01864b0},
		{"MODE_CREATE_DUMB", ioctlCreateDumb, 0xc02064b2},
		{"MODE_MAP_DUMB", ioctlMapDumb, 0xc01064b3},
		{"MODE_DESTROY_DUMB", ioctlDestroyDumb, 0xc00464b4},
		{"MODE_ADDFB2", ioctlAddFb2, 0xc06864b8},
	} {
		if c.got != c.want {
			t.Errorf("%s: %#x, want %#x", c.name, c.got, c.want)
		}
	}
	if ioctlSetMaster != 0x641e {
		t.Errorf("SET_MASTER: %#x", ioctlSetMaster)
	}
	if drmFormatRGB888 != 0x34324752 || drmFormatXRGB8888 != 0x34325258 {
		t.Errorf("pixel formats: %#x %#x", drmFormatRGB888, drmFormatXRGB8888)
	}
}

func TestSetModeError(t *testing.T) {
	err := setModeError(syscall.EACCES, syscall.EBUSY)
	if !strings.Contains(err.Error(), "another program is using the display") ||
		!errors.Is(err, syscall.EACCES) || !errors.Is(err, syscall.EBUSY) {
		t.Errorf("got %v", err)
	}
	if err := setModeError(syscall.EPERM, nil); !strings.Contains(err.Error(), "another program") {
		t.Errorf("got %v", err)
	}
	if err := setModeError(syscall.EINVAL, syscall.EBUSY); err != syscall.EINVAL {
		t.Errorf("a refused mode must stay EINVAL: %v", err)
	}
}

func TestModeInfo(t *testing.T) {
	m := modeInfoFor("480i", groovy.NTSC480i60)
	want := drmModeInfo{
		Clock:    13846,
		HDisplay: 720, HSyncStart: 744, HSyncEnd: 809, HTotal: 880,
		VDisplay: 480, VSyncStart: 488, VSyncEnd: 494, VTotal: 525,
		VRefresh: 60,
		Flags:    0x2 | 0x8 | 0x10, // NHSYNC | NVSYNC | INTERLACE
		Type:     0x20,
	}
	copy(want.Name[:], "480i")
	if m != want {
		t.Errorf("480i: %+v", m)
	}
	m = modeInfoFor("240p", groovy.NTSC240p60)
	if m.Clock != 13875 || m.VDisplay != 240 || m.VTotal != 263 || m.Flags != 0x2|0x8 {
		t.Errorf("240p: %+v", m)
	}
}

func TestAppendDRMEvents(t *testing.T) {
	event := func(kind uint32, size int, words ...uint64) []byte {
		b := binary.NativeEndian.AppendUint32(nil, kind)
		b = binary.NativeEndian.AppendUint32(b, uint32(size))
		for _, w := range words {
			b = binary.NativeEndian.AppendUint64(b, w)
		}
		return b
	}
	buf := bytes.Join([][]byte{
		event(3, 32, 7, 1234567, 99), // user_data, time_ns, sequence
		event(0x80000000, 16, 1),     // some driver's own event
		event(2, 32, 8, 0, 0),
	}, nil)
	evs := appendDRMEvents(nil, buf)
	want := []displayEvent{
		{kind: eventRefresh, token: 7, stamp: 1234567 * time.Nanosecond, count: 99},
		{kind: eventFlip, token: 8},
	}
	if len(evs) != 2 || evs[0] != want[0] || evs[1] != want[1] {
		t.Fatalf("got %+v", evs)
	}
	for _, bad := range [][]byte{nil, buf[:5], buf[:31], event(3, 0), event(3, 4), event(2, 8)} {
		if evs := appendDRMEvents(nil, bad); len(evs) != 0 {
			t.Fatalf("%v gave %+v", bad, evs)
		}
	}
}
