package groovyrecv

import (
	"encoding/binary"
	"log/slog"
	"math"
	"net/netip"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
	"github.com/pierrec/lz4/v4"
)

// Session describes a sender's INIT.
type Session struct {
	Sender     netip.AddrPort
	Compressed bool
	SampleRate int // 0 = audio off
	Channels   int
	RGBMode    byte
}

// Field is one complete field.
type Field struct {
	Frame uint32
	Field uint8  // 0 or 1; 0 when progressive
	BGR   []byte // full decoded field at the sender's size; valid only during the call
}

// Handler is what the engine drives. Callbacks run on the receive goroutine
// and must return quickly: while one runs, datagrams queue in the kernel.
//
// Every SessionStart is matched by one SessionEnd, also when a new INIT
// replaces a running session.
type Handler interface {
	SessionStart(s Session)
	Mode(ml groovy.Modeline) // SWITCHRES
	Field(f Field)
	Audio(pcm []byte) // valid only during the call
	SessionEnd(reason string)
	Status() Status
}

// Reasons given to Handler.SessionEnd.
const (
	EndClosed   = "closed by sender"
	EndTimeout  = "sender silent"
	EndReplaced = "taken over by another sender"
	EndRestart  = "restarted by sender" // a new SessionStart follows at once
	EndShutdown = "receiver stopping"
)

const (
	// maxFieldBytes bounds what a SWITCHRES can make us allocate.
	maxFieldBytes = 1920 * 1080 * 4
	// maxAudioBytes is more PCM than any sender puts behind one header.
	maxAudioBytes = 48000 * 4 / 10
	// maxFrameStep is how far a header's frame number may be from the last one
	// for it to count as the next header when that is in doubt.
	maxFrameStep = 600
	// closeGrace is how long an ambiguous CLOSE waits for contradiction.
	closeGrace = 250 * time.Millisecond

	lossLogInterval = 5 * time.Second
)

type payloadKind uint8

const (
	payloadNone payloadKind = iota
	payloadVideo
	payloadAudio
)

// counters are logged when a session ends.
type counters struct {
	fields, dups, damaged, frameGaps, deltasDropped, audioDamaged, withheld uint64
}

// engine is the receiver without its socket: datagrams and time go in, replies
// and Handler calls come out. Not safe for concurrent use.
type engine struct {
	h       Handler
	send    func(pkt []byte, to netip.AddrPort)
	timeout time.Duration

	active   bool
	peer     netip.AddrPort
	lastRecv time.Time
	closeAt  time.Time // when an ambiguous CLOSE takes effect; zero = none

	session
	st counters

	dec   *FieldDecoder
	reasm Reassembler
	half  []byte // one field of a frame that arrived whole

	lastLossLog time.Time
	ackBuf      [groovy.ACKPacketSize]byte
}

// session is the per-INIT state, replaced as a whole by each INIT.
type session struct {
	cfg  Session
	mode videoMode

	kind   payloadKind // payload being collected
	total  int         // its size
	hdr    BlitHeader  // its header, when video
	unused bool        // follow the payload but do not decode it

	// stray is set while full-size datagrams arrive that belong to no known
	// payload: a header was lost, and the end of its payload is still to come.
	stray bool

	haveFrame bool
	lastFrame uint32
	clock     frameClock
	resync    resync
}

// videoMode is what SWITCHRES says about the payloads.
type videoMode struct {
	fieldBytes int // 0 = none, or not usable
	rowBytes   int
	interlaced bool // fields alternate
	// wholeFrames marks interlace mode 2: an interlaced raster fed with whole
	// frames (groovy.cpp setSwitchres, PoC_FB_progressive).
	wholeFrames bool
}

func newEngine(h Handler, timeout time.Duration, send func([]byte, netip.AddrPort)) *engine {
	return &engine{h: h, send: send, timeout: timeout, dec: NewFieldDecoder()}
}

// tick handles the passing of time. Call it a few times a second.
func (e *engine) tick(now time.Time) {
	if !e.active {
		return
	}
	switch {
	case now.Sub(e.lastRecv) >= e.timeout:
		e.end(EndTimeout)
	case !e.closeAt.IsZero() && !now.Before(e.closeAt):
		e.end(EndClosed)
	}
}

// datagram handles one received datagram.
func (e *engine) datagram(now time.Time, from netip.AddrPort, data []byte) {
	e.tick(now) // the silence may have ended the session just before this
	if len(data) == 0 {
		return
	}
	if !e.active || from != e.peer {
		e.fromOther(now, from, data)
		return
	}
	e.lastRecv = now
	e.closeAt = time.Time{}
	if e.kind != payloadNone && e.payload(now, data) {
		return
	}
	e.command(now, data)
}

// fromOther handles a datagram that is not from the active sender. Queries are
// always answered and an INIT always wins; there is no payload of theirs we
// could be in the middle of.
func (e *engine) fromOther(now time.Time, from netip.AddrPort, data []byte) {
	if !commandLength(data) {
		return
	}
	switch data[0] {
	case groovy.CmdGetVersion:
		e.sendVersion(from)
	case groovy.CmdGetStatus:
		e.sendStatus(from)
	case groovy.CmdInit:
		e.init(now, from, data)
	}
}

// payload handles a datagram while a payload is being collected. It returns
// false when the datagram turns out to be a command.
//
// Chunks carry no sequence numbers, but every sender cuts a payload into
// 1472-byte datagrams with the remainder last, so the length of each one is
// known in advance and any other length means that some were lost. (Upstream's
// process_packet checks only datagrams under 1472 bytes. That is not enough
// here: it would fill the gap at the end of a payload with a chunk of the next.)
//
// What remains is a datagram of the right length that is not the chunk it
// looks like. If the last chunk was lost and is as long as the header that
// follows, credible tells them apart by content. If a run of losses takes the
// end of a payload and the next header, and the chunks after it have exactly
// the missing lengths, nothing on the wire shows it; LZ4 then almost always
// fails to decode, an uncompressed field is shown with a wrong end.
func (e *engine) payload(now time.Time, data []byte) (consumed bool) {
	n := len(data)
	credible := n <= MaxCommandLen && e.credible(data)
	if n == min(groovy.MaxDatagram, e.reasm.Remaining()) && !credible {
		if e.reasm.Write(data) {
			e.finish(now)
			e.suspectClose(now, data)
		}
		return true
	}

	tail := e.total % groovy.MaxDatagram
	e.damaged(now)
	switch {
	case n > MaxCommandLen:
		// Either this payload's own end, or the middle of a later one.
		e.stray = n == groovy.MaxDatagram
		return true
	case n == tail && !credible:
		e.suspectClose(now, data)
		return true
	}
	return false
}

// finish delivers a complete payload.
func (e *engine) finish(now time.Time) {
	kind := e.kind
	e.kind = payloadNone
	if e.unused {
		return
	}
	data := e.reasm.Bytes()
	if kind == payloadAudio {
		e.h.Audio(data)
		return
	}
	if e.cfg.Compressed {
		var err error
		if data, err = e.dec.DecodeLZ4(e.hdr, data, e.mode.fieldBytes); err != nil {
			// The length was right, so chunks of another field got in.
			slog.Debug("groovyrecv: field does not decode", "err", err, "frame", e.hdr.Frame)
			e.lostField(now, e.hdr.Field)
			return
		}
	}
	if !e.hdr.Delta {
		e.resync.full(e.hdr.Field)
	}
	e.deliver(data)
}

func (e *engine) deliver(data []byte) {
	e.st.fields++
	if !e.mode.wholeFrames {
		e.h.Field(Field{Frame: e.hdr.Frame, Field: e.hdr.Field, BGR: data})
		return
	}
	// Hand a whole frame on as its two fields, so that the Handler sees only
	// one kind of interlaced picture.
	row := e.mode.rowBytes
	for field := 0; field < 2; field++ {
		e.half = e.half[:0]
		for at := field * row; at+row <= len(data); at += 2 * row {
			e.half = append(e.half, data[at:at+row]...)
		}
		e.h.Field(Field{Frame: e.hdr.Frame, Field: uint8(field), BGR: e.half})
	}
}

// damaged abandons the payload being collected.
func (e *engine) damaged(now time.Time) {
	kind := e.kind
	e.kind = payloadNone
	if kind == payloadAudio {
		e.st.audioDamaged++
		e.logLoss(now)
		return
	}
	if !e.unused {
		e.lostField(now, e.hdr.Field)
	}
}

func (e *engine) lostField(now time.Time, field uint8) {
	e.st.damaged++
	e.dec.Invalidate(field)
	e.resync.lost(field, now)
	e.logLoss(now)
}

func (e *engine) logLoss(now time.Time) {
	if !e.lastLossLog.IsZero() && now.Sub(e.lastLossLog) < lossLogInterval {
		return
	}
	e.lastLossLog = now
	slog.Warn("groovyrecv: datagrams lost", e.countersAttrs()...)
}

func (e *engine) countersAttrs() []any {
	return []any{
		"fields", e.st.fields,
		"duplicates", e.st.dups,
		"damaged_fields", e.st.damaged,
		"frame_gaps", e.st.frameGaps,
		"deltas_dropped", e.st.deltasDropped,
		"damaged_audio", e.st.audioDamaged,
		"acks_withheld", e.st.withheld,
	}
}

// command handles a datagram from the active sender outside a payload.
func (e *engine) command(now time.Time, data []byte) {
	if len(data) > MaxCommandLen {
		// A payload whose header we never saw. Anything but a full chunk is
		// its end.
		e.stray = len(data) == groovy.MaxDatagram
		return
	}
	if e.stray {
		// The end of that payload may be short enough to pass for a command,
		// and one byte of pixels must not close the session.
		e.stray = false
		if !e.credible(data) {
			e.suspectClose(now, data)
			return
		}
	}
	if !commandLength(data) {
		return
	}
	switch data[0] {
	case groovy.CmdGetVersion:
		e.sendVersion(e.peer)
	case groovy.CmdGetStatus:
		e.sendStatus(e.peer)
	case groovy.CmdInit:
		e.init(now, e.peer, data)
	case groovy.CmdClose:
		e.end(EndClosed)
	case groovy.CmdSwitchres:
		e.switchres(data)
	case groovy.CmdBlitFieldVSync:
		e.blit(now, data)
	case groovy.CmdAudio:
		if size := int(binary.LittleEndian.Uint16(data[1:3])); size > 0 {
			// The PCM follows even if the session has no use for it.
			e.expect(payloadAudio, size, e.cfg.SampleRate == 0)
		}
	}
}

// suspectClose deals with a single byte that was taken for the end of a
// payload but reads as CLOSE. If it was one, nothing more will come.
func (e *engine) suspectClose(now time.Time, data []byte) {
	if len(data) == 1 && data[0] == groovy.CmdClose {
		e.closeAt = now.Add(closeGrace)
	}
}

func (e *engine) expect(kind payloadKind, size int, unused bool) {
	e.kind, e.total, e.unused = kind, size, unused
	e.reasm.Reset(uint32(size))
}

// commandLength reports whether data has the exact length of its command, as
// the core checks for each.
func commandLength(data []byte) bool {
	n := len(data)
	switch data[0] {
	case groovy.CmdClose, groovy.CmdGetStatus, groovy.CmdGetVersion:
		return n == 1
	case groovy.CmdInit:
		// The core also takes 4 bytes and GroovyNLC 6. No sender we support
		// uses the former; the latter asks for features we do not have, and
		// the core's silence is how a sender finds out.
		return n == 5
	case groovy.CmdSwitchres:
		return n == MaxCommandLen
	case groovy.CmdAudio:
		return n == groovy.AudioHeaderSize
	case groovy.CmdBlitFieldVSync:
		return n == groovy.BlitHeaderRaw || n == groovy.BlitHeaderRawDup ||
			n == groovy.BlitHeaderLZ4 || n == groovy.BlitHeaderLZ4Delta
	}
	return false
}

// credible reports whether data is a command beyond reasonable doubt, for the
// places where it might as well be a few bytes of payload. Single bytes never
// are.
func (e *engine) credible(data []byte) bool {
	if len(data) < 2 || !commandLength(data) {
		return false
	}
	switch data[0] {
	case groovy.CmdInit:
		return data[1] <= groovy.LZ4ModeDefault && data[2] <= groovy.AudioRate48000 &&
			data[3] <= 2 && data[4] <= groovy.RGBMode565
	case groovy.CmdSwitchres:
		ml, err := ParseModeline(data)
		return err == nil && ml.PClock > 0 && !math.IsInf(ml.PClock, 0) && ml.Interlace <= 2 &&
			0 < ml.HActive && ml.HActive <= ml.HBegin && ml.HBegin <= ml.HEnd && ml.HEnd <= ml.HTotal &&
			0 < ml.VActive && ml.VActive <= ml.VBegin && ml.VBegin <= ml.VEnd && ml.VEnd <= ml.VTotal
	case groovy.CmdAudio:
		size := int(binary.LittleEndian.Uint16(data[1:3]))
		return e.cfg.SampleRate > 0 && size > 0 && size <= maxAudioBytes && size%4 == 0
	case groovy.CmdBlitFieldVSync:
		cmd, err := ParseCommand(data)
		if err != nil || cmd.Blit.Compressed != e.cfg.Compressed || cmd.Blit.Field > 1 {
			return false
		}
		if step := cmd.Blit.Frame - e.lastFrame; step == 0 || step > maxFrameStep {
			return false
		}
		return !cmd.Blit.Compressed || e.lz4SizeOK(cmd.Blit.CompressedSize)
	}
	return false
}

// lz4SizeOK reports whether a field of the current mode can compress to size.
func (e *engine) lz4SizeOK(size uint32) bool {
	return size > 0 && int64(size) <= int64(lz4.CompressBlockBound(e.mode.fieldBytes))
}

// init starts a session. The ACK goes out before the Handler hears of it,
// because the sender gives up after about 60 ms.
func (e *engine) init(now time.Time, from netip.AddrPort, data []byte) {
	wasActive, restart := e.active, from == e.peer
	attrs := e.countersAttrs()

	cfg := Session{
		Sender: netip.AddrPortFrom(from.Addr().Unmap(), from.Port()),
		// As in groovy.cpp setInit, any value but 1 means uncompressed.
		Compressed: data[1] == groovy.LZ4ModeDefault,
		RGBMode:    data[4],
	}
	if data[3] == 2 {
		switch data[2] {
		case groovy.AudioRate44100:
			cfg.SampleRate, cfg.Channels = groovy.AudioSampleRate44100, 2
		case groovy.AudioRate48000:
			cfg.SampleRate, cfg.Channels = groovy.AudioSampleRate48000, 2
		}
	}
	e.active, e.peer, e.lastRecv, e.closeAt = true, from, now, time.Time{}
	e.session = session{cfg: cfg}
	e.st = counters{}
	e.dec.Reset()

	// The sender takes its first word on audio from this ACK (the relay stores
	// bit 6 of it), but the player only starts when the Handler hears of the
	// session, below. So say what the session supports instead of what the
	// player is doing; every later ACK reports the player.
	st := e.h.Status()
	st.AudioReady = cfg.SampleRate > 0
	e.sendACK(from, groovy.ACK{Status: e.statusBits(st)})

	if wasActive {
		reason := EndReplaced
		if restart {
			reason = EndRestart
		}
		slog.Info("groovyrecv: session ended", append([]any{"reason", reason}, attrs...)...)
		e.h.SessionEnd(reason)
	}
	slog.Info("groovyrecv: session started",
		"sender", cfg.Sender.String(), "lz4", cfg.Compressed,
		"sample_rate", cfg.SampleRate, "rgb_mode", cfg.RGBMode)
	e.h.SessionStart(cfg)
}

func (e *engine) end(reason string) {
	if !e.active {
		return
	}
	slog.Info("groovyrecv: session ended", append([]any{"reason", reason}, e.countersAttrs()...)...)
	e.active, e.closeAt = false, time.Time{}
	e.session = session{}
	e.h.SessionEnd(reason)
}

func (e *engine) switchres(data []byte) {
	ml, err := ParseModeline(data)
	if err != nil {
		return
	}
	m := videoMode{
		interlaced:  ml.Interlace != 0 && ml.Interlace != 2,
		wholeFrames: ml.Interlace == 2,
	}
	bytesPerPixel := 3
	switch e.cfg.RGBMode {
	case groovy.RGBMode8888:
		bytesPerPixel = 4
	case groovy.RGBMode565:
		bytesPerPixel = 2
	}
	lines := int(ml.VActive)
	if m.interlaced {
		lines /= 2
	}
	m.rowBytes = int(ml.HActive) * bytesPerPixel
	if size := m.rowBytes * lines; size <= maxFieldBytes {
		m.fieldBytes = size
	}
	e.mode = m
	e.clock = newFrameClock(ml.Interlaced(), ml.VTotal)
	e.haveFrame = false
	e.dec.Reset()
	e.resync.waiting = [2]bool{}
	slog.Info("groovyrecv: mode", "pclock_mhz", ml.PClock,
		"active", [2]uint16{ml.HActive, ml.VActive}, "total", [2]uint16{ml.HTotal, ml.VTotal},
		"interlace", ml.Interlace)
	e.h.Mode(ml)
}

func (e *engine) blit(now time.Time, data []byte) {
	cmd, err := ParseCommand(data)
	if err != nil {
		return
	}
	hdr := *cmd.Blit
	if !e.mode.interlaced {
		hdr.Field = 0
	} else if hdr.Field != 0 {
		hdr.Field = 1
	}

	if e.haveFrame && hdr.Frame != e.lastFrame+1 {
		// At least one header went missing with its field, or the sender
		// skipped frames (the relay does while its source stalls). Either way
		// we may not have what the next delta builds on.
		e.st.frameGaps++
		if e.cfg.Compressed {
			e.dec.Reset()
			e.resync.gapSeen(now)
		}
	}
	e.haveFrame, e.lastFrame = true, hdr.Frame

	// The ACK goes out on the header, as on the core: waiting for the payload
	// would add a delay that varies with its size, and the sender steers by it.
	st := e.h.Status()
	fpgaFrame, fpgaVCount := e.clock.observe(hdr.Frame, hdr.VSync, st)
	if e.resync.withhold(now) {
		e.st.withheld++
	} else {
		e.sendACK(e.peer, groovy.ACK{
			FrameEcho: hdr.Frame, VCountEcho: hdr.VSync,
			FPGAFrame: fpgaFrame, FPGAVCount: fpgaVCount,
			Status: e.statusBits(st),
		})
	}

	switch {
	case e.mode.fieldBytes == 0:
		// No mode yet: the size is unknown, so the payload passes as strays.
	case !e.cfg.Compressed && len(data) == groovy.BlitHeaderRawDup && hdr.Duplicate:
		e.st.dups++
	case e.cfg.Compressed && len(data) == groovy.BlitHeaderRawDup && hdr.Duplicate:
		// Not valid with compression on, but nothing was missed either.
	case e.cfg.Compressed != hdr.Compressed,
		hdr.Compressed && !e.lz4SizeOK(hdr.CompressedSize):
		// A header the core cannot use. Its payload passes as strays.
		e.lostField(now, hdr.Field)
	default:
		size := e.mode.fieldBytes
		if hdr.Compressed {
			size = int(hdr.CompressedSize)
		}
		e.hdr = hdr
		unused := e.cfg.RGBMode != groovy.RGBMode888
		if hdr.Delta && !unused && !e.dec.HasHistory(hdr.Field) {
			e.st.deltasDropped++
			if !e.resync.waiting[hdr.Field] {
				e.resync.lost(hdr.Field, now)
			}
			unused = true
		}
		e.expect(payloadVideo, size, unused)
	}
}

// statusBits builds the ACK's status byte. Only the bits we can answer for are
// ever set: 0 vramReady, 5 vgaF1, 6 audio.
func (e *engine) statusBits(st Status) byte {
	var b byte
	if st.VideoReady {
		b |= 1 << 0
	}
	b |= (st.RasterField & 1) << 5
	if st.AudioReady && e.active && e.cfg.SampleRate > 0 {
		b |= 1 << 6
	}
	return b
}

func (e *engine) sendStatus(to netip.AddrPort) {
	st := e.h.Status()
	frame, vcount := e.clock.position(st)
	e.sendACK(to, groovy.ACK{FPGAFrame: frame, FPGAVCount: vcount, Status: e.statusBits(st)})
}

func (e *engine) sendACK(to netip.AddrPort, a groovy.ACK) {
	b := e.ackBuf[:]
	binary.LittleEndian.PutUint32(b[0:4], a.FrameEcho)
	binary.LittleEndian.PutUint16(b[4:6], a.VCountEcho)
	binary.LittleEndian.PutUint32(b[6:10], a.FPGAFrame)
	binary.LittleEndian.PutUint16(b[10:12], a.FPGAVCount)
	b[12] = a.Status
	e.send(b, to)
}

// sendVersion answers as the original core. From 2 up the relay would take us
// for GroovyNLC and offer NLC.
func (e *engine) sendVersion(to netip.AddrPort) { e.send([]byte{1}, to) }
