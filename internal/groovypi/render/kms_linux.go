package render

import (
	"errors"
	"fmt"
	"math/bits"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// OpenKMS takes over the card that has the VGA666 (the stock vc4-kms-vga666
// overlay makes it a VGA connector). It shows nothing until SetMode.
func OpenKMS(opts KMSOptions) (Renderer, error) {
	cards := []string{opts.Card}
	if opts.Card == "" {
		cards, _ = filepath.Glob("/dev/dri/card*")
		slices.Sort(cards)
	}
	var seen []string
	for _, card := range cards {
		d, err := openCard(card, opts.Connector)
		if err != nil {
			// Normal for a Pi 4: one of its cards is the 3D core.
			seen = append(seen, fmt.Sprintf("%s: %v", card, err))
			continue
		}
		return newKMS(d, opts.Logger), nil
	}
	if len(seen) == 0 {
		seen = []string{"there is no /dev/dri/card*"}
	}
	return nil, fmt.Errorf("render: no VGA or DPI output found; is dtoverlay=vc4-kms-vga666 set? (%s)", strings.Join(seen, "; "))
}

// drmDisplay is a display made of ioctls on one DRM card.
type drmDisplay struct {
	fd        int
	wakeFd    int
	connector uint32
	crtc      uint32
	saved     drmCrtc // output state at open
	changed   bool    // setMode succeeded, so there is something to restore
	buf       [4096]byte
}

var _ display = (*drmDisplay)(nil)

func openCard(path, connector string) (_ *drmDisplay, err error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	d := &drmDisplay{fd: fd, wakeFd: -1}
	defer func() {
		if err != nil {
			d.close()
		}
	}()
	dumb := drmGetCap{Capability: drmCapDumbBuffer}
	if err := ioctl(fd, ioctlGetCap, unsafe.Pointer(&dumb)); err != nil {
		return nil, fmt.Errorf("reading capabilities: %w", err)
	}
	if dumb.Value == 0 {
		return nil, errors.New("no dumb buffer support")
	}
	if err := d.findOutput(connector); err != nil {
		return nil, err
	}
	d.saved.CrtcID = d.crtc
	if err := ioctl(fd, ioctlGetCrtc, unsafe.Pointer(&d.saved)); err != nil {
		return nil, fmt.Errorf("reading the current mode: %w", err)
	}
	if d.wakeFd, err = unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK); err != nil {
		return nil, fmt.Errorf("eventfd: %w", err)
	}
	return d, nil
}

// findOutput picks the connector and a CRTC that can drive it. Connector status
// is ignored: a VGA666 has no detection, so it reads as unknown.
func (d *drmDisplay) findOutput(want string) error {
	crtcs, connectors, err := d.resources()
	if err != nil {
		return err
	}
	var seen []string
	for _, id := range connectors {
		conn, encoders, err := d.getConnector(id)
		if err != nil {
			return fmt.Errorf("reading connector %d: %w", id, err)
		}
		name := fmt.Sprintf("%s-%d", drmConnectorNames[conn.ConnectorType], conn.ConnectorTypeID)
		seen = append(seen, name)
		if want != "" {
			if !strings.EqualFold(name, want) {
				continue
			}
		} else if conn.ConnectorType != drmConnectorVGA && conn.ConnectorType != drmConnectorDPI {
			continue
		}
		for _, encoder := range encoders {
			enc := drmGetEncoder{EncoderID: encoder}
			if err := ioctl(d.fd, ioctlGetEncoder, unsafe.Pointer(&enc)); err != nil {
				return fmt.Errorf("reading encoder %d: %w", encoder, err)
			}
			crtc := enc.CrtcID
			if crtc == 0 {
				first := bits.TrailingZeros32(enc.PossibleCrtcs)
				if first >= len(crtcs) {
					continue
				}
				crtc = crtcs[first]
			}
			d.connector, d.crtc = id, crtc
			return nil
		}
		return fmt.Errorf("connector %s has no usable CRTC", name)
	}
	if len(seen) == 0 {
		return errors.New("no connectors")
	}
	return fmt.Errorf("only has %s", strings.Join(seen, ", "))
}

func (d *drmDisplay) resources() (crtcs, connectors []uint32, err error) {
	for {
		var n drmCardRes
		if err := ioctl(d.fd, ioctlGetResources, unsafe.Pointer(&n)); err != nil {
			return nil, nil, fmt.Errorf("no display outputs: %w", err)
		}
		var pin runtime.Pinner
		crtcs, connectors = make([]uint32, n.CountCrtcs), make([]uint32, n.CountConnectors)
		res := drmCardRes{
			CrtcIDPtr:       userPtr(&pin, crtcs),
			ConnectorIDPtr:  userPtr(&pin, connectors),
			CountCrtcs:      n.CountCrtcs,
			CountConnectors: n.CountConnectors,
		}
		err := ioctl(d.fd, ioctlGetResources, unsafe.Pointer(&res))
		pin.Unpin()
		if err != nil {
			return nil, nil, err
		}
		if res.CountCrtcs <= n.CountCrtcs && res.CountConnectors <= n.CountConnectors {
			return crtcs[:res.CountCrtcs], connectors[:res.CountConnectors], nil
		}
		// Something was plugged in between the two calls.
	}
}

func (d *drmDisplay) getConnector(id uint32) (drmGetConnector, []uint32, error) {
	var pin runtime.Pinner
	defer pin.Unpin()
	// Offering room for one mode stops the kernel from probing the connector,
	// which is slow for HDMI and tells us nothing we use.
	modes := make([]drmModeInfo, 1)
	ask := func(encoders []uint32) (drmGetConnector, error) {
		c := drmGetConnector{
			ConnectorID:   id,
			ModesPtr:      userPtr(&pin, modes),
			CountModes:    1,
			EncodersPtr:   userPtr(&pin, encoders),
			CountEncoders: uint32(len(encoders)),
		}
		err := ioctl(d.fd, ioctlGetConnector, unsafe.Pointer(&c))
		return c, err
	}
	c, err := ask(nil)
	if err != nil {
		return c, nil, err
	}
	encoders := make([]uint32, c.CountEncoders)
	c, err = ask(encoders)
	return c, encoders[:min(len(encoders), int(c.CountEncoders))], err
}

func (d *drmDisplay) createBuffer(w, h int, format uint32) (_ *scanout, err error) {
	s := &scanout{bpp: 3}
	if format == drmFormatXRGB8888 {
		s.bpp = 4
	}
	dumb := drmCreateDumb{Width: uint32(w), Height: uint32(h), Bpp: uint32(s.bpp * 8)}
	if err := ioctl(d.fd, ioctlCreateDumb, unsafe.Pointer(&dumb)); err != nil {
		return nil, fmt.Errorf("creating a display buffer: %w", err)
	}
	s.handle, s.pitch = dumb.Handle, int(dumb.Pitch)
	defer func() {
		if err != nil {
			_ = d.destroyBuffer(s)
		}
	}()
	fb := drmFbCmd2{Width: uint32(w), Height: uint32(h), PixelFormat: format}
	fb.Handles[0], fb.Pitches[0] = dumb.Handle, dumb.Pitch
	if err := ioctl(d.fd, ioctlAddFb2, unsafe.Pointer(&fb)); err != nil {
		return nil, fmt.Errorf("adding a framebuffer: %w", err)
	}
	s.fb = fb.FbID
	m := drmMapDumb{Handle: dumb.Handle}
	if err := ioctl(d.fd, ioctlMapDumb, unsafe.Pointer(&m)); err != nil {
		return nil, fmt.Errorf("mapping a display buffer: %w", err)
	}
	s.mem, err = unix.Mmap(d.fd, int64(m.Offset), int(dumb.Size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("mapping a display buffer: %w", err)
	}
	return s, nil
}

func (d *drmDisplay) destroyBuffer(s *scanout) error {
	var errs []error
	if s.mem != nil {
		errs = append(errs, unix.Munmap(s.mem))
		s.mem = nil
	}
	if s.fb != 0 {
		id := s.fb
		errs = append(errs, ioctl(d.fd, ioctlRmFb, unsafe.Pointer(&id)))
	}
	if s.handle != 0 {
		dumb := drmDestroyDumb{Handle: s.handle}
		errs = append(errs, ioctl(d.fd, ioctlDestroyDumb, unsafe.Pointer(&dumb)))
	}
	return errors.Join(errs...)
}

func (d *drmDisplay) setMode(mode drmModeInfo, fb uint32) error {
	// Opening the card makes us master only if nobody else was at that moment,
	// so ask again: whoever it was may have gone. It is harmless if we already
	// are master, and if it fails the mode set tells us whether that matters.
	masterErr := ioctl(d.fd, ioctlSetMaster, nil)
	if err := d.setCrtc(drmCrtc{FbID: fb, ModeValid: 1, Mode: mode}); err != nil {
		return setModeError(err, masterErr)
	}
	d.changed = true
	return nil
}

// setCrtc applies c to our CRTC, on our connector if it has a mode.
func (d *drmDisplay) setCrtc(c drmCrtc) error {
	var pin runtime.Pinner
	defer pin.Unpin()
	c.CrtcID = d.crtc
	c.SetConnectorsPtr, c.CountConnectors = 0, 0
	if c.ModeValid != 0 {
		connectors := []uint32{d.connector}
		c.SetConnectorsPtr, c.CountConnectors = userPtr(&pin, connectors), 1
	}
	return ioctl(d.fd, ioctlSetCrtc, unsafe.Pointer(&c))
}

func (d *drmDisplay) flip(fb uint32, token uint64) error {
	f := drmPageFlip{CrtcID: d.crtc, FbID: fb, Flags: drmModePageFlipEvent, UserData: token}
	return ioctl(d.fd, ioctlPageFlip, unsafe.Pointer(&f))
}

func (d *drmDisplay) count() (uint64, error) {
	s := drmCrtcGetSequence{CrtcID: d.crtc}
	err := ioctl(d.fd, ioctlCrtcGetSequence, unsafe.Pointer(&s))
	return s.Sequence, err
}

func (d *drmDisplay) queueRefresh(count, token uint64) error {
	q := drmCrtcQueueSequence{
		CrtcID:   d.crtc,
		Flags:    drmCrtcSequenceNextOnMiss,
		Sequence: count,
		UserData: token,
	}
	return ioctl(d.fd, ioctlCrtcQueueSequence, unsafe.Pointer(&q))
}

func (d *drmDisplay) wait(evs []displayEvent, timeout time.Duration) ([]displayEvent, time.Duration, error) {
	fds := []unix.PollFd{
		{Fd: int32(d.fd), Events: unix.POLLIN},
		{Fd: int32(d.wakeFd), Events: unix.POLLIN},
	}
	if _, err := unix.Poll(fds, int(timeout.Milliseconds())); err != nil && err != unix.EINTR {
		return evs, 0, fmt.Errorf("poll: %w", err)
	}
	if fds[1].Revents != 0 {
		var n [8]byte
		_, _ = unix.Read(d.wakeFd, n[:]) // only to clear it
	}
	if fds[0].Revents == 0 {
		return evs, 0, nil
	}
	n, err := unix.Read(d.fd, d.buf[:])
	at := d.now()
	switch {
	case err == unix.EAGAIN || err == unix.EINTR:
		return evs, at, nil
	case err != nil:
		return evs, at, fmt.Errorf("reading display events: %w", err)
	}
	return appendDRMEvents(evs, d.buf[:n]), at, nil
}

func (d *drmDisplay) wake() {
	one := [8]byte{1}
	_, _ = unix.Write(d.wakeFd, one[:]) // it can only fail when already pending
}

// now is on the clock the kernel stamps display events with.
func (d *drmDisplay) now() time.Duration {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return time.Duration(ts.Nano())
}

func (d *drmDisplay) restore() error {
	if !d.changed {
		return nil
	}
	if d.saved.ModeValid == 0 || d.saved.FbID == 0 {
		return d.setCrtc(drmCrtc{}) // it was off
	}
	return d.setCrtc(d.saved)
}

func (d *drmDisplay) close() error {
	if d.wakeFd >= 0 {
		_ = unix.Close(d.wakeFd)
	}
	return unix.Close(d.fd)
}

// userPtr pins s and returns its address in the form ioctl structs carry it.
func userPtr[T any](pin *runtime.Pinner, s []T) uint64 {
	if len(s) == 0 {
		return 0
	}
	pin.Pin(&s[0])
	return uint64(uintptr(unsafe.Pointer(&s[0])))
}

func ioctl(fd int, req uint32, arg unsafe.Pointer) error {
	for {
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(req), uintptr(arg))
		switch errno {
		case 0:
			return nil
		case unix.EINTR, unix.EAGAIN: // as libdrm does
			continue
		}
		return errno
	}
}
