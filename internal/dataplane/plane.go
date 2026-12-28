package dataplane

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/dataplane/audiodsp"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/ffmpeg"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy/nlc"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovynet"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/osd"
	"github.com/pierrec/lz4/v4"
)

// processHandle is the narrow set of methods Plane.Run consumes from the
// FFmpeg child process. *ffmpeg.Process satisfies it, and tests can inject
// stubs (in-memory pipe readers, deterministic exit signals) without
// requiring ffmpeg-on-PATH or Unix-only ExtraFiles wiring. This is the
// seam used by TestPlane_AllocationBudget to drive Plane.Run end-to-end
// without spawning a real child.
type processHandle interface {
	VideoPipe() io.Reader
	AudioPipe() io.Reader
	Done() <-chan struct{}
	Stop()
}

type fieldSender interface {
	WaitForCongestion()
	Send([]byte) error
	SendPayload([]byte) error
	MarkBlitSent(int)
}

type fieldSendStats struct {
	total           time.Duration
	encode          time.Duration // LZ4 or NLC compression of the field
	congestion      time.Duration
	send            time.Duration
	rawBytes        int
	payloadBytes    int
	compressedBytes int
	payloadChunks   int
	wireBytes       int
	deltaSelected   bool
	skipped         bool // NLC encode failed; no header/payload was sent for this tick
}

type dataplaneStatsWindow struct {
	ticks      uint64
	fieldsSent uint64
	duplicates uint64

	fieldTotal         time.Duration
	maxField           time.Duration
	maxEncode          time.Duration
	maxCongestion      time.Duration
	maxSend            time.Duration
	sendBudgetOverruns uint64

	maxRawBytes        int
	maxPayloadBytes    int
	maxCompressedBytes int
	maxPayloadChunks   int

	videoQueueHigh           int
	videoPrebufferHigh       int
	videoBacklogAfterPull    uint64
	videoBacklogAfterPullMax int

	audioQueueHigh     int
	audioPrebufferHigh int
	audioRingHigh      int

	wireBytesStart     uint64
	deltaSelectedStart uint64
	tornStart          uint64
	enobufStart        uint64
}

type dataplaneStatsSnapshot struct {
	window time.Duration

	videoQueueLen     int
	videoQueueCap     int
	videoPrebufferLen int

	audioQueueLen     int
	audioQueueCap     int
	audioPrebufferLen int
	audioRingLen      int
	audioRingCap      int

	framesTotal    uint64
	underrunsTotal uint64
	blitsTotal     uint64

	maxFramesAhead     uint32
	currentFramesAhead uint32

	enobufTotal    uint64
	tornTotal      uint64
	audioRingDrops uint64
	wireBytesTotal uint64
	position       time.Duration
	audioReady     bool

	audioResyncDrops uint64 // stale chunks dropped to re-pair audio with video
	audioDebt        int    // video frames currently shown without their audio

	deltaEnabled       bool
	deltaSelectedTotal uint64
	deltaResyncsTotal  uint64
	fullLZ4Attempts    uint64
	deltaLZ4Attempts   uint64

	// Field-parity telemetry (interlaced modelines only; see
	// fieldParityTracker).
	parityTracked      bool
	parityLocked       bool
	parityRelation     uint8
	paritySlipsTotal   uint64
	parityFlutterTotal uint64
}

func (w *dataplaneStatsWindow) observeField(stats fieldSendStats, budgetThreshold time.Duration) {
	w.fieldTotal += stats.total
	if stats.total > w.maxField {
		w.maxField = stats.total
	}
	if stats.encode > w.maxEncode {
		w.maxEncode = stats.encode
	}
	if stats.congestion > w.maxCongestion {
		w.maxCongestion = stats.congestion
	}
	if stats.send > w.maxSend {
		w.maxSend = stats.send
	}
	if budgetThreshold > 0 && stats.total > budgetThreshold {
		w.sendBudgetOverruns++
	}
	if stats.rawBytes > w.maxRawBytes {
		w.maxRawBytes = stats.rawBytes
	}
	if stats.payloadBytes > w.maxPayloadBytes {
		w.maxPayloadBytes = stats.payloadBytes
	}
	if stats.compressedBytes > w.maxCompressedBytes {
		w.maxCompressedBytes = stats.compressedBytes
	}
	if stats.payloadChunks > w.maxPayloadChunks {
		w.maxPayloadChunks = stats.payloadChunks
	}
}

func (w *dataplaneStatsWindow) observeQueues(videoQueueLen, videoPrebufferLen, audioQueueLen, audioPrebufferLen, audioRingLen int) {
	if videoQueueLen > w.videoQueueHigh {
		w.videoQueueHigh = videoQueueLen
	}
	if videoPrebufferLen > w.videoPrebufferHigh {
		w.videoPrebufferHigh = videoPrebufferLen
	}
	if audioQueueLen > w.audioQueueHigh {
		w.audioQueueHigh = audioQueueLen
	}
	if audioPrebufferLen > w.audioPrebufferHigh {
		w.audioPrebufferHigh = audioPrebufferLen
	}
	if audioRingLen > w.audioRingHigh {
		w.audioRingHigh = audioRingLen
	}
}

func (w *dataplaneStatsWindow) observeVideoBacklogAfterPull(backlog int) {
	if backlog <= 0 {
		return
	}
	w.videoBacklogAfterPull++
	if backlog > w.videoBacklogAfterPullMax {
		w.videoBacklogAfterPullMax = backlog
	}
}

func (w *dataplaneStatsWindow) reset(wireBytesTotal, deltaSelectedTotal, tornTotal, enobufTotal uint64) {
	*w = dataplaneStatsWindow{
		wireBytesStart:     wireBytesTotal,
		deltaSelectedStart: deltaSelectedTotal,
		tornStart:          tornTotal,
		enobufStart:        enobufTotal,
	}
}

// dataplaneStatsEventful reports whether the just-closed 5 s window recorded
// link or deadline trouble. Eventful windows log at Info so a default-level
// log captures degradation as it happens; healthy windows stay at Debug.
func dataplaneStatsEventful(w dataplaneStatsWindow, snap dataplaneStatsSnapshot) bool {
	return w.duplicates > 0 ||
		w.sendBudgetOverruns > 0 ||
		snap.tornTotal > w.tornStart ||
		snap.enobufTotal > w.enobufStart
}

// ackDistressTransitions returns the receiver-distress edges between two ACK
// status bytes: vramSynced dropping (bit 2, 1→0) and vgaFrameskip asserting
// (bit 3, 0→1). All other bits oscillate by design every field or raster
// (vramReady/EndFrame/Queue, vgaVblank, vgaF1, audio) and are ignored — the
// caller logs these edges, and logging routine oscillation would be spam.
func ackDistressTransitions(prev, cur byte) []string {
	const (
		vramSynced   = byte(1 << 2)
		vgaFrameskip = byte(1 << 3)
	)
	var events []string
	if prev&vramSynced != 0 && cur&vramSynced == 0 {
		events = append(events, "vram_sync_lost")
	}
	if prev&vgaFrameskip == 0 && cur&vgaFrameskip != 0 {
		events = append(events, "vga_frameskip")
	}
	return events
}

func dataplaneStatsAttrs(window dataplaneStatsWindow, snap dataplaneStatsSnapshot) []any {
	var avgFieldMs int64
	if window.fieldsSent > 0 {
		avgFieldMs = (window.fieldTotal / time.Duration(window.fieldsSent)).Milliseconds()
	}
	var duplicatePct float64
	if window.ticks > 0 {
		duplicatePct = 100 * float64(window.duplicates) / float64(window.ticks)
	}
	wireBytesWindow := snap.wireBytesTotal
	if snap.wireBytesTotal >= window.wireBytesStart {
		wireBytesWindow = snap.wireBytesTotal - window.wireBytesStart
	}

	attrs := []any{
		"window_s", int64(snap.window / time.Second),
		"ticks", window.ticks,
		"fields_sent", window.fieldsSent,
		"duplicates", window.duplicates,
		"duplicate_pct", duplicatePct,
		"avg_field_ms", avgFieldMs,
		"max_field_ms", window.maxField.Milliseconds(),
		"max_encode_ms", window.maxEncode.Milliseconds(),
		"max_congestion_ms", window.maxCongestion.Milliseconds(),
		"max_send_ms", window.maxSend.Milliseconds(),
		"send_budget_overruns", window.sendBudgetOverruns,
		"max_raw_bytes", window.maxRawBytes,
		"max_payload_bytes", window.maxPayloadBytes,
		"max_compressed_bytes", window.maxCompressedBytes,
		"max_payload_chunks", window.maxPayloadChunks,
		"max_frames_ahead", snap.maxFramesAhead,
		"current_frames_ahead", snap.currentFramesAhead,
		"video_queue_len", snap.videoQueueLen,
		"video_queue_cap", snap.videoQueueCap,
		"video_queue_high", window.videoQueueHigh,
		"video_prebuffer_len", snap.videoPrebufferLen,
		"video_prebuffer_high", window.videoPrebufferHigh,
		"video_backlog_after_pull_ticks", window.videoBacklogAfterPull,
		"video_backlog_after_pull_max", window.videoBacklogAfterPullMax,
		"audio_queue_len", snap.audioQueueLen,
		"audio_queue_cap", snap.audioQueueCap,
		"audio_queue_high", window.audioQueueHigh,
		"audio_prebuffer_len", snap.audioPrebufferLen,
		"audio_prebuffer_high", window.audioPrebufferHigh,
		"audio_ring_len", snap.audioRingLen,
		"audio_ring_cap", snap.audioRingCap,
		"audio_ring_high", window.audioRingHigh,
		"frames_total", snap.framesTotal,
		"underruns_total", snap.underrunsTotal,
		"blits_total", snap.blitsTotal,
		"wire_bytes_window", wireBytesWindow,
		"wire_bytes_total", snap.wireBytesTotal,
		"enobuf_total", snap.enobufTotal,
		"torn_payload_sends_total", snap.tornTotal,
		"audio_ring_drops_total", snap.audioRingDrops,
		"audio_resync_drops_total", snap.audioResyncDrops,
		"audio_debt", snap.audioDebt,
		"position_s", snap.position.Seconds(),
		"audio_ready", snap.audioReady,
	}
	if snap.deltaEnabled {
		deltaSelected := snap.deltaSelectedTotal
		if snap.deltaSelectedTotal >= window.deltaSelectedStart {
			deltaSelected = snap.deltaSelectedTotal - window.deltaSelectedStart
		}
		attrs = append(attrs,
			"delta_selected", deltaSelected,
			"delta_selected_total", snap.deltaSelectedTotal,
			"delta_resyncs_total", snap.deltaResyncsTotal,
			"full_lz4_attempts_total", snap.fullLZ4Attempts,
			"delta_lz4_attempts_total", snap.deltaLZ4Attempts)
	}
	if snap.parityTracked {
		attrs = append(attrs,
			"field_parity_locked", snap.parityLocked,
			"field_parity_relation", snap.parityRelation,
			"field_parity_slips_total", snap.paritySlipsTotal,
			"field_parity_flutter_total", snap.parityFlutterTotal)
	}
	return attrs
}

// spawnProcess is the indirection Run uses to obtain its processHandle.
// Default points at the production ffmpeg.Spawn; tests swap it for a stub
// constructor. It is not part of the package's public API.
var spawnProcess = func(ctx context.Context, spec ffmpeg.PipelineSpec) (processHandle, error) {
	return ffmpeg.Spawn(ctx, spec)
}

// PlaneConfig is the full knob set Plane.Run needs to stream one session.
// Built by the control plane (core.Manager in Phase 7+) from a SessionRequest
// plus a resolved PipelineSpec / Modeline / LZ4 toggle.
type PlaneConfig struct {
	Sender              *groovynet.Sender
	SpawnSpec           ffmpeg.PipelineSpec
	Modeline            groovy.Modeline // SWITCHRES modeline
	FieldWidth          int             // hActive
	FieldHeight         int             // per-field vActive (e.g. 240 for 480i)
	BytesPerPixel       int
	RGBMode             byte  // groovy.RGBMode888 etc.
	Codec               Codec // configured codec; "" = raw. Resolved per session by ResolveCodec.
	DeltaLZ4Enabled     bool
	AudioRate           int // Go-side integer (48000)
	AudioChans          int // 2 for stereo
	SuppressAudioOutput bool
	OutputVolume        int             // global output gain, 0..100
	AudioDSP            audiodsp.Params // tone/EQ chain; zero value = transparent
	SeekOffsetMs        int             // reported as session start position
	Generation          uint64          // session generation; stamps audio snapshots

	// NLCNear (0..3) and NLCPack are the GroovyNLC encoder parameters. They
	// are used only when the codec resolves to NLC (design 2026-09-28 §4.3).
	NLCNear int
	NLCPack nlc.Pack

	// OSD, when non-nil, is drawn into every outgoing field just before
	// compression. It is owned by the control plane and shared across
	// sessions; the plane only ever calls Draw. Only bgr24 (3 bytes per
	// pixel) payloads are stamped.
	OSD *osd.Display
	// OSDPicture is the calibrated picture area in field coordinates
	// (rows of one transmitted field). The OSD keeps to its title-safe
	// inset. Zero = the whole field.
	OSDPicture osd.Rect

	// Frames, when non-nil, replaces the ffmpeg child: Run pulls raw raster
	// frames from it instead of spawning SpawnSpec (which still supplies the
	// output size). There is no audio; set AudioRate/AudioChans to 0.
	Frames FrameSource

	// OnInit is fired exactly once after the INIT handshake completes.
	// nil err = success (FPGA accepted INIT, ready for frames); non-nil
	// err = INIT timeout or socket error. OnInit also fires, exactly
	// once, with the GET_VERSION core-probe socket error, before INIT
	// is attempted; either way Run returns a wrapped form of this same
	// error. Manager wires this into eventlog emission per spec §S7.
	// Optional; may be nil for tests that don't care about init events.
	OnInit func(err error)

	// KeepaliveIdle overrides how long the plane may send nothing before
	// the keepalive sends GET_STATUS. 0 = defaultKeepaliveIdle (2 s).
	// Tests shorten it.
	KeepaliveIdle time.Duration
}

// videoChCap is the video jitter buffer. ffmpeg runs faster than realtime,
// so after startup the queue sits full and its depth is how long frame
// production can stall (host CPU spike, source hiccup) before the pump has
// to emit duplicate fields: 24 fields ~= 400 ms at NTSC. It costs one frame
// buffer per slot (~1 MB at 720x480 BGR24) but no startup delay — the
// prebuffer waits for defaultPrebufferFields only — and live inputs, which
// ffmpeg cannot outrun, never fill it.
//
// audioChCap must stay well above videoChCap: audio reaches the pipe ahead
// of video, and if its queue filled first ffmpeg would block on the audio
// write before the video queue could fill.
//
// framePoolSlots is the depth of the free queue. Sized to videoChCap + 2
// to cover (1 reader in-progress + videoChCap in-channel + 1 tick
// in-progress) given the invariant that ReadFramesFromPipePooled holds
// at most one *FrameBuf outside the pool at any time.
const (
	videoChCap               = 24
	audioChCap               = 2 * videoChCap
	framePoolSlots           = videoChCap + 2
	lz4FallbackDebugInterval = time.Second
	fieldDiagEnv             = "GROOVY_FIELD_DIAG"
	deltaLZ4Env              = "GROOVY_DELTA_LZ4"
	deltaLZ4WinNumerator     = 95
	deltaLZ4WinDenominator   = 100
	// Force a full-LZ4 same-polarity field after this many delta-capable
	// same-polarity fields. At NTSC cadence this refreshes each field
	// polarity about once per second, bounding silent delta-loss corruption
	// without adding a user-facing tuning knob.
	deltaLZ4ForcedFullInterval = 30
	// Delta-attempt backoff (see compressField): after this many straight
	// delta losses on a polarity, skip delta for deltaBackoffFields
	// same-polarity fields (~0.5 s), then re-probe once.
	deltaBackoffAfterLosses = 3
	deltaBackoffFields      = 15
)

// Startup prebuffer defaults. The field tick loop runs at 59.94 Hz;
// without prebuffer, the first ~30-180 ticks consume a starved videoCh
// (because ffmpeg is still initializing its decoder + filter chain) and
// emit duplicate-field BLITs. Operators see that as "choppy startup."
//
// defaultPrebufferFields holds 6 frames (~100 ms) before the tick starts
// — large enough to absorb ffmpeg's burst-output startup pattern, small
// enough that first-picture latency stays well under Plex's own session-
// start UI delay. defaultPrebufferTimeoutMs is the hard ceiling that
// guarantees a slow ffmpeg cannot deadlock the prebuffer indefinitely;
// on timeout we fall through to the existing underrun→duplicate path.
const (
	defaultPrebufferFields    = 6
	defaultPrebufferTimeoutMs = 5000
	defaultAudioDelay         = 67 * time.Millisecond
	coreProbeTimeout          = 200 * time.Millisecond
	maxAudioDelayFields       = 16
	// sourceExitGrace is how long the prebuffer waits, once ffmpeg has
	// exited, for the frame reader to hand over what is left in the pipe.
	sourceExitGrace = 250 * time.Millisecond
	// sourceExitMaxUnderruns ends a session whose ffmpeg has exited but
	// whose video pipe never reached EOF (~0.5 s of empty queue).
	sourceExitMaxUnderruns = 30
)

// ErrNoVideo marks a session whose source ended before giving a single
// playable run of video: unreachable, unsupported or empty input.
var ErrNoVideo = errors.New("source produced no video")

// Plane streams one FFmpeg session to the MiSTer. One BLIT_FIELD_VSYNC per
// 59.94 Hz tick, audio gated on the latest ACK's audio-ready bit, and a
// playback-position atomic exposed via Position() for the timeline.
//
// Lifecycle (see Run):
//  1. ffmpeg.Spawn — child process writing raw RGB + s16le PCM into fd 3/4.
//  2. INIT → 60 ms ACK handshake. MUST complete before the Drainer starts,
//     otherwise the Drainer races the handshake reader on the same socket.
//  3. SWITCHRES (fire-and-forget) — sets up the modeline on the FPGA.
//  4. Start the ACK drainer goroutine.
//  5. Start video/audio readers + field timer.
//  6. Pump loop: one BLIT per tick, AUDIO when ACK bit 6 is set.
//  7. CLOSE on ctx cancel or ffmpeg exit.
type Plane struct {
	cfg        PlaneConfig
	audioMeter *AudioMeter
	// fieldSender is the per-field write surface: WaitForCongestion / Send /
	// SendPayload / MarkBlitSent. It is initialized from cfg.Sender at
	// NewPlane time and is intentionally narrower than cfg.Sender (which
	// also exposes INIT, SWITCHRES, CLOSE, ACK draining). The narrow
	// interface exists so tests can substitute a scriptedFieldSender
	// without re-implementing the full groovynet.Sender surface; production
	// code outside sendField/holdField/sendAudio uses cfg.Sender
	// directly for handshake and lifecycle packets.
	fieldSender    fieldSender
	proc           processHandle
	positionFields atomic.Int64  // source frames shown since session start; Position() derives ms
	blitsTotal     atomic.Uint64 // field ticks since session start, duplicates included
	framesTotal    atomic.Uint64 // ffmpeg frames consumed since session start
	underruns      atomic.Uint64 // dataplane underruns since session start
	wireBytes      atomic.Uint64 // post-LZ4 bytes sent since session start
	// tornPayloadSends counts payload streams (BLIT field or AUDIO PCM)
	// aborted mid-send. The protocol has no per-chunk framing: the receiver
	// keeps counting bytes toward the announced size, so an abort leaves it
	// consuming subsequent datagrams (including the next header) as payload.
	// See audit F3, docs/plans/2026-07-02-dataplane-pipeline-audit.md.
	tornPayloadSends atomic.Uint64
	// framesAhead is the live gap between the local BLIT frame counter and
	// the receiver's last echoed frame — the "receiver lag" health signal.
	// Updated once per tick and on each echo-advancing ACK.
	framesAhead atomic.Uint32
	// audioRingDrops mirrors the audio delay ring's oldest-chunk drop count
	// (the ring itself is Run-local; this atomic makes it readable from the
	// status/UI goroutines).
	audioRingDrops atomic.Uint64
	lastACKUnix    atomic.Int64  // unix nanos of last received ACK; 0 = never
	audioReady     atomic.Bool
	outputVolume   atomic.Int32
	audioDSP       atomic.Pointer[audiodsp.Coeffs]
	audioDSPProc   *audiodsp.Processor // owned by the send goroutine
	fpgaFrame      atomic.Uint32
	done           chan struct{}

	// fieldOrderFlip is the live TFF↔BFF hot-swap. When true, each
	// field's polarity byte is inverted before BLIT_FIELD_VSYNC send.
	// Effect: a 1-raster-line phase shift on the CRT, which is exactly
	// what the operator flips via the UI to fix shimmer without
	// restarting the ffmpeg pipeline.
	fieldOrderFlip atomic.Bool

	// Pre-allocated session-lifetime buffers (perf pack). Owned by the
	// tick loop's goroutine; do not access concurrently. The framePool's
	// buffer count and frameBytes size are determined at NewPlane time
	// from PlaneConfig and held constant for the session lifetime —
	// mid-session resolution changes are not supported.
	framePool    *FramePool
	fieldScratch []byte // len == cfg.FieldWidth * cfg.FieldHeight * cfg.BytesPerPixel
	lz4Scratch   []byte // len == lz4.CompressBlockBound(largest BLIT payload)
	// lz4Compressor is reused across every BLIT to amortize lz4.Compressor's
	// ~136 KB inline hash table; a fresh one per call would escape to the
	// heap. Owned by the tick goroutine; same single-writer discipline as
	// the scratch slices above. CompressBlock resets the in-use bitmap on
	// entry, so reuse produces identical output to a fresh Compressor.
	lz4Compressor lz4.Compressor
	// headerScratch is shared by sendField and holdField. Safe because
	// they are called from the same goroutine in mutually-exclusive branches
	// of the tick `select` — never concurrently. Any future change that
	// invokes either from a different goroutine must add a separate scratch
	// buffer or a copy.
	headerScratch []byte // len == groovy.BlitHeaderLZ4Delta

	// codec is the session's effective codec. It is provisional from
	// NewPlane (resolved against CoreUnknown) and final once Run has
	// probed the core. Tick-goroutine owned; effCodec and core publish
	// it for cross-goroutine readers.
	codec    Codec
	effCodec atomic.Value  // Codec
	core     atomic.Uint32 // groovy.Core

	// NLC encoder state (design 2026-09-28 §5.2). nlcEnc and nlcScratch are
	// allocated by applySessionCodec only when the session resolves to NLC,
	// once per Plane, and are owned by the tick goroutine. nlcEncodeErrors
	// counts fields skipped because the encoder failed; lastNLCErrorLog
	// rate-limits the matching warning.
	nlcEnc          *nlc.Encoder
	nlcScratch      []byte // len == nlc.MaxEncodedSize
	nlcEncodeErrors atomic.Uint64
	lastNLCErrorLog time.Time

	// Optional delta/diagnostic state. Owned by the tick goroutine. Allocated
	// only when delta-LZ4 or GROOVY_FIELD_DIAG is enabled so the default
	// hot path keeps the existing buffer profile.
	deltaLZ4Enabled  bool
	fieldDiagEnabled bool
	fieldPrev        [2][]byte
	fieldPrevID      [2]fieldHistoryIdentity
	fieldPrevValid   [2]bool

	fieldDeltaScratch    []byte
	fieldDeltaLZ4Scratch []byte
	fieldDeltaLZ4        lz4.Compressor
	deltaFieldsSinceFull [2]int

	// Per-polarity compression policy (see compressField) and attempt
	// counters for the stats line. Tick-goroutine owned.
	deltaLosses      [2]int // consecutive delta losses
	deltaBackoff     [2]int // remaining fields to skip delta attempts
	lastFullLZ4Bytes [2]int // last full-LZ4 size; 0 = unknown
	fullLZ4Attempts  uint64
	deltaLZ4Attempts uint64

	// deltaResyncs counts forced full-field resyncs after a hold run
	// or an ACK echo gap (see resyncDeltaHistory). lastEchoResyncFrame
	// rate-limits the echo-gap trigger once echoResyncArmed. Tick-goroutine
	// owned.
	deltaResyncs        uint64
	lastEchoResyncFrame uint32
	echoResyncArmed     bool

	// Period of one field in milliseconds, as the rational
	// periodMsNumer/periodMsDenom precomputed at NewPlane from
	// cfg.Modeline.FieldRateRatio(). NTSC: 1001/60 (≈16.683 ms).
	// PAL:  1000/50 (= 20 ms exact). The values are stored as a
	// rational (rather than a float64) so Position()'s integer
	// math stays exact.
	periodMsNumer int64
	periodMsDenom int64

	// lastBudgetWarn throttles the per-tick budget-overrun WARN to at most
	// once per second. Owned by the tick goroutine; not safe for concurrent
	// access (which never happens by construction).
	lastBudgetWarn time.Time

	// Incompressible-field debug logging is also tick-goroutine owned. Some
	// high-detail scenes can be incompressible for many consecutive fields,
	// so aggregate the hot-path debug line instead of printing per field.
	lastLZ4FallbackDebug       time.Time
	lz4FallbackDebugSuppressed int

	// deltaSelectedTotal counts how many fields the adaptive selector chose
	// to emit as 13-byte LZ4-delta BLITs since session start. Tick-goroutine
	// owned (same single-writer discipline as the scratch slices above); the
	// rolling 5-second stats log in Run snapshots this and reports the
	// per-window delta count via simple subtraction. Counts selector intent
	// regardless of subsequent send success — failed sends are visible as
	// "blit payload send" WARNs.
	deltaSelectedTotal uint64

	// Pause hold (see pausehold.go). lastFrame is the newest frame the tick
	// loop pulled, kept out of the pool and free of OSD pixels so a pause
	// can keep showing it; osdScratch is the progressive OSD stamp target
	// that keeps it clean. Both are tick-goroutine owned. holdReq is the
	// control plane's request channel, served only by the tick loop once
	// inTickLoop is set. keepRasterOnExit suppresses CLOSE when a held
	// plane is cancelled so the next session's INIT inherits the picture.
	lastFrame        *FrameBuf
	osdScratch       []byte
	holdReq          chan holdRequest
	inTickLoop       atomic.Bool
	keepRasterOnExit atomic.Bool
}

// NewPlane constructs a Plane that is ready to Run. The Sender inside cfg
// must already be bound to the MiSTer's address; Plane does not own the
// sender's lifecycle (the control plane may reuse it across sessions).
// Seeds the field-order flip from cfg.SpawnSpec.FieldOrder: "bff" inverts
// the label, "tff" (or empty) leaves it as-is.
func NewPlane(cfg PlaneConfig) *Plane {
	videoHeight := cfg.resolveVideoHeight()
	frameBytes := cfg.FieldWidth * videoHeight * cfg.BytesPerPixel
	fieldBytes := cfg.FieldWidth * cfg.FieldHeight * cfg.BytesPerPixel
	// Largest BLIT payload: one field when interlaced, the whole frame when
	// progressive. lz4Scratch must hold the CompressBlockBound of it, since
	// an LZ4 session sends even an incompressible payload as LZ4.
	payloadBytes := fieldBytes
	if !cfg.Modeline.Interlaced() && frameBytes > payloadBytes {
		payloadBytes = frameBytes
	}
	fieldDiagEnabled := envFieldDiagnostics()
	codec, _ := ResolveCodec(cfg.Codec, groovy.CoreUnknown)
	deltaLZ4Requested := resolveDeltaLZ4Enabled(cfg.DeltaLZ4Enabled)
	deltaLZ4Enabled := codec == CodecLZ4 && deltaLZ4Requested
	if deltaLZ4Enabled {
		slog.Info("adaptive delta-LZ4 enabled",
			"env", deltaLZ4Env)
	} else if deltaLZ4Requested && codec != CodecLZ4 {
		slog.Info("adaptive delta-LZ4 requested but codec is not LZ4",
			"env", deltaLZ4Env)
	}
	fieldHistoryEnabled := fieldDiagEnabled || deltaLZ4Enabled

	p := &Plane{
		cfg:              cfg,
		fieldSender:      cfg.Sender,
		done:             make(chan struct{}),
		framePool:        NewFramePool(framePoolSlots, frameBytes),
		fieldScratch:     make([]byte, fieldBytes),
		lz4Scratch:       make([]byte, lz4.CompressBlockBound(payloadBytes)),
		headerScratch:    make([]byte, groovy.BlitHeaderLZ4Delta),
		codec:            codec,
		deltaLZ4Enabled:  deltaLZ4Enabled,
		fieldDiagEnabled: fieldDiagEnabled,
		holdReq:          make(chan holdRequest),
	}
	if !cfg.Modeline.Interlaced() {
		p.osdScratch = make([]byte, frameBytes)
	}
	p.effCodec.Store(codec)
	p.outputVolume.Store(int32(clampOutputVolume(cfg.OutputVolume)))
	p.initAudioDSP()
	if fieldHistoryEnabled {
		p.fieldPrev[0] = make([]byte, fieldBytes)
		p.fieldPrev[1] = make([]byte, fieldBytes)
		p.fieldDeltaScratch = make([]byte, fieldBytes)
		p.fieldDeltaLZ4Scratch = make([]byte, lz4.CompressBlockBound(fieldBytes))
	}
	// Derive field period (in ms) as a rational from the modeline's
	// FieldRateRatio: period_ms = 1000 / rate_hz, with rate_hz as
	// (rateNumer / rateDenom) → period_ms = 1000 * rateDenom / rateNumer.
	rateNumer, rateDenom := cfg.Modeline.FieldRateRatio()
	if rateNumer <= 0 {
		rateNumer = 60000
		rateDenom = 1001
	}
	p.periodMsNumer = 1000 * rateDenom
	p.periodMsDenom = rateNumer
	if cfg.Modeline.Interlaced() && cfg.SpawnSpec.FieldOrder == "bff" {
		p.fieldOrderFlip.Store(true)
	}
	// Audio meter is constructed even when audio is suppressed at the
	// sender (cfg.SuppressAudioOutput == true): the field-tick path still
	// feeds it real PCM, snapshots are still valid, and operators viewing
	// the chassis still see live scopes for the underlying audio stream.
	// The only sender-side effect of SuppressAudioOutput is that
	// p.sendAudio() becomes a no-op; the meter Observe call (Step 4) runs
	// in parallel because audio is still being decoded for HLS / probe
	// parity. Construction is cheap (~ a few KB of ring allocations).
	if cfg.AudioRate > 0 && cfg.AudioChans > 0 {
		p.audioMeter = NewAudioMeter(cfg.Generation, cfg.AudioRate, cfg.AudioChans)
	}
	return p
}

// initAudioDSP seeds the atomic DSP coeffs and allocates the per-goroutine
// Processor from the config. Called once from NewPlane (and from tests that
// construct a bare &Plane{} directly).
func (p *Plane) initAudioDSP() {
	chans := p.cfg.AudioChans
	if chans <= 0 {
		chans = 2
	}
	params := p.cfg.AudioDSP
	if params.SampleRate == 0 {
		params.SampleRate = p.cfg.AudioRate
	}
	if params.Channels == 0 {
		params.Channels = chans
	}
	c := audiodsp.Design(params)
	p.audioDSP.Store(&c)
	p.audioDSPProc = audiodsp.NewProcessor(chans)
}

// SetFieldOrder changes the interlace field polarity for subsequent
// BLIT_FIELD_VSYNC packets. Safe to call concurrently with Run —
// the pump loop reads fieldOrderFlip atomically per field. Inverting
// the byte without restarting ffmpeg yields a 1-raster-line phase
// shift, which is the "hot-swap" the UI's ScopeHotSwap tier is
// designed around. Only "tff" and "bff" are valid.
func (p *Plane) SetFieldOrder(order string) error {
	switch order {
	case "tff":
		p.fieldOrderFlip.Store(false)
		return nil
	case "bff":
		p.fieldOrderFlip.Store(true)
		return nil
	default:
		return fmt.Errorf("plane: invalid field order %q (want tff or bff)", order)
	}
}

// SetOutputVolume changes the software gain applied to outgoing PCM audio.
// Safe to call concurrently with Run; the pump loop reads the value atomically
// immediately before each AUDIO packet is emitted.
func (p *Plane) SetOutputVolume(volume int) error {
	if volume < 0 || volume > 100 {
		return fmt.Errorf("output volume must be in 0..100, got %d", volume)
	}
	p.outputVolume.Store(int32(volume))
	return nil
}

// SetAudioDSP recomputes the tone/EQ coefficient chain off the audio path and
// atomically publishes it. The send goroutine's Processor picks it up on its
// next chunk and crossfades hard changes. Safe to call concurrently with Run.
func (p *Plane) SetAudioDSP(params audiodsp.Params) error {
	if params.SampleRate == 0 {
		params.SampleRate = p.cfg.AudioRate
	}
	if params.Channels == 0 {
		params.Channels = p.cfg.AudioChans
	}
	c := audiodsp.Design(params)
	p.audioDSP.Store(&c)
	return nil
}

// Position returns the current playback offset since start. Seeded with
// cfg.SeekOffsetMs; advanced by one modeline-derived field period
// (periodMsNumer/periodMsDenom ms, exact) per source frame shown, so it
// freezes with the picture when the source stalls. The timeline
// broadcaster (plex adapter) queries this every second; exact integer
// math prevents drift relative to PMS's timestamps.
func (p *Plane) Position() time.Duration {
	fields := p.positionFields.Load()
	ms := fields*p.periodMsNumer/p.periodMsDenom + int64(p.cfg.SeekOffsetMs)
	return time.Duration(ms) * time.Millisecond
}

// resetPosition clears the field counter. Called at the start of Run before
// the pump loop begins — ensures each session starts at exactly the seek
// offset.
func (p *Plane) resetPosition() {
	p.positionFields.Store(0)
}

// BlitsTotal returns the cumulative count of field ticks since this plane's
// Run() started. Unlike Position() it includes underrun ticks: the status
// home derives its drop percentage and speed from it.
func (p *Plane) BlitsTotal() uint64 { return p.blitsTotal.Load() }

// FramesTotal returns the cumulative count of ffmpeg frames consumed
// (one per source field after deinterlace, equivalent for progressive).
func (p *Plane) FramesTotal() uint64 { return p.framesTotal.Load() }

// Underruns returns the cumulative dataplane underrun count. Increments
// each time the field-pump goroutine has no frame ready when the field
// deadline arrives.
func (p *Plane) Underruns() uint64 { return p.underruns.Load() }

// TornPayloadSends returns the cumulative count of payload streams (BLIT
// field or AUDIO PCM) aborted mid-send by a send error. Each one leaves the
// receiver short of the announced byte count — a torn field on screen and a
// possible framing slip until the receiver realigns.
func (p *Plane) TornPayloadSends() uint64 { return p.tornPayloadSends.Load() }

// LinkHealth is a point-in-time snapshot of the sender→receiver link's
// distress counters, exposed as one struct so the status view and UI meter
// gain future signals without another interface method per counter.
type LinkHealth struct {
	TornPayloadSends uint64 // payload streams aborted mid-send (see F3)
	ENOBUFTotal      uint64 // kernel send-buffer overflows (Sender counter)
	AudioRingDrops   uint64 // audio chunks shed by the delay ring (see F14)
	FramesAhead      uint32 // local frame counter minus last echoed frame
}

// LinkHealth returns the current link-distress snapshot. Safe to call
// concurrently with Run; a Plane built without a Sender (tests) reports
// zero ENOBUFS.
func (p *Plane) LinkHealth() LinkHealth {
	lh := LinkHealth{
		TornPayloadSends: p.tornPayloadSends.Load(),
		AudioRingDrops:   p.audioRingDrops.Load(),
		FramesAhead:      p.framesAhead.Load(),
	}
	if p.cfg.Sender != nil {
		lh.ENOBUFTotal = p.cfg.Sender.ENOBUFCount()
	}
	return lh
}

// updateFramesAhead publishes the live sender-vs-echo frame gap, clamping to
// zero when the echo is at or ahead of the local counter.
func (p *Plane) updateFramesAhead(frameNum, lastEcho uint32) {
	ahead := uint32(0)
	if frameNum > lastEcho {
		ahead = frameNum - lastEcho
	}
	p.framesAhead.Store(ahead)
}

// WireBytes returns the cumulative post-LZ4 bytes sent across the
// Groovy UDP socket. Drives the status home's throughput readout.
// See PR2 spec §S10.
func (p *Plane) WireBytes() uint64 { return p.wireBytes.Load() }

// AudioScopes returns the latest audio-analysis snapshot or nil if no
// snapshot has been published yet (or if audio is suppressed and no
// meter was constructed). Returned pointer is read-only.
func (p *Plane) AudioScopes() *AudioScopeSnapshot {
	if p.audioMeter == nil {
		return nil
	}
	return p.audioMeter.AudioScopes()
}

// LastACKAge returns the wall-clock duration since the last ACK was
// parsed, or 0 if no ACK has arrived yet. The status home displays
// "echo stall" style indicators when this exceeds an adapter-defined
// threshold.
func (p *Plane) LastACKAge() time.Duration {
	ns := p.lastACKUnix.Load()
	if ns == 0 {
		return 0
	}
	return time.Since(time.Unix(0, ns))
}

// advancePosition moves the reported position on by one field. Called once
// per tick that showed a new source frame, never on a duplicate-field tick:
// a pause after a source stall must resume from the picture on screen.
func (p *Plane) advancePosition() {
	p.positionFields.Add(1)
}

func (p *Plane) emitField(nextField uint8) uint8 {
	if !p.cfg.Modeline.Interlaced() {
		return 0
	}
	if p.fieldOrderFlip.Load() {
		return nextField ^ 1
	}
	return nextField
}

// resolveVideoHeight is the single source of truth for the full
// progressive frame height the FFmpeg pipeline emits. Used by both
// NewPlane (to size frame buffers) and Run (to spawn the reader). MUST
// NOT be duplicated — keeping the resolution in one place prevents the
// frame-pool sizing from drifting away from the reader's expected
// width*height*bpp.
func (cfg PlaneConfig) resolveVideoHeight() int {
	if cfg.SpawnSpec.OutputHeight > 0 {
		return cfg.SpawnSpec.OutputHeight
	}
	h := cfg.FieldHeight
	if cfg.Modeline.Interlaced() {
		h *= 2
	}
	return h
}

// fieldPeriodFromModeline returns one field's wall-clock duration as
// integer nanoseconds. Same semantics as
// time.Duration(float64(time.Second) / ml.FieldRate()) but without the
// sub-µs truncation of float division. Matches the integer-exact
// position math at Position(). Returns 0 on a zero/invalid modeline.
func fieldPeriodFromModeline(ml groovy.Modeline) time.Duration {
	if ml.PClock <= 0 || ml.HTotal == 0 || ml.VTotal == 0 {
		return 0
	}
	pixelsPerField := uint64(ml.HTotal) * uint64(ml.VTotal)
	if ml.Interlaced() {
		pixelsPerField /= 2
	}
	pclockHz := uint64(ml.PClock * 1_000_000)
	if pclockHz == 0 {
		return 0
	}
	return time.Duration((pixelsPerField * 1_000_000_000) / pclockHz)
}

// Done returns a channel closed when Run exits (EOF, ctx cancel, or error).
func (p *Plane) Done() <-chan struct{} { return p.done }

// EffectiveCodec returns the session's codec: provisional until Run has
// probed the core, then final. Safe for concurrent use.
func (p *Plane) EffectiveCodec() Codec {
	c, _ := p.effCodec.Load().(Codec)
	return c
}

// Core returns the MiSTer core detected by Run's GET_VERSION probe, or
// groovy.CoreUnknown before the probe. Safe for concurrent use.
func (p *Plane) Core() groovy.Core { return groovy.Core(p.core.Load()) }

// applySessionCodec resolves the session's final codec against the probed
// core and allocates what that codec needs (design 2026-09-28 §4.2). Called
// by Run after the core probe and before INIT.
//
// Under NLC, delta-LZ4 is off, and the NLC encoder and its output buffer
// are allocated on first use and kept for the Plane's lifetime. If the
// encoder cannot be built (an invalid size or NEAR, or a pixel format other
// than RGB888), the session falls back to LZ4, which effCodec and the INIT
// byte then report.
func (p *Plane) applySessionCodec(core groovy.Core) {
	codec, warning := ResolveCodec(p.cfg.Codec, core)
	if warning != "" {
		slog.Warn("video codec fallback", "reason", warning, "core", core.String())
	}
	if codec == CodecNLC {
		if err := p.ensureNLCEncoder(); err != nil {
			slog.Warn("video codec fallback",
				"reason", "nlc encoder unavailable; using lz4",
				"err", err,
				"core", core.String())
			codec = CodecLZ4
		}
	}
	if codec != CodecLZ4 {
		// Delta is LZ4-only; drop it so no other codec consults LZ4 history.
		// Field history stays only for GROOVY_FIELD_DIAG (§5.2).
		if p.deltaLZ4Enabled {
			slog.Info("adaptive delta-LZ4 disabled: session codec is not LZ4",
				"codec", string(codec))
			if !p.fieldDiagEnabled {
				p.fieldPrev = [2][]byte{}
				p.fieldDeltaScratch, p.fieldDeltaLZ4Scratch = nil, nil
			}
		}
		p.deltaLZ4Enabled = false
	}
	p.codec = codec
	p.effCodec.Store(codec)
}

// ensureNLCEncoder builds the NLC encoder and its output buffer once per
// Plane. The encoder input is one transmitted payload: a field for
// interlaced modes, or the full progressive frame, both FieldHeight rows of
// RGB888.
func (p *Plane) ensureNLCEncoder() error {
	if p.nlcEnc != nil {
		return nil
	}
	if p.cfg.BytesPerPixel != 3 {
		return fmt.Errorf("nlc needs 3 bytes per pixel (RGB888), got %d", p.cfg.BytesPerPixel)
	}
	params := nlc.Params{
		Width:  p.cfg.FieldWidth,
		Height: p.cfg.FieldHeight,
		Near:   p.cfg.NLCNear,
		Pack:   p.cfg.NLCPack,
	}
	// The tick loop hands sendField one of two payload shapes: an
	// extracted field for interlaced modes (FieldWidth*FieldHeight, via
	// ExtractFieldFromFrameInto), or the full progressive frame for
	// progressive modes (FieldWidth*resolveVideoHeight). The encoder above
	// is sized for FieldWidth*FieldHeight rows; if the progressive frame
	// height diverges from FieldHeight (SpawnSpec.OutputHeight overridden),
	// every field would miss nlc.FrameBytes and get skipped via
	// noteNLCEncodeError. Catch the mismatch here instead so the session
	// falls back to LZ4 up front.
	payloadBytes := p.cfg.FieldWidth * p.cfg.FieldHeight * p.cfg.BytesPerPixel
	if !p.cfg.Modeline.Interlaced() {
		payloadBytes = p.cfg.FieldWidth * p.cfg.resolveVideoHeight() * p.cfg.BytesPerPixel
	}
	if want := nlc.FrameBytes(params); payloadBytes != want {
		return fmt.Errorf("nlc field payload is %d bytes, encoder expects %d (width=%d height=%d bpp=%d)",
			payloadBytes, want, params.Width, params.Height, p.cfg.BytesPerPixel)
	}
	enc, err := nlc.NewEncoder(params)
	if err != nil {
		return err
	}
	p.nlcEnc = enc
	p.nlcScratch = make([]byte, nlc.MaxEncodedSize(params))
	return nil
}

// initCompressionByte is INIT byte[1] for the session's current codec.
func (p *Plane) initCompressionByte() byte {
	return initCompressionByte(p.codec, p.cfg.NLCNear, p.cfg.NLCPack == nlc.PackRice)
}

// Run is the orchestration spine. Blocks until ctx is cancelled, the FFmpeg
// child exits, or the video pipe closes. Returns ctx.Err() on cancellation
// and nil on a clean EOF; propagates spawn / handshake errors directly.
func (p *Plane) Run(ctx context.Context) error {
	defer close(p.done)
	// The reader goroutines block on ctx when their queues are full. Run can
	// end by itself (EOF, error, expired pause hold) while the caller's ctx
	// is still live, so release them here or they pin the frame pool.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var proc processHandle
	if p.cfg.Frames != nil {
		proc = newFrameSourceProcess(p.cfg.Frames, p.cfg.FieldWidth*p.cfg.resolveVideoHeight()*p.cfg.BytesPerPixel)
	} else {
		var err error
		if proc, err = spawnProcess(ctx, p.cfg.SpawnSpec); err != nil {
			return fmt.Errorf("ffmpeg spawn: %w", err)
		}
	}
	p.proc = proc
	defer proc.Stop()

	audioRate, audioChans := p.effectiveAudioConfig()
	audioEnabled := audioRate > 0 && audioChans > 0
	audioDelayN := 0
	if audioEnabled {
		audioDelayN = envAudioDelayFields(p.cfg.Modeline)
	}

	// 0. Core probe (design 2026-09-28 §3.1). Same socket contract as
	//    INIT: it runs before the Drainer starts. It runs on every session,
	//    because the user may switch cores between casts.
	coreVersion, err := p.cfg.Sender.ProbeVersion(coreProbeTimeout)
	if err != nil {
		if p.cfg.OnInit != nil {
			p.cfg.OnInit(err)
		}
		return fmt.Errorf("core version probe: %w", err)
	}
	core := groovy.CoreFromVersion(coreVersion)
	p.core.Store(uint32(core))
	// The final codec, and its scratch, are settled before INIT is built so
	// INIT byte[1] names the codec actually used.
	p.applySessionCodec(core)
	// 1. INIT handshake (ACK-gated; 60 ms timeout). Must happen BEFORE the
	//    Drainer goroutine starts reading from the socket — otherwise it
	//    swallows the ACK.
	soundRate := rateCodeForHz(audioRate)
	initPkt := groovy.BuildInit(p.initCompressionByte(), soundRate, byte(audioChans), p.cfg.RGBMode)
	// 3 attempts × 60 ms: INIT is the one ACK-gated exchange, and a single
	// lost datagram on a busy host should not fail the whole session.
	// SendInitAwaitACK flushes stale ACKs from the shared socket before
	// each attempt so a previous session's tail cannot satisfy the
	// handshake (audit F4/F10).
	ack, err := p.cfg.Sender.SendInitAwaitACKWithRetry(initPkt, 60*time.Millisecond, 3)
	if p.cfg.OnInit != nil {
		p.cfg.OnInit(err)
	}
	if err != nil {
		return fmt.Errorf("init handshake: %w", err)
	}
	p.audioReady.Store(audioEnabled && ack.AudioReady())
	p.fpgaFrame.Store(ack.FPGAFrame)
	p.lastACKUnix.Store(time.Now().UnixNano())
	keepaliveIdle := p.cfg.KeepaliveIdle
	if keepaliveIdle <= 0 {
		keepaliveIdle = defaultKeepaliveIdle
	}
	keepaliveStop := make(chan struct{})
	keepaliveDone := make(chan struct{})
	go func() {
		defer close(keepaliveDone)
		runKeepalive(p.cfg.Sender, keepaliveIdle, keepaliveStop)
	}()
	defer func() {
		close(keepaliveStop)
		<-keepaliveDone
	}()

	// Session-start lifecycle marker. One INFO line per session with the
	// negotiated parameters so the operator can correlate later events
	// against what was actually configured.
	sessionStart := time.Now()
	slog.Info("dataplane session started",
		"codec", string(p.codec),
		"core", core.String(),
		"core_version", coreVersion,
		"rgb_mode", p.cfg.RGBMode,
		"audio_rate", audioRate,
		"audio_chans", audioChans,
		"audio_ready", p.audioReady.Load(),
		"audio_delay_fields", audioDelayN,
		"audio_delay_ms", float64(audioDelayN)*float64(p.periodMsNumer)/float64(p.periodMsDenom),
		"field_width", p.cfg.FieldWidth,
		"field_height", p.cfg.FieldHeight,
		"interlaced", p.cfg.Modeline.Interlaced(),
		"pclock_mhz", p.cfg.Modeline.PClock,
		"htotal", p.cfg.Modeline.HTotal,
		"vtotal", p.cfg.Modeline.VTotal,
		"direct_play", p.cfg.SpawnSpec.UseSSSeek,
		"seek_offset_ms", p.cfg.SeekOffsetMs,
		"field_order", p.cfg.SpawnSpec.FieldOrder,
		"aspect_mode", p.cfg.SpawnSpec.AspectMode,
		"pacing_us", p.cfg.Sender.PacingInterval().Microseconds())

	// 2. SWITCHRES (fire-and-forget).
	if err := p.cfg.Sender.Send(groovy.BuildSwitchres(p.cfg.Modeline)); err != nil {
		return fmt.Errorf("switchres: %w", err)
	}

	// 3. Start drainer for subsequent ACKs (frame echo, audio-ready updates).
	//    Stop it on return so a preempting session's SendInitAwaitACK gets
	//    uncontested access to the socket — the sender is shared across
	//    sessions for stable source port, so the drainer MUST be explicitly
	//    stopped; closing the socket isn't an option.
	ackCh := make(chan groovy.ACK, 4)
	drainer := groovynet.NewDrainer(p.cfg.Sender, ackCh)
	go drainer.Run()
	defer drainer.Stop()

	// 4. Readers + timer. videoCh now carries *FrameBuf pointers from the
	//    framePool; the tick loop returns each buffer to the pool after
	//    sendField completes. Audio path is unchanged for this perf pack.
	videoCh := make(chan *FrameBuf, videoChCap)
	var audioCh chan []byte
	videoHeight := p.cfg.resolveVideoHeight()
	go ReadFramesFromPipePooledContext(ctx, proc.VideoPipe(), p.framePool, videoCh)
	if audioEnabled {
		audioCh = make(chan []byte, audioChCap)
		go ReadAudioFromPipeContext(ctx, proc.AudioPipe(), audioRate, audioChans, p.cfg.Modeline, audioCh)
	}

	// Audio delay buffer. The CRT introduces structural latency between BLIT
	// arrival and pixels-visible-on-screen (FPGA buffers the field for the
	// next vsync, then the raster scans top-to-bottom over a full field
	// period). Audio chunks queue into the FPGA's audio FIFO and play out
	// through the DAC nearly immediately. Net effect: audio leads video by
	// some integer number of fields, perceptible as A/V desync.
	//
	// GROOVY_AUDIO_DELAY_FIELDS holds N field-periods of audio in a ring
	// buffer before sending. The default is modeline-derived from roughly
	// 67 ms of display latency (4 NTSC fields, 3 PAL fields). Set
	// GROOVY_AUDIO_DELAY_FIELDS=0 to disable for diagnostics, or override
	// with an empirically tuned field count. When the receiver stalls
	// (audio-ready low) long enough to fill the ring, the OLDEST chunk is
	// shed per push so recovery resumes with the freshest audio (F14).
	audioRing := newAudioDelayRing(audioDelayN)

	// 4b. Startup prebuffer. Wait for ffmpeg to ramp up (open input,
	//     init decoder, build filter chain) before the field tick fires.
	//     Without this, the first ~30-180 ticks consume a starved videoCh
	//     and emit duplicate-field BLITs while ffmpeg is still warming
	//     up — operators see that as choppy startup. audioCh is drained
	//     concurrently so the audio reader can't fill (audioChCap) and
	//     backpressure ffmpeg's muxer into a prebuffer deadlock. Index-
	//     paired pulls in the tick loop preserve A/V sync because both
	//     streams arrive from ffmpeg in PTS order.
	prebufferTarget := envPrebufferFields(videoChCap)
	prebufferTimeout := envPrebufferTimeout()
	videoPrebuffer, audioPrebuffer, prebufferExit := p.prebuffer(
		ctx, proc.Done(), videoCh, audioCh, ackCh, func(a groovy.ACK) {
			p.audioReady.Store(audioEnabled && a.AudioReady())
			p.fpgaFrame.Store(a.FPGAFrame)
			p.lastACKUnix.Store(time.Now().UnixNano())
		}, prebufferTarget, prebufferTimeout)
	// Cancelling ctx also kills ffmpeg (exec.CommandContext), so a pause,
	// seek or stop during startup can surface here as ffmpeg_exit or
	// video_pipe_eof. Report it as the cancellation it is: the manager
	// keeps the session on context.Canceled but ends it on any other error.
	if prebufferExit != "" && prebufferExit != "timeout" && ctx.Err() != nil {
		prebufferExit = "context_cancelled"
	}
	switch prebufferExit {
	case "context_cancelled", "ffmpeg_exit", "video_pipe_eof":
		for _, fb := range videoPrebuffer {
			p.framePool.Put(fb)
		}
		slog.Info("dataplane session ended during prebuffer",
			"reason", prebufferExit,
			"duration_s", time.Since(sessionStart).Seconds(),
			"enobuf_total", p.cfg.Sender.ENOBUFCount())
		_ = p.cfg.Sender.Send(groovy.BuildClose())
		if prebufferExit == "context_cancelled" {
			return ctx.Err()
		}
		if prebufferExit == "ffmpeg_exit" {
			return fmt.Errorf("ffmpeg exited during prebuffer: %w", ErrNoVideo)
		}
		return fmt.Errorf("video pipe closed during prebuffer: %w", ErrNoVideo)
	}
	// "timeout" or "" — proceed to the tick loop. On timeout, the tick
	// loop's existing underrun → holdField path covers the gap until
	// ffmpeg catches up, so the prebuffer can never deadlock playback.

	fieldPeriod := fieldPeriodFromModeline(p.cfg.Modeline)
	if fieldPeriod <= 0 {
		// Modeline doesn't produce a valid period (zero PClock etc.).
		// Fall back to the previous float-derived value so we don't
		// silently freeze.
		fieldRate := p.cfg.Modeline.FieldRate()
		if fieldRate <= 0 {
			// Last-resort fallback when the modeline carries no
			// timing at all. Matches NTSC 60000/1001 to avoid
			// freezing the tick loop; production never hits this
			// because all manager-built modelines produce valid
			// periods.
			fieldRate = 60000.0 / 1001.0
		}
		fieldPeriod = time.Duration(float64(time.Second) / fieldRate)
	}
	timer := time.NewTimer(fieldPeriod)
	defer timer.Stop()
	clock := newFieldClock(time.Now(), fieldPeriod)
	linePeriod := rasterLinePeriod(p.cfg.Modeline)
	latestACK := ack
	lastCorrectedEcho := ack.FrameEcho
	var parity *fieldParityTracker
	if p.cfg.Modeline.Interlaced() {
		parity = newFieldParityTracker()
	}
	var (
		avPair             avPairer
		lastAudioResyncLog time.Time
	)

	// 5. Position bookkeeping — one tick = one NTSC field (1001/60 ms, exact).
	p.resetPosition()

	var (
		frameNum                uint32 // increments once per BLIT_FIELD_VSYNC
		nextField               uint8
		consecutiveUnderruns    int
		consecutiveUnderrunFrom time.Time

		// FPGA-frame-echo watchdog. The receiver echoes the most recent
		// successfully-decoded frame in every ACK. If our outgoing frameNum
		// keeps advancing but echo stalls, the FPGA is stuck — usually a
		// torn LZ4 field where chunks were dropped mid-payload. Audio
		// continues to play (independent path) which is exactly the
		// "video freezes, audio continues" symptom.
		lastEcho            uint32
		ticksSinceEchoMoved int

		// Receiver-distress edge detection over ACK status bits (see
		// ackDistressTransitions). Seeded from the INIT ACK below.
		lastACKStatus    byte
		lastDistressWarn time.Time

		// Rolling 5-second stats. Reset each statsTicker fire. Gives the
		// operator a "grep dataplane stats" view of the session evolving
		// without waiting for threshold-triggered warns.
		statWindow         dataplaneStatsWindow
		statMaxFramesAhead uint32

		// Cumulative counters for the session-end lifecycle marker.
		// Incremented in tandem with the rolling-window counters but
		// never reset — survives across stats-ticker fires.
		sessionTotalFields     uint64
		sessionTotalDuplicates uint64
		sessionEndReason       = "unknown"
	)
	lastEcho = ack.FrameEcho
	lastACKStatus = ack.Status
	statWindow.reset(p.wireBytes.Load(), p.deltaSelectedTotal, p.TornPayloadSends(), p.cfg.Sender.ENOBUFCount())
	statsTicker := time.NewTicker(5 * time.Second)
	defer statsTicker.Stop()

	// Session-end lifecycle marker. Fires on every Run exit (ctx cancel,
	// ffmpeg exit, EOF, error). Captures cumulative session totals so the
	// operator can compute aggregate health (avg fields/sec, duplicate
	// share, etc.) without scanning every rolling-stats line.
	defer func() {
		slog.Info("dataplane session ended",
			"reason", sessionEndReason,
			"duration_s", time.Since(sessionStart).Seconds(),
			"fields_sent_total", sessionTotalFields,
			"duplicates_total", sessionTotalDuplicates,
			"final_position_s", p.Position().Seconds(),
			"frame_num_final", frameNum,
			"frame_echo_final", lastEcho,
			"enobuf_total", p.cfg.Sender.ENOBUFCount(),
			"torn_payload_sends_total", p.TornPayloadSends(),
			"audio_ring_drops_total", audioRing.Drops(),
			"nlc_encode_errors_total", p.nlcEncodeErrors.Load())
	}()
	// nextField is the row-stripe parity walking 0,1,0,1 every tick. The
	// configured TFF/BFF baseline is encoded in fieldOrderFlip alone (set by
	// NewPlane and SetFieldOrder); seeding nextField here would double-encode
	// it and cancel the flip out across a restart.

	// Pause hold state (see pausehold.go). procDone is nilled once the hold
	// stops the source so its exit no longer ends the session; holdExpiry
	// fires when the hold's time limit runs out.
	var (
		holding    bool
		holdExpiry <-chan time.Time
	)
	// End-of-stream state. ffmpeg exits once its last frame is written, well
	// before the queue has been shown, so its exit only sets sourceExited;
	// the session ends when the video queue closes, plus tailTicks more
	// fields to send the audio still in the delay ring.
	var (
		sourceExited bool
		tailTicks    int
	)
	procDone := proc.Done()
	p.inTickLoop.Store(true)
	defer p.inTickLoop.Store(false)

	for {
		select {
		case <-ctx.Done():
			sessionEndReason = "context_cancelled"
			if !holding || !p.keepRasterOnExit.Load() {
				_ = p.cfg.Sender.Send(groovy.BuildClose())
			}
			return ctx.Err()
		case <-procDone:
			if ctx.Err() != nil {
				// The cancel killed ffmpeg; select picked this ready case
				// over ctx.Done. Not an EOF (see the prebuffer note above).
				sessionEndReason = "context_cancelled"
				_ = p.cfg.Sender.Send(groovy.BuildClose())
				return ctx.Err()
			}
			sourceExited = true
			procDone = nil
		case req := <-p.holdReq:
			if holding {
				req.reply <- true
				break
			}
			if p.lastFrame == nil {
				req.reply <- false
				break
			}
			holding = true
			procDone = nil
			// Stop the source off the tick goroutine: ffmpeg's Stop waits
			// for the child to be reaped. The readers then hit EOF (or
			// ctx at release) on their own; nothing pulls from them again.
			go proc.Stop()
			if req.maxHold > 0 {
				holdTimer := time.NewTimer(req.maxHold)
				defer holdTimer.Stop()
				holdExpiry = holdTimer.C
			}
			slog.Info("pause hold engaged; holding the last frame on the CRT",
				"max_hold_s", req.maxHold.Seconds(),
				"position_s", p.Position().Seconds())
			req.reply <- true
		case <-holdExpiry:
			sessionEndReason = "pause_hold_expired"
			slog.Info("pause hold expired; releasing the CRT")
			_ = p.cfg.Sender.Send(groovy.BuildClose())
			return ErrPauseHoldExpired
		case a := <-ackCh:
			p.audioReady.Store(audioEnabled && a.AudioReady())
			p.fpgaFrame.Store(a.FPGAFrame)
			p.lastACKUnix.Store(time.Now().UnixNano())
			latestACK = a
			if echoAdvanced(a, lastEcho) {
				p.noteEchoAdvance(lastEcho, a.FrameEcho, frameNum)
				lastEcho = a.FrameEcho
				ticksSinceEchoMoved = 0
				p.updateFramesAhead(frameNum, lastEcho)
				if parity != nil {
					p.observeFieldParity(parity, a, frameNum)
				}
			}
			// Receiver-distress edges (sync loss, frameskip). Throttled to
			// one warn per second — under sustained distress the edges
			// re-fire every few ACKs and would otherwise flood the log.
			if events := ackDistressTransitions(lastACKStatus, a.Status); len(events) > 0 &&
				time.Since(lastDistressWarn) >= time.Second {
				lastDistressWarn = time.Now()
				slog.Warn("receiver distress signals in ACK",
					"events", events,
					"status_bits", fmt.Sprintf("%08b", a.Status),
					"frame_sent", frameNum,
					"frame_echo", a.FrameEcho,
					"fpga_frame", a.FPGAFrame)
			}
			lastACKStatus = a.Status
			if correction, ok := rasterCorrection(a, p.cfg.Modeline, linePeriod, fieldPeriod, lastCorrectedEcho); ok {
				clock.correct(correction)
				resetTimer(timer, clock.delay(time.Now()))
				lastCorrectedEcho = a.FrameEcho
			}
		case <-statsTicker.C:
			// One-line rolling snapshot of the session. Reset counters
			// each interval so values represent "the last 5 seconds."
			currentFramesAhead := uint32(0)
			if frameNum > lastEcho {
				currentFramesAhead = frameNum - lastEcho
			}
			statWindow.observeQueues(len(videoCh), len(videoPrebuffer), len(audioCh), len(audioPrebuffer), audioRing.Len())
			wireBytesTotal := p.wireBytes.Load()
			snap := dataplaneStatsSnapshot{
				window:             5 * time.Second,
				videoQueueLen:      len(videoCh),
				videoQueueCap:      cap(videoCh),
				videoPrebufferLen:  len(videoPrebuffer),
				audioQueueLen:      len(audioCh),
				audioQueueCap:      cap(audioCh),
				audioPrebufferLen:  len(audioPrebuffer),
				audioRingLen:       audioRing.Len(),
				audioRingCap:       audioRing.Cap(),
				framesTotal:        p.framesTotal.Load(),
				underrunsTotal:     p.underruns.Load(),
				blitsTotal:         p.BlitsTotal(),
				maxFramesAhead:     statMaxFramesAhead,
				currentFramesAhead: currentFramesAhead,
				enobufTotal:        p.cfg.Sender.ENOBUFCount(),
				tornTotal:          p.TornPayloadSends(),
				audioRingDrops:     p.audioRingDrops.Load(),
				audioResyncDrops:   avPair.resyncDrops,
				audioDebt:          avPair.debt,
				wireBytesTotal:     wireBytesTotal,
				position:           p.Position(),
				audioReady:         p.audioReady.Load(),
				deltaEnabled:       p.deltaLZ4Enabled,
				deltaSelectedTotal: p.deltaSelectedTotal,
				deltaResyncsTotal:  p.deltaResyncs,
				fullLZ4Attempts:    p.fullLZ4Attempts,
				deltaLZ4Attempts:   p.deltaLZ4Attempts,
			}
			if parity != nil {
				snap.parityTracked = true
				snap.parityRelation, snap.parityLocked = parity.relation()
				snap.paritySlipsTotal = parity.slips
				snap.parityFlutterTotal = parity.flutter
			}
			// Eventful windows (duplicates, budget overruns, torn sends,
			// ENOBUFS) surface at Info so degradation is visible at the
			// default log level; healthy windows stay behind Debug.
			if dataplaneStatsEventful(statWindow, snap) {
				slog.Info("dataplane stats", dataplaneStatsAttrs(statWindow, snap)...)
			} else if slog.Default().Enabled(ctx, slog.LevelDebug) {
				slog.Debug("dataplane stats", dataplaneStatsAttrs(statWindow, snap)...)
			}
			statWindow.reset(wireBytesTotal, p.deltaSelectedTotal, snap.tornTotal, snap.enobufTotal)
			statMaxFramesAhead = 0
		case <-timer.C:
			clock.fired(time.Now())
			frameNum++
			ticksSinceEchoMoved++
			statWindow.ticks++
			p.updateFramesAhead(frameNum, lastEcho)
			if framesAhead := frameNum - lastEcho; frameNum > lastEcho && framesAhead > statMaxFramesAhead {
				statMaxFramesAhead = framesAhead
			}
			// FPGA-frame-echo watchdog: if our frameNum keeps advancing but
			// the echo hasn't moved, the receiver is stuck (usually a torn
			// LZ4 field). Log at first sign (60 ticks ≈ 1 sec) and every
			// 5 sec after, so the operator can see the freeze in real time.
			if ticksSinceEchoMoved == 60 || (ticksSinceEchoMoved > 60 && ticksSinceEchoMoved%300 == 0) {
				slog.Warn("FPGA frame echo stalled; sender ahead of receiver",
					"frame_sent", frameNum,
					"frame_echo", lastEcho,
					"frames_ahead", frameNum-lastEcho,
					"ticks_since_echo_moved", ticksSinceEchoMoved,
					"audio_ready", p.audioReady.Load())
			}
			// The FFmpeg pipeline emits full-height progressive frames at the
			// field cadence. Keep the BLIT header field bit aligned to the local
			// row-stripe order here; deriving parity from live vgaF1 feedback
			// would risk tagging a top-field payload as bottom-field (or vice
			// versa).
			//
			// Live TFF↔BFF flip (SetFieldOrder): when the operator swaps field
			// order via the UI mid-session, fieldOrderFlip toggles true. We
			// invert emitField so BOTH the header tag and the payload slice
			// (ExtractFieldFromFrameInto below) swap together — inverting only
			// the header would send top-field pixels tagged as bottom-field.
			emitField := p.emitField(nextField)
			if parity != nil {
				// Recorded before the send outcome is known: a field an NLC
				// encode error later skips (impossible with validated
				// params — ensureNLCEncoder rejects a bad size/NEAR up
				// front) is still counted as sent here. Acceptable: that
				// path is unreachable in practice, and recordSent tracks
				// intended field-order parity, not wire delivery.
				parity.recordSent(frameNum, emitField)
			}
			if holding {
				// Paused: resend the held frame (with the live OSD) every
				// field so the core keeps scanning a real picture. No audio
				// is sent and the position does not advance.
				sendStats := p.sendField(frameNum, emitField,
					p.fieldPayload(p.lastFrame.Data[:p.lastFrame.N], videoHeight, emitField, time.Now()))
				if !sendStats.skipped {
					statWindow.fieldsSent++
					sessionTotalFields++
				}
				statWindow.observeField(sendStats, p.fieldBudgetThreshold())
				if p.cfg.Modeline.Interlaced() {
					nextField ^= 1
				} else {
					nextField = 0
				}
				if correction, ok := rasterCorrection(latestACK, p.cfg.Modeline, linePeriod, fieldPeriod, lastCorrectedEcho); ok {
					clock.correct(correction)
					lastCorrectedEcho = latestACK.FrameEcho
				}
				resetTimer(timer, clock.delay(time.Now()))
				break
			}
			fb, fbOK, fbClosed := pullVideoFrame(&videoPrebuffer, videoCh)
			statWindow.observeQueues(len(videoCh), len(videoPrebuffer), len(audioCh), len(audioPrebuffer), audioRing.Len())
			statWindow.observeVideoBacklogAfterPull(len(videoPrebuffer) + len(videoCh))
			// The video pipe closes when ffmpeg exits. If something else
			// keeps it open, give up once the queue has stayed empty.
			abandoned := !fbOK && !fbClosed && sourceExited && consecutiveUnderruns >= sourceExitMaxUnderruns
			if fbClosed || abandoned {
				if ctx.Err() != nil {
					sessionEndReason = "context_cancelled"
					_ = p.cfg.Sender.Send(groovy.BuildClose())
					return ctx.Err()
				}
				if abandoned || audioRing.Len() == 0 || tailTicks >= audioRing.Cap() {
					sessionEndReason = "video_pipe_eof"
					if abandoned {
						sessionEndReason = "ffmpeg_exit"
					}
					_ = p.cfg.Sender.Send(groovy.BuildClose())
					return nil
				}
				tailTicks++
			}
			if fbOK {
				if consecutiveUnderruns >= 30 {
					slog.Debug("video pipe recovered after duplicate-field underrun",
						"fields", consecutiveUnderruns,
						"duration_ms", time.Since(consecutiveUnderrunFrom).Milliseconds())
				}
				consecutiveUnderruns = 0
				consecutiveUnderrunFrom = time.Time{}
				payload := p.fieldPayload(fb.Data[:fb.N], videoHeight, emitField, time.Now())
				sendStats := p.sendField(frameNum, emitField, payload)
				if !sendStats.skipped {
					statWindow.fieldsSent++
					sessionTotalFields++
				}
				statWindow.observeField(sendStats, p.fieldBudgetThreshold())
				// Trailing Put — invariant (2): sendField does not return
				// errors out of Run, so unconditional Put after sendField
				// is safe. defer is reserved for panic-prone code paths.
				// The frame itself is retained as lastFrame for a pause
				// hold; the one it replaces goes back to the pool.
				p.retainLastFrame(fb)
				if !sendStats.skipped {
					p.framesTotal.Add(1)
				}
				p.advancePosition()
			} else if fbClosed {
				p.holdField(frameNum, emitField) // end of stream, not an underrun
			} else {
				if consecutiveUnderruns == 0 {
					consecutiveUnderrunFrom = time.Now()
				}
				consecutiveUnderruns++
				p.underruns.Add(1)
				if consecutiveUnderruns == 30 || consecutiveUnderruns%120 == 0 {
					slog.Warn("video pipe underrun; holding last field on raster",
						"fields", consecutiveUnderruns,
						"duration_ms", time.Since(consecutiveUnderrunFrom).Milliseconds(),
						"audio_ready", p.audioReady.Load())
				}
				p.holdField(frameNum, emitField)
				statWindow.duplicates++
				sessionTotalDuplicates++
			}
			if p.cfg.Modeline.Interlaced() {
				nextField ^= 1
			} else {
				nextField = 0
			}

			// Audio: gated on ACK bit 6 (fpga.audio). Each tick we (a) take
			// the chunk paired with this tick's video frame (none on a
			// duplicate-field tick; stale chunks dropped after an audio
			// stall — see avPairer) into the ring's tail and (b) pop the
			// ring's head if it holds more than audioDelayN entries.
			// audioDelayN=0 collapses to "send the chunk we just read this
			// tick"; audioDelayN>0 holds N ticks of audio before starting
			// to send, shifting playback later relative to video on the
			// CRT. Never blocks the pump.
			if audioEnabled {
				dropsBefore := avPair.resyncDrops
				pcm := avPair.next(fbOK, &audioPrebuffer, audioCh)
				if dropped := avPair.resyncDrops - dropsBefore; dropped > 0 &&
					time.Since(lastAudioResyncLog) >= time.Second {
					lastAudioResyncLog = time.Now()
					slog.Info("audio resynced to video after audio stall",
						"dropped_chunks", dropped,
						"resync_drops_total", avPair.resyncDrops)
				}
				if len(pcm) > 0 {
					if audioRing.Push(pcm) {
						p.audioRingDrops.Add(1)
						slog.Debug("audio delay ring full; dropped oldest chunk",
							"drops_total", audioRing.Drops(),
							"audio_ready", p.audioReady.Load())
					}
				}
				if p.audioReady.Load() {
					delayN := audioDelayN
					if fbClosed {
						delayN = 0 // no more video to wait for; play out the ring
					}
					if oldest := audioRing.PopIfBeyond(delayN); len(oldest) > 0 {
						if p.audioMeter != nil {
							p.audioMeter.Observe(oldest, audioChans, audioRate)
						}
						p.sendAudio(oldest)
					}
				}
			}
			statWindow.observeQueues(len(videoCh), len(videoPrebuffer), len(audioCh), len(audioPrebuffer), audioRing.Len())
			p.blitsTotal.Add(1)
			if correction, ok := rasterCorrection(latestACK, p.cfg.Modeline, linePeriod, fieldPeriod, lastCorrectedEcho); ok {
				clock.correct(correction)
				lastCorrectedEcho = latestACK.FrameEcho
			}
			resetTimer(timer, clock.delay(time.Now()))
		}
	}
}

// observeFieldParity feeds one echo-advancing ACK to the parity tracker and
// logs the first lock and any slip. A slip while the operator's tff/bff flip
// is unchanged means the sender's field cadence lost phase with the CRT's
// raster; a slip right after a UI flip is that flip taking effect.
func (p *Plane) observeFieldParity(parity *fieldParityTracker, a groovy.ACK, frameSent uint32) {
	locked, slipped := parity.observe(a.FrameEcho, a.VGAField())
	if !locked && !slipped {
		return
	}
	rel, _ := parity.relation()
	attrs := []any{
		"relation", rel,
		"field_order_flip", p.fieldOrderFlip.Load(),
		"frame_sent", frameSent,
		"frame_echo", a.FrameEcho,
		"fpga_frame", a.FPGAFrame,
		"fpga_vcount", a.FPGAVCount,
		"slips_total", parity.slips,
		"flutter_total", parity.flutter,
	}
	if locked {
		slog.Info("field parity locked to CRT raster", attrs...)
		return
	}
	slog.Warn("field parity slipped; fields now land on the opposite raster field", attrs...)
}

func rasterLinePeriod(ml groovy.Modeline) time.Duration {
	if ml.PClock <= 0 || ml.HTotal == 0 {
		return 0
	}
	seconds := float64(ml.HTotal) / (ml.PClock * 1_000_000)
	return time.Duration(seconds * float64(time.Second))
}

func rasterCorrection(ack groovy.ACK, ml groovy.Modeline, linePeriod, fieldPeriod time.Duration, lastEcho uint32) (time.Duration, bool) {
	if linePeriod <= 0 || ack.FrameEcho == 0 || ack.FrameEcho == lastEcho || ml.VTotal == 0 {
		return 0, false
	}
	vCount1 := (uint64(ack.FrameEcho-1) * uint64(ml.VTotal)) + uint64(ack.VCountEcho)
	vCount2 := (uint64(ack.FPGAFrame) * uint64(ml.VTotal)) + uint64(ack.FPGAVCount)
	if ml.Interlaced() {
		vCount1 >>= 1
		vCount2 >>= 1
	}
	diffLines := int64(vCount1) - int64(vCount2)
	diffLines /= 2 // upstream sender applies half the measured correction.
	correction := time.Duration(diffLines) * linePeriod
	if correction > fieldPeriod/2 {
		correction = fieldPeriod / 2
	}
	if correction < -fieldPeriod/2 {
		correction = -fieldPeriod / 2
	}
	return correction, true
}

// fieldClock schedules field ticks on an absolute timeline anchored at each
// slot's scheduled time, never at the goroutine's actual wake time. Anchoring
// at wake time lets timer latency accumulate as rate error and, when a tick
// ends without a fresh raster correction, stretches that tick by the whole
// send duration (~38 Hz with raw fields and no BLIT ACKs). Owned by the tick
// goroutine.
type fieldClock struct {
	period time.Duration
	slot   time.Time // scheduled time of the tick in progress
	next   time.Time // scheduled time of the next tick
}

func newFieldClock(start time.Time, period time.Duration) *fieldClock {
	return &fieldClock{period: period, slot: start, next: start.Add(period)}
}

// fired advances to the slot that just fired. A wake more than one period
// late rebases on now: the FPGA already repeated the missed fields, and
// catching up would burst several BLITs back-to-back.
func (c *fieldClock) fired(now time.Time) {
	c.slot = c.next
	if now.Sub(c.slot) > c.period {
		c.slot = now
	}
	c.next = c.slot.Add(c.period)
}

// correct applies a raster phase correction to the next tick. The latest
// correction within a slot wins; because the next slot is anchored at the
// corrected time, the phase shift persists.
func (c *fieldClock) correct(correction time.Duration) {
	c.next = c.slot.Add(c.period + correction)
}

// delay returns the wait from now until the next tick, clamped at zero.
func (c *fieldClock) delay(now time.Time) time.Duration {
	if d := c.next.Sub(now); d > 0 {
		return d
	}
	return 0
}

func resetTimer(timer *time.Timer, delay time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(delay)
}

// effectiveAudioConfig returns the session-level audio settings that should be
// advertised to the MiSTer and used for FFmpeg pipe reads. Sources with no
// audio stream are treated as video-only even when the global config requests
// audio, so the relay doesn't advertise PCM it can never send.
//
// On the DASH dual-input path (SpawnSpec.AudioInputURL non-empty) the probe
// only sees the video-only stream, so probe.AudioRate==0. The presence of a
// separately-resolved audio URL is the affirmative signal that audio exists,
// so we override the probe-zero check in that case.
func (p *Plane) effectiveAudioConfig() (rate, chans int) {
	if p.cfg.SuppressAudioOutput {
		return 0, 0
	}
	if p.cfg.AudioRate <= 0 || p.cfg.AudioChans <= 0 {
		return 0, 0
	}
	if p.cfg.SpawnSpec.AudioInputURL == "" {
		if probe := p.cfg.SpawnSpec.SourceProbe; probe != nil && probe.AudioRate <= 0 {
			return 0, 0
		}
	}
	return p.cfg.AudioRate, p.cfg.AudioChans
}

func (p *Plane) fieldBudgetThreshold() time.Duration {
	fieldPeriodMs := time.Duration(p.periodMsNumer) * time.Millisecond / time.Duration(p.periodMsDenom)
	return fieldPeriodMs * 84 / 100
}

// stampOSD draws the on-screen display into an outgoing bgr24 payload. The
// canvas height comes from the payload length so the same call covers an
// interlaced field (p.fieldScratch) and a progressive pool frame. Must run
// before sendField: delta-LZ4 history then records what was actually sent.
func (p *Plane) stampOSD(payload []byte, now time.Time) {
	if p.cfg.OSD == nil || p.cfg.BytesPerPixel != 3 || p.cfg.FieldWidth <= 0 {
		return
	}
	rows := len(payload) / (p.cfg.FieldWidth * 3)
	p.cfg.OSD.Draw(osd.Canvas{Pix: payload, Width: p.cfg.FieldWidth, Height: rows, Picture: p.cfg.OSDPicture}, now)
}

// sendField sends one BLIT_FIELD_VSYNC header + payload using session-
// lifetime scratch buffers (lz4Scratch for the compressed body, headerScratch
// for the header bytes). All allocations are amortized to NewPlane time.
// Applies congestion backoff before the header and records the payload size
// afterwards so the next call can honor the reference ~11 ms wait after any
// >500 KB blit.
//
// Compression policy: if the codec is LZ4 every field goes out as an LZ4 BLIT,
// even an incompressible one (as a slightly expanded block). INIT turned
// compression on, and from then on the Groovy core reads every
// BLIT_FIELD_VSYNC header as compressed: an 8-byte RAW header arms a
// compressed blit of size 0 and the RAW payload that follows is fed to the
// LZ4 decoder (groovy.cpp setBlit). With LZ4 disabled the RAW variant is
// emitted.
//
// Under NLC (design 2026-09-28 §5.2) every field is NLC-encoded and sent as
// a 12-byte compressed header plus the encoded bytes, even when larger than
// raw; a RAW, dup or delta header is never sent. If the encoder fails the
// field is skipped: nothing is sent, nlcEncodeErrors counts it and the tick
// loop still advances frameNum.
func (p *Plane) sendField(frame uint32, field uint8, raw []byte) fieldSendStats {
	fieldStart := time.Now()
	stats := fieldSendStats{rawBytes: len(raw)}

	opts := groovy.BlitOpts{Frame: frame, Field: field}
	payload := raw
	choice := fieldPayloadChoice{payload: raw}
	if p.codec == CodecLZ4 {
		t := time.Now()
		if choice = p.compressField(field, raw); choice.compressed {
			payload = choice.payload
			opts.Compressed = true
			opts.CompressedSize = uint32(len(payload))
			opts.Delta = choice.delta
			stats.compressedBytes = len(payload)
			stats.deltaSelected = choice.delta
			if choice.delta {
				p.deltaSelectedTotal++
			}
			if choice.expanded && !choice.delta {
				p.logLZ4Incompressible(len(raw), time.Now())
			}
		}
		stats.encode = time.Since(t)
	} else if p.codec == CodecNLC {
		t := time.Now()
		n, err := p.nlcEnc.EncodeInto(p.nlcScratch, raw)
		stats.encode = time.Since(t)
		if err != nil {
			p.noteNLCEncodeError(err, len(raw), time.Now())
			// Matching holdField's underrun hold: no header or payload
			// goes out this tick, so reset the congestion window the
			// same way.
			p.fieldSender.MarkBlitSent(0)
			stats.skipped = true
			stats.total = time.Since(fieldStart)
			return stats
		}
		payload = p.nlcScratch[:n]
		opts.Compressed = true
		opts.CompressedSize = uint32(n)
		stats.compressedBytes = n
	}
	stats.payloadBytes = len(payload)
	stats.payloadChunks = datagramChunks(len(payload))

	t := time.Now()
	p.fieldSender.WaitForCongestion()
	stats.congestion = time.Since(t)

	t = time.Now()
	header := groovy.BuildBlitHeaderInto(p.headerScratch, opts)
	if err := p.fieldSender.Send(header); err != nil {
		slog.Warn("blit header send", "err", err)
		stats.total = time.Since(fieldStart)
		return stats
	}
	p.wireBytes.Add(uint64(len(header)))
	stats.wireBytes += len(header)
	if err := p.fieldSender.SendPayload(payload); err != nil {
		slog.Warn("blit payload send", "err", err)
		p.handleTornPayload()
		stats.total = time.Since(fieldStart)
		return stats
	}
	p.wireBytes.Add(uint64(len(payload)))
	stats.wireBytes += len(payload)
	p.fieldSender.MarkBlitSent(len(payload))
	p.recordDeltaLZ4SendState(frame, field, choice)
	stats.send = time.Since(t)

	// Throttled budget-overrun warn. Threshold is 84% of the field
	// period: NTSC (16.683 ms) => 14.0 ms; PAL (20 ms) => 16.8 ms.
	// If sendField regularly hits this threshold the tick is
	// consistently late and lag will accumulate against the source.
	//
	// Unit dance: time.Duration is int64 nanoseconds. So
	//   time.Duration(periodMsNumer) * time.Millisecond
	// reads as "1001 ns × 1e6 = 1,001,000,000 ns = 1.001 s" for NTSC,
	// then `/ time.Duration(periodMsDenom)` divides by 60-as-ns and the
	// result is 16,683,333 ns = 16.683 ms — the correct field period.
	// The * 84 / 100 scaling stays in time.Duration throughout.
	stats.total = time.Since(fieldStart)
	budgetThreshold := p.fieldBudgetThreshold()
	if stats.total > budgetThreshold && time.Since(p.lastBudgetWarn) > time.Second {
		p.lastBudgetWarn = time.Now()
		attrs := []any{
			"threshold_ms", budgetThreshold.Milliseconds(),
			"total_ms", stats.total.Milliseconds(),
			"encode_ms", stats.encode.Milliseconds(),
			"congestion_ms", stats.congestion.Milliseconds(),
			"send_ms", stats.send.Milliseconds(),
			"raw_bytes", stats.rawBytes,
			"compressed_bytes", stats.compressedBytes,
			"codec", string(p.codec),
		}
		if p.deltaLZ4Enabled {
			deltaSavingsBytes := 0
			if choice.deltaLZ4OK {
				deltaSavingsBytes = choice.fullLZ4Bytes - choice.deltaLZ4Bytes
			}
			attrs = append(attrs,
				"delta_lz4_enabled", true,
				"delta_lz4_available", choice.deltaLZ4Available,
				"delta_lz4_ok", choice.deltaLZ4OK,
				"delta_lz4_selected", choice.delta,
				"delta_lz4_forced_full", choice.deltaForcedFull,
				"delta_lz4_backoff", choice.deltaBackoff,
				"delta_lz4_full_skipped", choice.fullSkipped,
				"delta_lz4_full_bytes", choice.fullLZ4Bytes,
				"delta_lz4_bytes", choice.deltaLZ4Bytes,
				"delta_lz4_chunks", datagramChunks(choice.deltaLZ4Bytes),
				"delta_lz4_savings_bytes", deltaSavingsBytes,
				"delta_lz4_threshold_pct", deltaLZ4WinNumerator)
		}
		if p.fieldDiagEnabled {
			diag := p.measureFieldDiagnostic(field, raw)
			attrs = append(attrs,
				"field_diag_enabled", true,
				"field_diag_current_payload_bytes", len(payload),
				"field_diag_current_payload_chunks", datagramChunks(len(payload)),
				"field_diag_delta_available", diag.available)
			if diag.available {
				deltaSavingsBytes := 0
				if diag.deltaLZ4OK {
					deltaSavingsBytes = len(payload) - diag.deltaLZ4Bytes
				}
				attrs = append(attrs,
					"field_diag_delta_lz4_ok", diag.deltaLZ4OK,
					"field_diag_delta_lz4_bytes", diag.deltaLZ4Bytes,
					"field_diag_delta_lz4_chunks", datagramChunks(diag.deltaLZ4Bytes),
					"field_diag_delta_lz4_ms", diag.deltaLZ4Elapsed.Milliseconds(),
					"field_diag_delta_savings_bytes", deltaSavingsBytes)
			}
		}
		slog.Warn("sendField exceeded 84% of field period", attrs...)
	}
	p.rememberSentFieldHistory(field, raw)
	return stats
}

type fieldPayloadChoice struct {
	payload           []byte
	compressed        bool // payload is LZ4 (full or delta); false = RAW
	expanded          bool // full LZ4 block no smaller than the raw field
	delta             bool
	fullLZ4Bytes      int // this field's full-LZ4 size, or the remembered one when fullSkipped
	fullSkipped       bool
	deltaLZ4Available bool
	deltaLZ4OK        bool
	deltaLZ4Bytes     int
	deltaForcedFull   bool
	deltaBackoff      bool // delta attempt skipped: it has been losing on this polarity
}

type fieldDiagnostic struct {
	available       bool
	deltaLZ4OK      bool
	deltaLZ4Bytes   int
	deltaLZ4Elapsed time.Duration
}

type fieldHistoryIdentity struct {
	bytes       int
	width       int
	height      int
	bytesPerPix int
	rgbMode     byte
	interlaced  bool
}

func shouldUseDeltaLZ4(fullBytes, deltaBytes int) bool {
	if fullBytes <= 0 || deltaBytes <= 0 {
		return false
	}
	return deltaBytes*deltaLZ4WinDenominator < fullBytes*deltaLZ4WinNumerator
}

// compressField picks the LZ4 payload for one field: full LZ4, or (delta-LZ4
// enabled, same-polarity history available, no forced resync due) delta LZ4
// when it is under 95% of the full size. The result is always compressed: an
// incompressible field yields an expanded full block (see sendField for why
// an LZ4 session can never fall back to RAW).
//
// Each compression costs ~1.5-2.5 ms per 720x240 field on a laptop and
// several times that on Atom-class hosts, so the policy only computes the
// likely winner per polarity:
//
//   - Delta losing (grain, noise, motion): after deltaBackoffAfterLosses
//     straight losses, skip delta attempts for deltaBackoffFields fields,
//     then re-probe once; another loss backs off again immediately.
//   - Delta winning (static or slow content): compress the delta first and
//     compare it with the polarity's last full-LZ4 size. If it still wins,
//     send it without compressing the full field. The periodic forced full
//     (deltaLZ4ForcedFullInterval) refreshes that remembered size.
//
// Either payload is always valid on the wire; a stale comparison can only
// pick the larger of the two until the next full compression.
func (p *Plane) compressField(field uint8, raw []byte) fieldPayloadChoice {
	slot := int(field & 1)
	choice := fieldPayloadChoice{payload: raw}

	eligible := p.deltaLZ4Enabled && p.hasFieldHistory(field, raw) &&
		len(p.fieldDeltaScratch) >= len(raw) && len(p.fieldDeltaLZ4Scratch) > 0
	if eligible {
		choice.deltaLZ4Available = true
		if p.shouldForceDeltaLZ4Full(field) {
			choice.deltaForcedFull = true
			eligible = false
		}
	}
	tryDelta := eligible
	if eligible && p.deltaBackoff[slot] > 0 {
		p.deltaBackoff[slot]--
		choice.deltaBackoff = true
		tryDelta = false
	}

	deltaDone := false
	if tryDelta && p.deltaLosses[slot] == 0 && p.lastFullLZ4Bytes[slot] > 0 {
		p.compressDeltaInto(&choice, slot, raw)
		deltaDone = true
		if choice.deltaLZ4OK && shouldUseDeltaLZ4(p.lastFullLZ4Bytes[slot], choice.deltaLZ4Bytes) {
			choice.payload = p.fieldDeltaLZ4Scratch[:choice.deltaLZ4Bytes]
			choice.compressed, choice.delta, choice.fullSkipped = true, true, true
			choice.fullLZ4Bytes = p.lastFullLZ4Bytes[slot]
			return choice
		}
	}

	p.fullLZ4Attempts++
	n := groovy.LZ4CompressBlockInto(&p.lz4Compressor, p.lz4Scratch, raw)
	p.lastFullLZ4Bytes[slot] = n
	choice.fullLZ4Bytes = n
	choice.payload = p.lz4Scratch[:n]
	choice.compressed = true
	choice.expanded = n >= len(raw)

	if tryDelta && !deltaDone {
		p.compressDeltaInto(&choice, slot, raw)
		deltaDone = true
	}
	if !deltaDone {
		return choice
	}
	if choice.deltaLZ4OK && shouldUseDeltaLZ4(n, choice.deltaLZ4Bytes) {
		choice.payload = p.fieldDeltaLZ4Scratch[:choice.deltaLZ4Bytes]
		choice.delta = true
		p.deltaLosses[slot] = 0
		return choice
	}
	p.deltaLosses[slot]++
	if p.deltaLosses[slot] >= deltaBackoffAfterLosses {
		p.deltaBackoff[slot] = deltaBackoffFields
	}
	return choice
}

// compressDeltaInto computes the byte-wrap delta against the polarity's
// history and LZ4-compresses it into fieldDeltaLZ4Scratch.
func (p *Plane) compressDeltaInto(choice *fieldPayloadChoice, slot int, raw []byte) {
	p.deltaLZ4Attempts++
	delta := p.fieldDeltaScratch[:len(raw)]
	writeFieldSubDeltaInto(delta, raw, p.fieldPrev[slot])
	choice.deltaLZ4Bytes, choice.deltaLZ4OK = groovy.LZ4CompressInto(&p.fieldDeltaLZ4, p.fieldDeltaLZ4Scratch, delta)
}

func (p *Plane) shouldForceDeltaLZ4Full(field uint8) bool {
	if deltaLZ4ForcedFullInterval <= 0 {
		return false
	}
	slot := int(field & 1)
	return p.deltaFieldsSinceFull[slot] >= deltaLZ4ForcedFullInterval-1
}

func (p *Plane) recordDeltaLZ4SendState(frame uint32, field uint8, choice fieldPayloadChoice) {
	if !p.deltaLZ4Enabled {
		return
	}
	slot := int(field & 1)
	if choice.delta {
		p.deltaFieldsSinceFull[slot]++
		return
	}
	p.deltaFieldsSinceFull[slot] = 0
	if choice.deltaForcedFull {
		slog.Debug("delta-LZ4 forced full resync",
			"frame", frame,
			"field", field,
			"interval", deltaLZ4ForcedFullInterval)
	}
}

func (p *Plane) currentFieldHistoryIdentity(raw []byte) fieldHistoryIdentity {
	return fieldHistoryIdentity{
		bytes:       len(raw),
		width:       p.cfg.FieldWidth,
		height:      p.cfg.FieldHeight,
		bytesPerPix: p.cfg.BytesPerPixel,
		rgbMode:     p.cfg.RGBMode,
		interlaced:  p.cfg.Modeline.Interlaced(),
	}
}

func (p *Plane) hasFieldHistory(field uint8, raw []byte) bool {
	slot := int(field & 1)
	if !p.fieldPrevValid[slot] || len(p.fieldPrev[slot]) != len(raw) ||
		p.fieldPrevID[slot] != p.currentFieldHistoryIdentity(raw) {
		p.invalidateFieldHistory(field)
		return false
	}
	return true
}

func (p *Plane) invalidateFieldHistory(field uint8) {
	slot := int(field & 1)
	p.fieldPrevValid[slot] = false
	p.fieldPrevID[slot] = fieldHistoryIdentity{}
}

// handleTornPayload records a payload stream aborted mid-send (BLIT field or
// AUDIO PCM). The receiver is now short of the announced byte count, so its
// framebuffer content — and, once framing slips, anything it decodes until
// it realigns — is unknown. Invalidate BOTH delta-history slots so the next
// field of each polarity goes out as a full payload; a delta against
// sender-side history would compound the corruption until the periodic
// forced-full resync. Called from the tick goroutine only (same ownership
// discipline as the history slots it touches).
func (p *Plane) handleTornPayload() {
	p.tornPayloadSends.Add(1)
	p.invalidateFieldHistory(0)
	p.invalidateFieldHistory(1)
}

// deltaResyncMinTicks rate-limits echo-gap resyncs to one per ~0.5 s. If the
// receiver ever coalesced ACKs, every echo would look like a gap; the limit
// caps the cost at two full fields per window instead of disabling delta.
const deltaResyncMinTicks = 30

// resyncDeltaHistory forces the next field of each polarity out as a full
// payload because the receiver's framebuffer may no longer match the
// sender's delta history. Counts once per event: a run of calls with no
// field sent in between is one resync. Tick-goroutine only.
func (p *Plane) resyncDeltaHistory() {
	if !p.deltaLZ4Enabled || (!p.fieldPrevValid[0] && !p.fieldPrevValid[1]) {
		return
	}
	p.invalidateFieldHistory(0)
	p.invalidateFieldHistory(1)
	p.deltaResyncs++
}

// noteEchoAdvance feeds an echo-advancing ACK to the delta-resync policy.
// The MiSTer ACKs every BLIT, so an echo that skips a frame or moves
// backwards means a BLIT or its ACK was lost; a lost BLIT leaves the
// receiver out of step with the delta history until the next full field.
// prev == 0 is the session's first echo. frame is the current tick's frame
// counter, used for rate limiting.
func (p *Plane) noteEchoAdvance(prev, cur, frame uint32) {
	if !p.deltaLZ4Enabled || prev == 0 || cur == prev+1 {
		return
	}
	if p.echoResyncArmed && frame-p.lastEchoResyncFrame < deltaResyncMinTicks {
		return
	}
	p.echoResyncArmed, p.lastEchoResyncFrame = true, frame
	p.resyncDeltaHistory()
}

func (p *Plane) rememberFieldHistory(field uint8, raw []byte) {
	slot := int(field & 1)
	prev := p.fieldPrev[slot]
	if len(prev) != len(raw) {
		p.invalidateFieldHistory(field)
		return
	}
	copy(prev, raw)
	p.fieldPrevID[slot] = p.currentFieldHistoryIdentity(raw)
	p.fieldPrevValid[slot] = true
}

func (p *Plane) measureFieldDiagnostic(field uint8, raw []byte) fieldDiagnostic {
	slot := int(field & 1)
	if !p.hasFieldHistory(field, raw) ||
		len(p.fieldDeltaScratch) < len(raw) || len(p.fieldDeltaLZ4Scratch) == 0 {
		return fieldDiagnostic{}
	}

	t := time.Now()
	delta := p.fieldDeltaScratch[:len(raw)]
	writeFieldSubDeltaInto(delta, raw, p.fieldPrev[slot])
	n, ok := groovy.LZ4CompressInto(&p.fieldDeltaLZ4, p.fieldDeltaLZ4Scratch, delta)
	return fieldDiagnostic{
		available:       true,
		deltaLZ4OK:      ok,
		deltaLZ4Bytes:   n,
		deltaLZ4Elapsed: time.Since(t),
	}
}

// writeFieldSubDeltaInto writes the per-byte mod-256 difference
// current-previous into dst, eight bytes per step (SWAR): setting each
// minuend byte's high bit and clearing each subtrahend byte's high bit
// keeps a byte from ever borrowing from its neighbour, and the XOR term
// restores the true high bit (Hacker's Delight 2-18). Runs on every
// delta-LZ4 attempt over the full 518 KB field.
func writeFieldSubDeltaInto(dst, current, previous []byte) {
	const hi = 0x8080808080808080
	n := len(current)
	dst, previous = dst[:n], previous[:n]
	i := 0
	for ; i+8 <= n; i += 8 {
		a := binary.LittleEndian.Uint64(current[i:])
		b := binary.LittleEndian.Uint64(previous[i:])
		binary.LittleEndian.PutUint64(dst[i:], ((a|hi)-(b&^hi))^((a^^b)&hi))
	}
	for ; i < n; i++ {
		dst[i] = current[i] - previous[i]
	}
}

func (p *Plane) rememberFieldDiagnostic(field uint8, raw []byte) {
	if !p.fieldDiagEnabled {
		return
	}
	p.rememberFieldHistory(field, raw)
}

func (p *Plane) rememberSentFieldHistory(field uint8, raw []byte) {
	if p.deltaLZ4Enabled {
		p.rememberFieldHistory(field, raw)
		return
	}
	p.rememberFieldDiagnostic(field, raw)
}

func datagramChunks(n int) int {
	if n <= 0 {
		return 0
	}
	return (n + groovy.MaxDatagram - 1) / groovy.MaxDatagram
}

func (p *Plane) logLZ4Incompressible(size int, now time.Time) {
	if !p.lastLZ4FallbackDebug.IsZero() && now.Sub(p.lastLZ4FallbackDebug) < lz4FallbackDebugInterval {
		p.lz4FallbackDebugSuppressed++
		return
	}

	attrs := []any{"size", size}
	if p.lz4FallbackDebugSuppressed > 0 {
		attrs = append(attrs, "suppressed_fields", p.lz4FallbackDebugSuppressed)
		p.lz4FallbackDebugSuppressed = 0
	}
	slog.Debug("lz4 incompressible field; sending expanded LZ4 block", attrs...)
	p.lastLZ4FallbackDebug = now
}

// noteNLCEncodeError counts an NLC encoder failure and logs it at most once
// per second. Tick-goroutine only.
func (p *Plane) noteNLCEncodeError(err error, rawBytes int, now time.Time) {
	total := p.nlcEncodeErrors.Add(1)
	if !p.lastNLCErrorLog.IsZero() && now.Sub(p.lastNLCErrorLog) < time.Second {
		return
	}
	p.lastNLCErrorLog = now
	slog.Warn("nlc encode failed; field skipped",
		"err", err,
		"raw_bytes", rawBytes,
		"nlc_encode_errors_total", total)
}

// holdField holds the raster on an underrun tick. The caller has already
// advanced frameNum, so the next real field still carries a newer frame
// number than anything the FPGA has; meanwhile the FPGA re-scans its last
// field. MarkBlitSent(0) resets the congestion window so the next real field
// isn't delayed.
//
// Only a codec with a header-only duplicate sends anything. The RAW codec
// has one: a 9-byte dup header. Any compressed codec (LZ4 or NLC) has none —
// the Groovy core honours the dup flag only while INIT has compression off
// and otherwise arms a compressed blit of size 0, which trips its
// lost-packet abort on the next datagram (groovy.cpp setBlit and
// CMD_BLIT_FIELD_VSYNC, psakhis 109908c and verbst e60f52a). There the hold
// sends nothing: to the core a silent tick is indistinguishable from a
// dropped blit, which it already rides out by scanning the last field.
//
// With delta-LZ4 on, a hold run also forces a full-field resync. A silent
// tick leaves the receiver's buffers untouched, but the next ACK echo skips
// a frame and noteEchoAdvance would resync anyway; doing it here keeps the
// count deterministic. Underruns are rare and cost two full fields.
func (p *Plane) holdField(frame uint32, field uint8) {
	p.resyncDeltaHistory()
	if p.codec != CodecRaw {
		p.fieldSender.MarkBlitSent(0)
		return
	}
	opts := groovy.BlitOpts{Frame: frame, Field: field, Duplicate: true}
	header := groovy.BuildBlitHeaderInto(p.headerScratch, opts)
	if err := p.fieldSender.Send(header); err != nil {
		slog.Warn("duplicate blit header send", "err", err)
		return
	}
	p.wireBytes.Add(uint64(len(header)))
	p.fieldSender.MarkBlitSent(0) // no payload, no congestion hit
}

// sendAudio emits the 3-byte AUDIO header then the PCM payload. The wire
// soundSize field is uint16, so anything larger than 65535 bytes must be
// truncated. Typical chunk is ~3.2 KB so truncation is purely defensive.
func (p *Plane) sendAudio(pcm []byte) {
	const maxSoundSize = int(^uint16(0)) // 65535
	if len(pcm) > maxSoundSize {
		pcm = pcm[:maxSoundSize]
	}
	if c := p.audioDSP.Load(); c != nil && (p.audioDSPProc.Active() || !c.Transparent) {
		p.audioDSPProc.Process(pcm, c, int(p.outputVolume.Load()))
	} else {
		scalePCMVolumeInPlace(pcm, int(p.outputVolume.Load()))
	}
	audioHeader := groovy.BuildAudioHeader(uint16(len(pcm)))
	if err := p.fieldSender.Send(audioHeader); err != nil {
		slog.Warn("audio header send", "err", err)
		return
	}
	p.wireBytes.Add(uint64(len(audioHeader)))
	if err := p.fieldSender.SendPayload(pcm); err != nil {
		slog.Warn("audio payload send", "err", err)
		p.handleTornPayload()
		return
	}
	p.wireBytes.Add(uint64(len(pcm)))
}

func clampOutputVolume(volume int) int {
	if volume < 0 {
		return 0
	}
	if volume > 100 {
		return 100
	}
	return volume
}

func scalePCMVolumeInPlace(pcm []byte, volume int) {
	volume = clampOutputVolume(volume)
	if volume >= 100 || len(pcm) == 0 {
		return
	}
	if volume <= 0 {
		for i := range pcm {
			pcm[i] = 0
		}
		return
	}
	for i := 0; i+1 < len(pcm); i += bytesPerSample {
		sample := int32(int16(binary.LittleEndian.Uint16(pcm[i : i+bytesPerSample])))
		scaled := sample * int32(volume) / 100
		binary.LittleEndian.PutUint16(pcm[i:i+bytesPerSample], uint16(int16(scaled)))
	}
}

// prebuffer blocks until videoCh has accumulated `target` frames or a
// terminal condition fires. While waiting it concurrently drains audioCh
// into a local slice — without that drain, ffmpeg's audio-output pipe
// would fill (the audio reader's channel is audioChCap, ~800 ms of audio)
// and the muxer would backpressure both outputs, preventing the video
// prebuffer from ever filling. Index-pairing in the tick loop's slice-
// first pull keeps audio aligned with video because both streams arrive
// from ffmpeg in PTS order.
//
// Returns the captured frames/chunks plus an exitReason:
//   - "" — target hit, or the source ended after fewer frames (a very
//     short clip); caller should start the tick loop with these
//     prebuffers.
//   - "context_cancelled" — ctx cancelled mid-wait; caller MUST return
//     ctx.Err() and release the captured frames to the pool.
//   - "ffmpeg_exit" — ffmpeg exited without producing a frame; caller
//     MUST return a startup error.
//   - "video_pipe_eof" — videoCh closed without a frame; same as
//     ffmpeg_exit.
//   - "timeout" — hard timeout fired with partial buffer; caller
//     proceeds to the tick loop, which will holdField until ffmpeg
//     catches up. The captured frames (if any) still feed the loop.
//
// audioCh may be nil (the production state when audio is disabled). Go's
// nil-channel semantics mean the corresponding select case is never
// selected — the prebuffer simply ignores audio in that case.
func (p *Plane) prebuffer(
	ctx context.Context,
	procDone <-chan struct{},
	videoCh <-chan *FrameBuf,
	audioCh <-chan []byte,
	acks <-chan groovy.ACK,
	onACK func(groovy.ACK),
	target int,
	timeout time.Duration,
) (video []*FrameBuf, audio [][]byte, exitReason string) {
	if target <= 0 {
		return nil, nil, ""
	}
	video = make([]*FrameBuf, 0, target)
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	start := time.Now()
	eofReason := "video_pipe_eof"
	var exitGrace <-chan time.Time
	for len(video) < target {
		select {
		case <-ctx.Done():
			return video, audio, "context_cancelled"
		case <-procDone:
			// A clip shorter than the target can already be over. Its frames
			// are still on their way from the pipe, so wait for videoCh to
			// close rather than discarding them.
			procDone = nil
			eofReason = "ffmpeg_exit"
			graceTimer := time.NewTimer(sourceExitGrace)
			defer graceTimer.Stop()
			exitGrace = graceTimer.C
		case <-exitGrace:
			if len(video) > 0 {
				return video, audio, ""
			}
			return video, audio, eofReason
		case <-deadline.C:
			slog.Warn("prebuffer timeout; starting tick loop with partial buffer",
				"got", len(video), "want", target,
				"audio_chunks", len(audio),
				"wait_ms", time.Since(start).Milliseconds())
			return video, audio, "timeout"
		case fb, ok := <-videoCh:
			if !ok {
				if len(video) > 0 {
					return video, audio, ""
				}
				return video, audio, eofReason
			}
			video = append(video, fb)
		case pcm, ok := <-audioCh:
			if !ok {
				audioCh = nil // a closed channel would spin this select
			} else if len(pcm) > 0 {
				audio = append(audio, pcm)
			}
		case a := <-acks:
			// SWITCHRES (GroovyNLC) and keepalive ACKs arrive here; draining
			// keeps ackCh from filling (design §3.4). A nil acks never fires.
			if onACK != nil {
				onACK(a)
			}
		}
	}
	slog.Debug("prebuffer complete",
		"video_frames", len(video),
		"audio_chunks", len(audio),
		"wait_ms", time.Since(start).Milliseconds())
	return video, audio, ""
}

// pullVideoFrame returns the next video frame, sourced from the
// prebuffer slice first then from the channel. Mirrors the existing
// `select { case <-videoCh: default }` non-blocking semantics so the
// tick loop never stalls on a missing frame.
//
// Return modes:
//   - fb!=nil, ok=true, closed=false: real frame; caller must Put it.
//   - fb=nil, ok=false, closed=false: underrun (channel empty);
//     caller should holdField.
//   - fb=nil, ok=false, closed=true: videoCh closed; caller must
//     exit Run.
func pullVideoFrame(prebuf *[]*FrameBuf, ch <-chan *FrameBuf) (fb *FrameBuf, ok, closed bool) {
	if len(*prebuf) > 0 {
		fb = (*prebuf)[0]
		*prebuf = (*prebuf)[1:]
		return fb, true, false
	}
	select {
	case f, open := <-ch:
		if !open {
			return nil, false, true
		}
		return f, true, false
	default:
		return nil, false, false
	}
}

// pullAudioChunk returns the next audio chunk, sourced from the
// prebuffer slice first then from the channel. Returns nil if neither
// has data — caller treats nil as "no audio this tick" (the FPGA's
// audio FIFO holds enough margin that an occasional skip is inaudible).
// Honors a nil channel argument — production passes nil when audio is
// disabled.
func pullAudioChunk(prebuf *[][]byte, ch <-chan []byte) []byte {
	if len(*prebuf) > 0 {
		chunk := (*prebuf)[0]
		*prebuf = (*prebuf)[1:]
		return chunk
	}
	if ch == nil {
		return nil
	}
	select {
	case pcm, ok := <-ch:
		if ok {
			return pcm
		}
		return nil
	default:
		return nil
	}
}

// envPrebufferFields returns the configured number of video frames to
// accumulate before the field tick starts. Tunable via
// GROOVY_PREBUFFER_FIELDS; clamped to [0, max] where max is the video
// channel capacity so the prebuffer can never wait for frames the
// channel cannot hold. n=0 disables the prebuffer entirely (operator
// escape hatch for diagnostics).
func envPrebufferFields(max int) int {
	n := defaultPrebufferFields
	fromEnv := false
	if v := os.Getenv("GROOVY_PREBUFFER_FIELDS"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed >= 0 {
			n = parsed
			fromEnv = true
		} else {
			slog.Warn("invalid GROOVY_PREBUFFER_FIELDS; using default",
				"value", v, "default", defaultPrebufferFields)
		}
	}
	if n > max {
		// Only operator input warrants a warning; the built-in default
		// clamping against a small queue is not actionable.
		if fromEnv {
			slog.Warn("GROOVY_PREBUFFER_FIELDS clamped to video queue capacity",
				"requested", n, "max", max)
		}
		n = max
	}
	return n
}

func defaultAudioDelayFieldsFor(ml groovy.Modeline) int {
	period := fieldPeriodFromModeline(ml)
	if period <= 0 {
		period = time.Second * 1001 / 60000
	}
	fields := int((defaultAudioDelay + period/2) / period)
	if fields < 0 {
		return 0
	}
	if fields > maxAudioDelayFields {
		return maxAudioDelayFields
	}
	return fields
}

func envAudioDelayFields(ml groovy.Modeline) int {
	n := defaultAudioDelayFieldsFor(ml)
	if v := os.Getenv("GROOVY_AUDIO_DELAY_FIELDS"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err == nil && parsed >= 0 && parsed <= maxAudioDelayFields {
			return parsed
		}
		attrs := []any{"value", v, "default", n, "max", maxAudioDelayFields}
		if err != nil {
			attrs = append(attrs, "err", err)
		}
		slog.Warn("invalid GROOVY_AUDIO_DELAY_FIELDS; using default", attrs...)
	}
	return n
}

// envPrebufferTimeout returns the maximum wall-clock time prebuffer
// will wait. Tunable via GROOVY_PREBUFFER_TIMEOUT_MS. On timeout the
// tick loop starts with whatever frames were captured and the existing
// underrun→holdField path takes over.
func envPrebufferTimeout() time.Duration {
	ms := defaultPrebufferTimeoutMs
	if v := os.Getenv("GROOVY_PREBUFFER_TIMEOUT_MS"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			ms = parsed
		} else {
			slog.Warn("invalid GROOVY_PREBUFFER_TIMEOUT_MS; using default",
				"value", v, "default", defaultPrebufferTimeoutMs)
		}
	}
	return time.Duration(ms) * time.Millisecond
}

func envFieldDiagnostics() bool {
	v := os.Getenv(fieldDiagEnv)
	if v == "" {
		return false
	}
	enabled, err := strconv.ParseBool(v)
	if err != nil {
		slog.Warn("invalid GROOVY_FIELD_DIAG; diagnostics disabled",
			"value", v)
		return false
	}
	if enabled {
		slog.Info("field diagnostics enabled",
			"env", fieldDiagEnv)
	}
	return enabled
}

func resolveDeltaLZ4Enabled(configEnabled bool) bool {
	if envEnabled, ok := envDeltaLZ4Override(); ok {
		return envEnabled
	}
	return configEnabled
}

func envDeltaLZ4() bool {
	enabled, _ := envDeltaLZ4Override()
	return enabled
}

func envDeltaLZ4Override() (bool, bool) {
	v := os.Getenv(deltaLZ4Env)
	if v == "" {
		return false, false
	}
	switch strings.ToLower(v) {
	case "1", "true", "t", "yes", "y", "on":
		return true, true
	case "0", "false", "f", "no", "n", "off":
		return false, true
	default:
		slog.Warn("invalid GROOVY_DELTA_LZ4; delta-LZ4 disabled",
			"value", v)
		return false, true
	}
}

// rateCodeForHz maps the integer audio rate to the wire enum for INIT byte[2].
// Returns AudioRateOff for any unsupported rate — callers should validate
// config upstream so this default does not silently disable audio.
func rateCodeForHz(hz int) byte {
	switch hz {
	case groovy.AudioSampleRate22050:
		return groovy.AudioRate22050
	case groovy.AudioSampleRate44100:
		return groovy.AudioRate44100
	case groovy.AudioSampleRate48000:
		return groovy.AudioRate48000
	}
	return groovy.AudioRateOff
}
