package groovyrecv

import (
	"encoding/binary"
	"fmt"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy/nlc"
	"github.com/pierrec/lz4/v4"
)

// codecRaw, codecLZ4 and codecNLC are INIT byte[1] bits[1:0], the codec
// field SetInit reads (the same shape groovy.NLCCompressionByte builds).
const (
	codecRaw byte = 0
	codecLZ4 byte = 1
	codecNLC byte = 2
)

// FieldEvent is one BLIT_FIELD_VSYNC header together with its payload, after
// the payload datagrams have been reassembled into a contiguous byte buffer.
// Payload is compressed iff Header.Compressed — callers must decompress before
// pixel interpretation (see FieldDecoder).
type FieldEvent struct {
	Header  BlitHeader
	Payload []byte
}

// FieldDecoder reconstructs the raw BGR bytes of a BLIT field, applying
// LZ4 or NLC decompression and the optional delta-against-previous-same-
// polarity-field reversal used by Groovy_MiSTer delta-LZ4.
//
// The decoder keeps one previous-field buffer per field polarity (top vs.
// bottom). Delta-LZ4 payloads contain modulo-256 byte subtraction
// (current - previous), and the FPGA reconstructs pixels by adding the
// previous framebuffer bytes back to the decompressed delta.
//
// Not goroutine-safe: a FieldDecoder is owned by a single consumer of the
// FieldEvent channel and mutated in place.
type FieldDecoder struct {
	prev      [2][]byte
	prevValid [2]bool

	// codec, nlcNear and nlcPack are learned from SetInit. The zero value
	// (SetInit never called) is codecRaw, which never matches codecNLC, so
	// Decode falls back to today's behaviour: raw or LZ4 selected by
	// FieldEvent.Header.Compressed alone.
	codec   byte
	nlcNear int
	nlcPack nlc.Pack

	// width and fieldHeight, from SetDims, are the one-field dimensions
	// NLC decoding needs; NLC params aren't on the wire (design §1.4).
	width, fieldHeight int

	// scratch holds a decompressed delta inside DecodeLZ4.
	scratch []byte
}

// NewFieldDecoder returns a fresh decoder with no previous-field history.
func NewFieldDecoder() *FieldDecoder {
	return &FieldDecoder{}
}

// SetInit records the session's codec, and for NLC its NEAR and pack, from
// a Groovy INIT's byte[1] — the same bitfield groovy.NLCCompressionByte
// builds: bits[1:0] the codec (0 raw, 1 LZ4, 2 NLC); NLC only: bits[3:2]
// NEAR, bit[7] pack (1 = Rice, 0 = Tiled). Call once per session, from the
// INIT command. Without a call, Decode behaves exactly as before SetInit
// existed.
func (d *FieldDecoder) SetInit(initByte byte) {
	d.codec = initByte & 3
	d.nlcNear = int((initByte >> 2) & 3)
	d.nlcPack = nlc.PackTiled
	if initByte&(1<<7) != 0 {
		d.nlcPack = nlc.PackRice
	}
}

// SetDims records the one-field width and height, used only when the
// session codec is NLC. Call after SWITCHRES (the same one-field
// dimensions cmd/fake-mister's fieldDims already computes), before the
// first field of a session that may use NLC.
func (d *FieldDecoder) SetDims(width, fieldHeight int) {
	d.width = width
	d.fieldHeight = fieldHeight
}

// Decode returns the raw BGR bytes for one FieldEvent. fieldBytes is the
// expected uncompressed payload size (width * fieldHeight * bytesPerPixel)
// — same value the listener uses for RAW BLITs. Compressed and delta
// payloads are detected via fe.Header; a compressed payload decodes as NLC
// when SetInit recorded codec 2, LZ4 otherwise. After a successful decode
// the reconstructed bytes are stored as the new previous field for the
// matching polarity.
//
// The returned slice aliases an internal buffer; callers that need to
// retain the bytes across the next Decode call must copy.
func (d *FieldDecoder) Decode(fe FieldEvent, fieldBytes int) ([]byte, error) {
	if fieldBytes <= 0 {
		return nil, fmt.Errorf("invalid fieldBytes: %d", fieldBytes)
	}
	var raw []byte
	if fe.Header.Compressed {
		if d.codec == codecNLC {
			out := make([]byte, fieldBytes)
			params := nlc.Params{Width: d.width, Height: d.fieldHeight, Near: d.nlcNear, Pack: d.nlcPack}
			if err := nlc.Decode(out, fe.Payload, params); err != nil {
				return nil, fmt.Errorf("nlc decode: %w", err)
			}
			raw = out
		} else {
			out, err := groovy.LZ4Decompress(fe.Payload, fieldBytes)
			if err != nil {
				return nil, fmt.Errorf("lz4 decompress: %w", err)
			}
			raw = out
		}
	} else {
		if len(fe.Payload) != fieldBytes {
			return nil, fmt.Errorf("raw payload size mismatch: got %d, want %d", len(fe.Payload), fieldBytes)
		}
		raw = fe.Payload
	}

	idx := int(fe.Header.Field & 1)
	if fe.Header.Delta {
		if !d.prevValid[idx] {
			return nil, fmt.Errorf("delta payload but no previous field for polarity %d", idx)
		}
		if len(d.prev[idx]) != len(raw) {
			return nil, fmt.Errorf("prev field size %d != delta size %d", len(d.prev[idx]), len(raw))
		}
		for i := range raw {
			raw[i] += d.prev[idx][i]
		}
	}

	if len(d.prev[idx]) != len(raw) {
		d.prev[idx] = make([]byte, len(raw))
	}
	copy(d.prev[idx], raw)
	d.prevValid[idx] = true
	return raw, nil
}

// HasHistory reports whether a delta field of this polarity can be decoded.
func (d *FieldDecoder) HasHistory(field uint8) bool { return d.prevValid[field&1] }

// Invalidate forgets the previous field of one polarity, so that deltas for it
// are refused until a full field arrives. Call it when a field was lost: the
// sender's history has moved on and the next delta would not apply to ours.
func (d *FieldDecoder) Invalidate(field uint8) { d.prevValid[field&1] = false }

// Reset forgets both polarities.
func (d *FieldDecoder) Reset() { d.prevValid = [2]bool{} }

// DecodeLZ4 is Decode for the receiver's hot path: LZ4 only, and it writes the
// field straight into the polarity's history buffer instead of allocating and
// copying 518 KB, 60 times a second. The returned slice is that buffer, valid
// until the next field of the same polarity; callers must not modify it.
//
// Unlike Decode, a failure invalidates the polarity: the sender considers the
// field delivered, so later deltas build on pixels we do not have.
func (d *FieldDecoder) DecodeLZ4(hdr BlitHeader, payload []byte, fieldBytes int) ([]byte, error) {
	if fieldBytes <= 0 {
		return nil, fmt.Errorf("invalid fieldBytes: %d", fieldBytes)
	}
	idx := hdr.Field & 1
	valid := d.prevValid[idx] && len(d.prev[idx]) == fieldBytes
	d.prevValid[idx] = false
	if hdr.Delta && !valid {
		return nil, fmt.Errorf("delta payload but no previous field for polarity %d", idx)
	}
	if len(d.prev[idx]) != fieldBytes {
		d.prev[idx] = make([]byte, fieldBytes)
	}
	dst := d.prev[idx]
	if hdr.Delta {
		if len(d.scratch) != fieldBytes {
			d.scratch = make([]byte, fieldBytes)
		}
		dst = d.scratch
	}
	n, err := lz4.UncompressBlock(payload, dst)
	if err != nil {
		return nil, fmt.Errorf("lz4 decompress: %w", err)
	}
	if n != fieldBytes {
		return nil, fmt.Errorf("lz4 decompress: got %d bytes, want %d", n, fieldBytes)
	}
	if hdr.Delta {
		addBytes(d.prev[idx], d.scratch)
	}
	d.prevValid[idx] = true
	return d.prev[idx], nil
}

// addBytes adds src to dst byte by byte modulo 256, eight bytes per step: with
// every high bit cleared a byte cannot carry into its neighbour, and the XOR
// term puts the true high bits back. Inverse of dataplane's
// writeFieldSubDeltaInto.
func addBytes(dst, src []byte) {
	const hi = 0x8080808080808080
	src = src[:len(dst)]
	i := 0
	for ; i+8 <= len(dst); i += 8 {
		a := binary.LittleEndian.Uint64(dst[i:])
		b := binary.LittleEndian.Uint64(src[i:])
		binary.LittleEndian.PutUint64(dst[i:], ((a&^hi)+(b&^hi))^((a^b)&hi))
	}
	for ; i < len(dst); i++ {
		dst[i] += src[i]
	}
}
