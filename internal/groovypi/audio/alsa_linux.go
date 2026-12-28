//go:build linux && (arm64 || amd64)

package audio

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// OpenALSA opens a sound card for S16LE stereo playback; see resolveDevice for
// the device names. It talks to the kernel directly, without libasound.
func OpenALSA(device string, rate, channels int) (Output, error) {
	cards, err := os.ReadFile("/proc/asound/cards")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("list sound cards: %w", err)
	}
	card, dev, err := resolveDevice(device, string(cards))
	if err != nil {
		return nil, err
	}
	path := pcmPath(card, dev)
	// O_NONBLOCK makes a device in use fail with EBUSY instead of waiting for
	// it, and makes writes return when the buffer is full.
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open audio device %q (%s): %w", device, path, err)
	}
	a := &alsaPCM{
		name:      fmt.Sprintf("%q (%s)", device, path),
		ioctl:     func(req uintptr, arg unsafe.Pointer) error { return pcmIoctl(fd, req, arg) },
		closeFile: func() error { return unix.Close(fd) },
		sleep:     time.Sleep,
	}
	if err := a.configure(rate, channels); err != nil {
		unix.Close(fd)
		return nil, err
	}
	slog.Info("audio device opened", "device", device, "path", path, "rate", rate,
		"period_frames", a.periodFrames, "buffer_frames", a.bufferFrames)
	return a, nil
}

func pcmIoctl(fd int, req uintptr, arg unsafe.Pointer) error {
	for {
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
		switch errno {
		case 0:
			return nil
		case unix.EINTR:
			continue
		case unix.EPIPE, unix.ESTRPIPE:
			// After a suspend too the stream is simply prepared again: a gap
			// is unavoidable, and not every driver can resume.
			return errXrun
		case unix.EAGAIN:
			return errFull
		case unix.EINVAL:
			return errUnsupported
		default:
			return errno
		}
	}
}
