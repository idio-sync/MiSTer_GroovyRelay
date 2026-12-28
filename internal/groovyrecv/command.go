package groovyrecv

import (
	"encoding/binary"
	"fmt"
	"math"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
)

// MaxCommandLen is the longest Groovy command datagram (SWITCHRES). The core
// length-checks every command, so a longer datagram outside a payload — a
// stray payload chunk after a desync — is ignored rather than parsed.
const MaxCommandLen = 26

// InitPayload carries the five INIT bytes the receiver uses to set up the
// session. NO width/height/interlace here — those come from SWITCHRES.
type InitPayload struct {
	LZ4Frames byte
	SoundRate byte
	SoundChan byte
	RGBMode   byte
}

// SwitchresPayload carries the modeline the receiver uses to program video.
// Groovy SWITCHRES keeps full-frame VActive/VTotal on the wire even for
// interlaced modes; field payload size derives from Interlace separately.
type SwitchresPayload struct {
	PClock    float64
	HActive   uint16
	HTotal    uint16
	VActive   uint16
	VTotal    uint16
	Interlace uint8
}

// AudioHeader is just the 3-byte header; PCM arrives as separate datagrams
// and is collected by the payload-mode listener.
type AudioHeader struct {
	SoundSize uint16
}

// AudioPayload carries reassembled PCM bytes from AudioEvent after the
// payload-mode listener has collected all soundSize bytes across datagrams.
// Distinct from AudioHeader, which only carries the header's soundSize
// metadata before payload collection. The recorder uses AudioPayload.PCM
// for byte accounting.
type AudioPayload struct {
	PCM []byte
}

// BlitHeader carries the fields decoded from a BLIT_FIELD_VSYNC header
// datagram. The RGB (or compressed) payload arrives in subsequent datagrams.
type BlitHeader struct {
	Frame          uint32
	Field          uint8
	VSync          uint16
	Compressed     bool
	Delta          bool
	Duplicate      bool
	CompressedSize uint32
}

// Command is the parsed form of a single command datagram. Exactly one of
// Init/Switchres/Audio/Blit will be non-nil for command types that carry a
// payload; CLOSE carries neither.
//
// ReceivedAt is stamped by fakemister's listener immediately after the UDP read
// returns, before the command is enqueued onto the events channel. Callers
// that care about true wire-arrival time (e.g. Recorder's per-field timing
// assertion) should read it instead of calling time.Now() after dequeue —
// downstream processing stalls would otherwise corrupt the measurement.
// Zero when a Command is synthesized outside the listener path.
type Command struct {
	Type         byte
	Init         *InitPayload
	Switchres    *SwitchresPayload
	Audio        *AudioHeader  // set by ParseCommand from a 3-byte AUDIO header
	AudioPayload *AudioPayload // set downstream (AudioEvent) for reassembled PCM
	Blit         *BlitHeader
	Raw          []byte
	ReceivedAt   time.Time
}

// ParseCommand decodes a single datagram into a typed Command. It handles all
// seven Groovy command IDs (INIT, SWITCHRES, AUDIO-header, BLIT_FIELD_VSYNC,
// CLOSE, GET_STATUS, GET_VERSION). Unknown command bytes return an error.
// Payload datagrams that follow BLIT/AUDIO headers are NOT command datagrams
// and must not reach this function — the listener routes them through the
// reassembler instead.
func ParseCommand(pkt []byte) (Command, error) {
	if len(pkt) == 0 {
		return Command{}, fmt.Errorf("empty packet")
	}
	c := Command{Type: pkt[0], Raw: pkt}
	switch pkt[0] {
	case groovy.CmdGetVersion, groovy.CmdGetStatus:
		// 1-byte queries. Longer datagrams starting with these bytes are
		// payload fragments that reached the stateless Run loop.
		if len(pkt) != 1 {
			return c, fmt.Errorf("query command %d must be 1 byte, got %d", pkt[0], len(pkt))
		}
	case groovy.CmdInit:
		// INIT is 4 or 5 bytes (5th = rgbMode, optional — default RGB888).
		if len(pkt) < 4 {
			return c, fmt.Errorf("INIT packet too short: %d", len(pkt))
		}
		ip := &InitPayload{
			LZ4Frames: pkt[1],
			SoundRate: pkt[2],
			SoundChan: pkt[3],
			RGBMode:   groovy.RGBMode888,
		}
		if len(pkt) >= 5 {
			ip.RGBMode = pkt[4]
		}
		c.Init = ip
	case groovy.CmdSwitchres:
		if len(pkt) < 26 {
			return c, fmt.Errorf("SWITCHRES packet too short: %d", len(pkt))
		}
		c.Switchres = &SwitchresPayload{
			PClock:    math.Float64frombits(binary.LittleEndian.Uint64(pkt[1:9])),
			HActive:   binary.LittleEndian.Uint16(pkt[9:11]),
			HTotal:    binary.LittleEndian.Uint16(pkt[15:17]),
			VActive:   binary.LittleEndian.Uint16(pkt[17:19]),
			VTotal:    binary.LittleEndian.Uint16(pkt[23:25]),
			Interlace: pkt[25],
		}
	case groovy.CmdAudio:
		if len(pkt) != groovy.AudioHeaderSize {
			return c, fmt.Errorf("AUDIO header must be exactly %d bytes, got %d",
				groovy.AudioHeaderSize, len(pkt))
		}
		c.Audio = &AudioHeader{
			SoundSize: binary.LittleEndian.Uint16(pkt[1:3]),
		}
	case groovy.CmdBlitFieldVSync:
		if len(pkt) < groovy.BlitHeaderRaw {
			return c, fmt.Errorf("BLIT header too short")
		}
		bh := &BlitHeader{
			Frame: binary.LittleEndian.Uint32(pkt[1:5]),
			Field: pkt[5],
			VSync: binary.LittleEndian.Uint16(pkt[6:8]),
		}
		switch len(pkt) {
		case groovy.BlitHeaderRaw:
			// raw, full field — no tail
		case groovy.BlitHeaderRawDup:
			bh.Duplicate = pkt[8] == groovy.BlitFlagDup
		case groovy.BlitHeaderLZ4:
			bh.Compressed = true
			bh.CompressedSize = binary.LittleEndian.Uint32(pkt[8:12])
		case groovy.BlitHeaderLZ4Delta:
			bh.Compressed = true
			bh.Delta = pkt[12] == groovy.BlitFlagDelta
			bh.CompressedSize = binary.LittleEndian.Uint32(pkt[8:12])
		default:
			return c, fmt.Errorf("BLIT header length %d not in {8,9,12,13}", len(pkt))
		}
		c.Blit = bh
	case groovy.CmdClose:
		// nothing to parse
	default:
		return c, fmt.Errorf("unknown command type %d", pkt[0])
	}
	return c, nil
}

// ParseModeline decodes a SWITCHRES datagram into the modeline groovy's
// BuildSwitchres was given. SwitchresPayload carries only what the test harness
// looks at; a receiver that programs a display needs the sync positions too.
// The values are the sender's and are not checked for plausibility.
func ParseModeline(pkt []byte) (groovy.Modeline, error) {
	if len(pkt) != MaxCommandLen || pkt[0] != groovy.CmdSwitchres {
		return groovy.Modeline{}, fmt.Errorf("not a SWITCHRES packet (%d bytes)", len(pkt))
	}
	u16 := func(at int) uint16 { return binary.LittleEndian.Uint16(pkt[at:]) }
	return groovy.Modeline{
		PClock:    math.Float64frombits(binary.LittleEndian.Uint64(pkt[1:9])),
		HActive:   u16(9),
		HBegin:    u16(11),
		HEnd:      u16(13),
		HTotal:    u16(15),
		VActive:   u16(17),
		VBegin:    u16(19),
		VEnd:      u16(21),
		VTotal:    u16(23),
		Interlace: pkt[25],
	}, nil
}
