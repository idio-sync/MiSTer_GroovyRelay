// Package core is the adapter-agnostic control-plane root. It owns the
// session state machine and the FFmpeg → Groovy data-plane lifecycle.
// Adapters (Plex, URL-input, Jellyfin, ...) live under internal/adapters/
// and translate protocol-specific requests into core.SessionRequest before
// calling Manager.StartSession. Per spec §4.5, core imports no adapter
// package and no SourceAdapter interface is defined in v1/v2.
package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/artworkcache"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/config"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/dataplane"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/dataplane/audiodsp"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/eventlog"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/ffmpeg"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy/nlc"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovynet"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/osd"
)

// removeSubtitleFile deletes the file at path if path is non-empty.
// Errors (including "file not found") are logged at debug and otherwise
// ignored — the bridge cannot block session teardown on subtitle-file
// cleanup, and a missing file just means a parallel cleanup already ran.
func removeSubtitleFile(path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		slog.Debug("subtitle file cleanup", "path", path, "err", err)
	}
}

func notifySessionStop(fn func(string), reason string) {
	if fn == nil {
		return
	}
	go fn(reason)
}

// redactURL returns rawURL with any auth-token query parameters replaced by
// "REDACTED". Adapters thread credentials through stream URLs via well-known
// param names: Jellyfin uses api_key=, Plex uses X-Plex-Token=, and a few
// other servers honour a generic token=. AUX proxy URLs use aux_token=.
// This helper lets log sites write
// StreamURL without leaking the secret to operator logs.
//
// Returns rawURL unchanged if it is empty, not parseable, or carries no
// known token param. The redaction is case-insensitive.
func redactURL(rawURL string) string {
	if rawURL == "" {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	changed := false
	for k := range q {
		switch strings.ToLower(k) {
		case "api_key", "x-plex-token", "token", "aux_token":
			q.Set(k, "REDACTED")
			changed = true
		}
	}
	if !changed {
		return rawURL
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// Manager is the adapter-agnostic session orchestrator. One Manager per
// process; all adapters share it. Thread-safe.
type Manager struct {
	bridge config.BridgeConfig
	sender *groovynet.Sender
	fsm    *StateMachine

	ffmpegResolver  BinaryResolver
	ffprobeResolver BinaryResolver

	mu             sync.Mutex
	cancelFn       context.CancelFunc
	plane          planeRunner // nil when idle
	active         *activeSession
	nextGeneration uint64

	// held is a plane holding the paused frame on the CRT. It is never
	// m.plane: a paused session still has no plane, so status, scopes and
	// exit handling treat it as stopped. See holdPausedFrameLocked.
	held *heldPlane

	// audioDSPRuntime is the currently auditioned tone/EQ params (committed
	// or preview). audioDSPPersisted is true when runtime == m.bridge.Audio.DSP.
	audioDSPRuntime   config.AudioDSP
	audioDSPPersisted bool
	outputMuted       bool

	// lastFailure is why the last session died, until another is asked for.
	lastFailure SessionFailure

	eventLog *eventlog.Log // nilable; nil disables event emission

	// osd is the on-screen display shared by every plane. Nil disables it
	// (osd.Display methods are nil-safe). now is its clock; tests freeze it.
	osd *osd.Display
	now func() time.Time
}

type planeRunner interface {
	Run(context.Context) error
	Done() <-chan struct{}
	Position() time.Duration
	SetFieldOrder(string) error
	SetOutputVolume(int) error
	SetAudioDSP(audiodsp.Params) error
	BlitsTotal() uint64
	FramesTotal() uint64
	Underruns() uint64
	WireBytes() uint64
	LastACKAge() time.Duration
	LinkHealth() dataplane.LinkHealth
	AudioScopes() *dataplane.AudioScopeSnapshot
	Core() groovy.Core
	EffectiveCodec() dataplane.Codec
}

var newPlane = func(cfg dataplane.PlaneConfig) planeRunner {
	return dataplane.NewPlane(cfg)
}

// stillHolder is the part of *dataplane.Plane behind pause hold. It is
// optional so test planes that lack it keep the plain pause path.
type stillHolder interface {
	HoldStill(maxHold time.Duration) bool
	SkipCloseOnCancel()
	SetFieldOrder(string) error
}

// heldPlane is a paused session's plane, kept running to hold its last
// frame on the CRT until resume, seek, stop or the hold limit.
type heldPlane struct {
	plane  planeRunner
	holder stillHolder
	cancel context.CancelFunc
}

// BinaryResolver is the manager's narrow view of an external binary resolver.
type BinaryResolver interface {
	Resolve() (string, error)
}

// ManagerOption customizes Manager construction without forcing tests to wire
// production resolver objects.
type ManagerOption func(*Manager)

// WithBinaryResolvers wires ffmpeg/ffprobe resolution for native sidecars.
func WithBinaryResolvers(ffmpegResolver, ffprobeResolver BinaryResolver) ManagerOption {
	return func(m *Manager) {
		m.ffmpegResolver = ffmpegResolver
		m.ffprobeResolver = ffprobeResolver
	}
}

// WithEventLog wires the event-log ring buffer for cast lifecycle
// emissions. Nil disables emission; tests that don't care about
// events can omit this option.
func WithEventLog(log *eventlog.Log) ManagerOption {
	return func(m *Manager) {
		m.eventLog = log
	}
}

// WithOSD wires the on-screen display. The Manager hands it to every plane
// it builds and announces volume, mute, cast start, resume and seek on it.
// Its options always follow bridge.osd (NewManager, UpdateBridge).
func WithOSD(d *osd.Display) ManagerOption {
	return func(m *Manager) {
		m.osd = d
	}
}

// emit appends to the eventlog if one is wired. Safe to call when
// eventLog is nil.
func (m *Manager) emit(sev eventlog.Severity, msg string) {
	if m.eventLog == nil {
		return
	}
	m.eventLog.Append(eventlog.Entry{
		Time:     time.Now(),
		Severity: sev,
		Source:   "core",
		Message:  msg,
	})
}

// makeOnInitCallback constructs the dataplane.PlaneConfig.OnInit closure
// for a new session, capturing adapterRef and modelineName at call time
// (i.e. while m.mu is held in startPlaneLocked). The returned closure
// fires from the Plane.Run goroutine without holding m.mu, so it must NOT
// read any m.bridge fields at fire time — that would race with concurrent
// UpdateBridge calls. See PR2 code review concern #1.
func (m *Manager) makeOnInitCallback(adapterRef, modelineName string) func(error) {
	return func(err error) {
		if err != nil {
			m.emit(eventlog.SeverityErr, fmt.Sprintf("init-failed: %v", err))
			return
		}
		m.emit(eventlog.SeverityInfo, fmt.Sprintf("cast-started %s · %s",
			adapterRef, modelineName))
	}
}

// activeSession is the manager's private per-session context. Adapter-
// specific state (subscribers, media keys, etc.) stays in the adapter.
type activeSession struct {
	req            SessionRequest
	startedAt      time.Time
	generation     uint64
	baseOffsetMs   int           // offset the plane was spawned with
	pausedPosition time.Duration // snapshot from plane at Pause
	duration       time.Duration
	meter          MeterHomeView
}

var errAdapterRefChanged = errors.New("adapter ref changed")

type sessionGuard struct {
	ref            string
	generation     uint64
	fullSessionKey bool
}

func adapterRefGuard(ref string) sessionGuard {
	return sessionGuard{ref: ref}
}

func fullSessionGuard(ref string, generation uint64) sessionGuard {
	return sessionGuard{ref: ref, generation: generation, fullSessionKey: true}
}

func (g sessionGuard) enabled() bool {
	return g.ref != "" || g.fullSessionKey
}

func (m *Manager) allocateGenerationLocked() uint64 {
	m.nextGeneration++
	if m.nextGeneration == 0 {
		m.nextGeneration = 1
	}
	return m.nextGeneration
}

func (m *Manager) sessionMatchesLocked(ref string, generation uint64) bool {
	return ref != "" &&
		generation != 0 &&
		m.active != nil &&
		m.active.req.AdapterRef == ref &&
		m.active.generation == generation
}

func (m *Manager) sessionGuardMatchesLocked(g sessionGuard) bool {
	if !g.enabled() {
		return true
	}
	if g.fullSessionKey {
		return m.sessionMatchesLocked(g.ref, g.generation)
	}
	return g.ref != "" && m.active != nil && m.active.req.AdapterRef == g.ref
}

func (m *Manager) startGuardMatchesLocked(guard sessionGuard, requireIdle bool) bool {
	if requireIdle {
		return m.active == nil
	}
	return m.sessionGuardMatchesLocked(guard)
}

// NewManager constructs a Manager. The Sender must already be bound to the
// MiSTer's address; Manager does not own its lifecycle (the sender is shared
// across the process lifetime so its source UDP port remains stable).
func NewManager(bridge config.BridgeConfig, sender *groovynet.Sender, opts ...ManagerOption) *Manager {
	m := &Manager{bridge: bridge, sender: sender, fsm: New(), now: time.Now}
	m.audioDSPRuntime = bridge.Audio.DSP
	m.audioDSPPersisted = true
	for _, opt := range opts {
		opt(m)
	}
	m.osd.SetOptions(osdOptions(bridge.OSD))
	return m
}

func osdOptions(c config.OSDConfig) osd.Options {
	return osd.Options{Enabled: c.Enabled, Clock: c.Clock, Clock24h: c.Clock24h}
}

// osdPicture converts the on-raster part of the calibrated picture into the
// field coordinates the OSD draws in: interlaced fields carry every other
// raster line (PictureRect keeps Y and H even there).
func osdPicture(pic config.PictureRect, ml groovy.Modeline) osd.Rect {
	v := pic.Visible(int(ml.HActive), int(ml.VActive))
	if ml.Interlaced() {
		v.Y, v.H = v.Y/2, v.H/2
	}
	return osd.Rect(v)
}

func resolveBinary(r BinaryResolver, fallback string) (string, error) {
	if r == nil {
		return fallback, nil
	}
	return r.Resolve()
}

func (m *Manager) logPlaneExit(runErr error) {
	if runErr == nil || errors.Is(runErr, context.Canceled) {
		return
	}
	if errors.Is(runErr, dataplane.ErrPauseHoldExpired) {
		return // the plane already logged it; the session stays paused
	}
	if groovynet.IsInitACKTimeout(runErr) {
		slog.Warn(
			"MiSTer did not acknowledge INIT; it may be powered off, unreachable, or not listening on the configured port",
			"mister_host", m.bridge.MiSTer.Host,
			"mister_port", m.bridge.MiSTer.Port,
			"source_port", m.sender.SourcePort(),
			"err", runErr,
		)
		return
	}
	slog.Warn("data plane exited", "err", runErr)
}

// nlcPackFromConfig maps bridge.video.nlc_pack to the encoder's pack:
// "rice" is Rice, anything else is tiled (the safe default, design §1.4).
func nlcPackFromConfig(pack string) nlc.Pack {
	if pack == config.NLCPackRice {
		return nlc.PackRice
	}
	return nlc.PackTiled
}

func planeFailureReason(err error) FailureReason {
	switch {
	case groovynet.IsInitACKTimeout(err):
		return FailureMisterUnreachable
	case errors.Is(err, dataplane.ErrNoVideo):
		return FailureSourceUnplayable
	default:
		return FailurePlayback
	}
}

func (m *Manager) handlePlaneExit(plane planeRunner, runErr error) {
	m.logPlaneExit(runErr)

	var onStop func(string)
	var reason string
	var subtitlePath string

	m.mu.Lock()
	if m.plane != plane {
		m.mu.Unlock()
		return
	}
	// Keep the probed codec and core visible after the plane is gone (a
	// paused session has no plane). Without this, StatusHomeView falls back
	// to the provisional codec, which reads LZ4 for an NLC session.
	if m.active != nil {
		if codec := plane.EffectiveCodec(); codec != "" {
			m.active.meter.Pipeline.Codec = string(codec)
		}
		if core := plane.Core(); core != groovy.CoreUnknown {
			m.active.meter.Pipeline.MisterCore = core.String()
		}
	}
	m.plane = nil
	switch {
	case runErr == nil:
		_ = m.fsm.Transition(EvEOF)
		if m.active != nil {
			reason = "eof"
			onStop = m.active.req.OnStop
			subtitlePath = m.active.req.SubtitlePath
			m.active = nil
			m.cancelFn = nil
		}
	case errors.Is(runErr, context.Canceled):
		// Pause/Stop/preempt intentionally cancel the plane. Preserve
		// session ownership here; the caller that canceled owns final cleanup.
	default:
		_ = m.fsm.Transition(EvError)
		if m.active != nil {
			reason = "error"
			m.lastFailure = SessionFailure{
				Reason: planeFailureReason(runErr),
				Title:  m.active.req.Title,
				At:     m.now(),
			}
			onStop = m.active.req.OnStop
			subtitlePath = m.active.req.SubtitlePath
			m.active = nil
			m.cancelFn = nil
		}
	}
	m.mu.Unlock()

	removeSubtitleFile(subtitlePath)
	if reason != "" {
		notifySessionStop(onStop, reason)
	}
}

// probeInputFn / probeCropFn are the package-private indirections through
// which probeForStart calls into the ffmpeg package. Production sets them
// to ffmpeg.ProbeInput / ffmpeg.ProbeCrop; tests swap them with stubs that
// capture the arguments passed in (specifically the input URL and policy)
// without actually spawning ffprobe/ffmpeg. Mirrors the spawnProcess
// pattern in internal/dataplane/plane.go.
var (
	probeInputFn = func(ctx context.Context, ffprobePath string, input ffmpeg.ProbeInputSpec) (*ffmpeg.ProbeResult, error) {
		return ffmpeg.ProbeInput(ctx, ffprobePath, input)
	}
	probeCropFn = func(ctx context.Context, ffmpegPath string, spec ffmpeg.CropProbeSpec) (*ffmpeg.CropRect, error) {
		return ffmpeg.ProbeCrop(ctx, ffmpegPath, spec)
	}
	checkVisualizerFiltersFn = ffmpeg.CheckVisualizerFilters
)

func probeErrorIsLikelyUnreachable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"connection refused",
		"connection reset",
		"connection timed out",
		"could not resolve host",
		"dial tcp",
		"failed to resolve",
		"host not found",
		"http 4",
		"http 5",
		"http error 4",
		"http error 5",
		"i/o timeout",
		"network is unreachable",
		"no route to host",
		"no such host",
		"not found",
		"server returned 4",
		"server returned 5",
		"temporary failure in name resolution",
		"timed out",
		"tls handshake timeout",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func validateVisualizerRequest(req SessionRequest) error {
	if !req.Visualizer.Enabled {
		return nil
	}
	if NormalizeMediaKind(req.MediaKind) != MediaKindMusic {
		return fmt.Errorf("visualizer requires music media kind")
	}
	switch req.Visualizer.Mode {
	case VisualizerModeRetroAnalyzer,
		VisualizerModeOscilloscopeWave,
		VisualizerModeStereoScope,
		VisualizerModeVUCabinet,
		VisualizerModeSpectrumWaterfall,
		VisualizerModeRasterPulse,
		VisualizerModeCoverVU,
		VisualizerModeCoverSpectrum:
	default:
		return fmt.Errorf("unsupported visualizer mode %q", req.Visualizer.Mode)
	}
	if dir := req.Visualizer.LiveTextDir; dir != "" && !filepath.IsAbs(dir) {
		return fmt.Errorf("visualizer live text dir must be absolute, got %q", dir)
	}
	return nil
}

func validateSessionRequest(req SessionRequest) error {
	if req.Frames != nil {
		if req.StreamURL != "" || req.StreamProbeURL != "" || req.AudioStreamURL != "" ||
			req.AudioCapture.Enabled || req.Visualizer.Enabled {
			return fmt.Errorf("a frame-source session takes no media input")
		}
		return validateAspectModeOverride(req.AspectMode)
	}
	if err := validateVisualizerRequest(req); err != nil {
		return err
	}
	if hasAUXShape(req) {
		if err := validateSessionInputShape(req); err != nil {
			return err
		}
	}
	return validateAspectModeOverride(req.AspectMode)
}

func hasAUXShape(req SessionRequest) bool {
	return req.StreamProbeURL != "" || req.AudioCapture.Enabled || req.AudioOutputMode != AudioOutputDefault
}

func validateSessionInputShape(req SessionRequest) error {
	hasPrimaryStream := req.StreamURL != "" || req.StreamProbeURL != ""
	hasSecondaryStream := req.AudioStreamURL != ""
	hasCapture := req.AudioCapture.Enabled
	switch {
	case req.StreamProbeURL != "" && req.StreamURL == "":
		return fmt.Errorf("stream_probe_url requires stream_url")
	case (hasPrimaryStream || hasSecondaryStream) && hasCapture:
		return fmt.Errorf("exactly one media input may be set")
	case hasSecondaryStream && req.StreamURL == "":
		return fmt.Errorf("audio_stream_url requires stream_url")
	case !hasPrimaryStream && !hasCapture:
		return fmt.Errorf("stream_url or audio_capture is required")
	}
	if hasCapture {
		c := req.AudioCapture
		if strings.TrimSpace(c.Format) == "" {
			return fmt.Errorf("audio_capture.format is required")
		}
		if strings.TrimSpace(c.Device) == "" {
			return fmt.Errorf("audio_capture.device is required")
		}
		if c.SampleRate <= 0 {
			return fmt.Errorf("audio_capture.sample_rate must be positive")
		}
		if !isSupportedCaptureSampleRate(c.SampleRate) {
			return fmt.Errorf("audio_capture.sample_rate must be 22050, 44100, or 48000")
		}
		if c.Channels != 1 && c.Channels != 2 {
			return fmt.Errorf("audio_capture.channels must be 1 or 2")
		}
	}
	switch req.AudioOutputMode {
	case AudioOutputDefault, AudioOutputVisualOnly, AudioOutputMonitor:
		return nil
	default:
		return fmt.Errorf("audio_output_mode must be visual_only or monitor, got %q", req.AudioOutputMode)
	}
}

func isSupportedCaptureSampleRate(rate int) bool {
	switch rate {
	case groovy.AudioSampleRate22050, groovy.AudioSampleRate44100, groovy.AudioSampleRate48000:
		return true
	default:
		return false
	}
}

func validateAspectModeOverride(mode string) error {
	switch mode {
	case "", "letterbox", "zoom", "auto":
		return nil
	default:
		return fmt.Errorf("aspect_mode override must be letterbox, zoom, or auto, got %q", mode)
	}
}

func (m *Manager) effectiveAspectMode(req SessionRequest) (string, error) {
	if req.AspectMode != "" {
		if err := validateAspectModeOverride(req.AspectMode); err != nil {
			return "", err
		}
		return req.AspectMode, nil
	}
	return m.bridge.Video.AspectMode, nil
}

func coreVisualizerModeFromConfig(mode string) VisualizerMode {
	normalized := config.NormalizeVisualizerMode(mode)
	switch normalized {
	case config.VisualizerModeRetroAnalyzer:
		return VisualizerModeRetroAnalyzer
	case config.VisualizerModeOscilloscopeWave:
		return VisualizerModeOscilloscopeWave
	case config.VisualizerModeStereoScope:
		return VisualizerModeStereoScope
	case config.VisualizerModeVUCabinet:
		return VisualizerModeVUCabinet
	case config.VisualizerModeSpectrumWaterfall:
		return VisualizerModeSpectrumWaterfall
	case config.VisualizerModeRasterPulse:
		return VisualizerModeRasterPulse
	case config.VisualizerModeCoverVU:
		return VisualizerModeCoverVU
	case config.VisualizerModeCoverSpectrum:
		return VisualizerModeCoverSpectrum
	default:
		return VisualizerMode(normalized)
	}
}

func (m *Manager) normalizeVisualizerRequestLocked(req SessionRequest) SessionRequest {
	if !req.Visualizer.Enabled {
		return req
	}
	if m.active != nil && req.AdapterRef != "" && req.AdapterRef == m.active.req.AdapterRef {
		req.Visualizer.Mode = m.active.req.Visualizer.Mode
		return req
	}
	req.Visualizer.Mode = coreVisualizerModeFromConfig(m.bridge.Visualizer.Mode)
	return req
}

func ffmpegVisualizerMode(mode VisualizerMode) ffmpeg.VisualizerMode {
	switch mode {
	case VisualizerModeRetroAnalyzer:
		return ffmpeg.VisualizerModeRetroAnalyzer
	case VisualizerModeOscilloscopeWave:
		return ffmpeg.VisualizerModeOscilloscopeWave
	case VisualizerModeStereoScope:
		return ffmpeg.VisualizerModeStereoScope
	case VisualizerModeVUCabinet:
		return ffmpeg.VisualizerModeVUCabinet
	case VisualizerModeSpectrumWaterfall:
		return ffmpeg.VisualizerModeSpectrumWaterfall
	case VisualizerModeRasterPulse:
		return ffmpeg.VisualizerModeRasterPulse
	case VisualizerModeCoverVU:
		return ffmpeg.VisualizerModeCoverVU
	case VisualizerModeCoverSpectrum:
		return ffmpeg.VisualizerModeCoverSpectrum
	default:
		return ffmpeg.VisualizerMode(mode)
	}
}

func visualizerDuration(req SessionRequest, probe *ffmpeg.ProbeResult) time.Duration {
	if req.Visualizer.Enabled && req.Visualizer.Metadata.Duration > 0 {
		return req.Visualizer.Metadata.Duration
	}
	return probeDuration(probe)
}

func ffmpegVisualizerSpec(artworkRoot string, v VisualizerRequest) ffmpeg.VisualizerSpec {
	if !v.Enabled {
		return ffmpeg.VisualizerSpec{}
	}
	artworkPath := ""
	if v.Metadata.ArtworkPath != "" {
		if valid, ok := artworkcache.ValidatePath(artworkRoot, v.Metadata.ArtworkPath); ok {
			artworkPath = valid
		} else {
			slog.Warn("dropping invalid visualizer artwork path", "path", v.Metadata.ArtworkPath)
		}
	}
	return ffmpeg.VisualizerSpec{
		Enabled: true,
		Mode:    ffmpegVisualizerMode(v.Mode),
		Metadata: ffmpeg.VisualizerMetadata{
			Title:       v.Metadata.Title,
			Artist:      v.Metadata.Artist,
			Album:       v.Metadata.Album,
			Duration:    v.Metadata.Duration,
			ArtworkPath: artworkPath,
		},
		LiveTextDir: v.LiveTextDir,
	}
}

func ffmpegCaptureSpec(c AudioCaptureInput) ffmpeg.CaptureInputSpec {
	if !c.Enabled {
		return ffmpeg.CaptureInputSpec{}
	}
	return ffmpeg.CaptureInputSpec{
		Enabled:         true,
		Format:          c.Format,
		Device:          c.Device,
		SampleRate:      c.SampleRate,
		Channels:        c.Channels,
		ThreadQueueSize: c.ThreadQueueSize,
		AnalyzeDuration: c.AnalyzeDuration,
		ProbeSize:       c.ProbeSize,
	}
}

func effectiveSessionAudio(req SessionRequest, bridge config.AudioConfig, probe *ffmpeg.ProbeResult) (rate, chans int, suppress bool, normalizedProbe *ffmpeg.ProbeResult) {
	if req.AudioOutputMode == AudioOutputVisualOnly || req.Frames != nil {
		return 0, 0, true, probe
	}
	rate, chans = bridge.SampleRate, bridge.Channels
	if req.AudioCapture.Enabled {
		rate, chans = req.AudioCapture.SampleRate, req.AudioCapture.Channels
		if probe != nil && probe.AudioRate <= 0 {
			cp := *probe
			cp.AudioRate = rate
			probe = &cp
		}
	}
	return rate, chans, false, probe
}

func checkVisualizerFiltersForStart(ctx context.Context, ffmpegPath string, req SessionRequest) error {
	if !req.Visualizer.Enabled {
		return nil
	}
	return checkVisualizerFiltersFn(ctx, ffmpegPath, ffmpegVisualizerMode(req.Visualizer.Mode))
}

// probeForStart runs Probe and (conditionally) ProbeCrop with a bounded
// context so a stuck PMS cannot deadlock the control plane. Called by
// StartSession/Play/SeekTo BEFORE acquiring Manager.mu so the mutex is
// never held during network I/O.
func (m *Manager) probeForStart(req SessionRequest) (*ffmpeg.ProbeResult, *ffmpeg.CropRect, string, error) {
	if req.Frames != nil {
		return nil, nil, "", nil // Go-generated frames: nothing to probe, no ffmpeg
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	aspectMode, err := m.effectiveAspectMode(req)
	if err != nil {
		return nil, nil, "", err
	}
	ffmpegPath, err := resolveBinary(m.ffmpegResolver, "ffmpeg")
	if err != nil {
		return nil, nil, "", fmt.Errorf("resolve ffmpeg: %w", err)
	}
	ffprobePath, err := resolveBinary(m.ffprobeResolver, "ffprobe")
	if err != nil {
		return nil, nil, "", fmt.Errorf("resolve ffprobe: %w", err)
	}
	probeURL := req.StreamURL
	if req.StreamProbeURL != "" {
		probeURL = req.StreamProbeURL
	}
	filteredProbeHeaders := req.MediaInputPolicy.FilterHeaders(req.InputHeaders)
	probeCapture := ffmpegCaptureSpec(req.AudioCapture)
	if probeCapture.Enabled && req.AudioCapture.ProbeDevice != "" {
		probeCapture.Device = req.AudioCapture.ProbeDevice
	}
	probeInput := ffmpeg.ProbeInputSpec{
		URL:     probeURL,
		Headers: filteredProbeHeaders,
		Policy:  req.MediaInputPolicy,
		Capture: probeCapture,
	}
	// TEMP DEBUG (jellyfin probe-killed investigation): log the exact probe
	// URL and ffprobe wall-time so we can correlate against JF transcode
	// timing and decide whether a probesize cap is warranted. Remove once the
	// signal:killed root cause is confirmed.
	probeStart := time.Now()
	probe, err := probeInputFn(ctx, ffprobePath, probeInput)
	slog.Warn("core: probe timing",
		"url", artworkcache.RedactURL(probeURL),
		"elapsed", time.Since(probeStart).Round(time.Millisecond).String(),
		"err", err)
	if err != nil {
		wrapped := fmt.Errorf("probe source: %w", err)
		if probeErrorIsLikelyUnreachable(err) {
			// Join the underlying ffprobe error with ErrProbeUnreachable
			// only for likely source reachability failures. Parse /
			// invalid-data failures remain generic probe errors so DLNA
			// maps them to 501 instead of over-reporting Resource not found.
			return nil, nil, "", errors.Join(wrapped, ErrProbeUnreachable)
		}
		return nil, nil, "", wrapped
	}
	if req.Visualizer.Enabled && !req.AudioCapture.Enabled {
		// AudioCapture.Enabled=true asserts audio by configuration; capture-device
		// probes do not reliably set AudioRate. See AUX visualizer spec §Visualizer
		// "must have audio" gate must move off probe.AudioRate.
		if probe == nil || probe.AudioRate <= 0 {
			return nil, nil, "", fmt.Errorf("visualizer source has no audio")
		}
	}
	if req.Visualizer.Enabled {
		return probe, nil, ffmpegPath, nil
	}
	var cropRect *ffmpeg.CropRect
	if aspectMode == "auto" {
		// ProbeCrop failures degrade gracefully to letterbox — ignore the error.
		// Filter headers through the policy's BlockedHeaders before they reach
		// ffmpeg so a forgotten "Referer" / "Cookie" can't leak via the crop
		// probe (spec line 115 mandates this happens at the core/FFmpeg
		// boundary so adapters stay naive).
		cropSpec := ffmpeg.CropProbeSpec{
			URL:            req.StreamURL,
			Headers:        req.MediaInputPolicy.FilterHeaders(req.InputHeaders),
			Policy:         req.MediaInputPolicy,
			SampleDuration: 2 * time.Second,
		}
		if starts := cropSampleStarts(req, probe); len(starts) > 0 {
			cropSpec.Starts = starts
			cropSpec.SampleDuration = time.Second
		}
		cropRect, _ = probeCropFn(ctx, ffmpegPath, cropSpec)
		var srcW, srcH int
		if probe != nil {
			srcW, srcH = probe.Width, probe.Height
		}
		if cropRect != nil && !ffmpeg.PlausibleCropRect(*cropRect, srcW, srcH) {
			slog.Info("core: auto-crop rect is not black-bar removal; letterboxing instead",
				"crop", fmt.Sprintf("%dx%d+%d+%d", cropRect.W, cropRect.H, cropRect.X, cropRect.Y),
				"source", fmt.Sprintf("%dx%d", srcW, srcH))
			cropRect = nil
		}
	}
	return probe, cropRect, ffmpegPath, nil
}

// cropSampleMinDuration is the shortest runtime worth spreading crop samples
// over; shorter clips sample from the start.
const cropSampleMinDuration = 30.0

// cropSampleStarts returns where the auto-crop probe samples a seekable
// source: 20/50/80% of the runtime, clear of intros and credits, so a logo
// on black or one dark scene cannot define the crop. Transcode streams (the
// URL already starts at the resume offset and cannot seek), capture inputs
// and sources of unknown or short duration return nil: one sample from the
// start of the stream.
func cropSampleStarts(req SessionRequest, probe *ffmpeg.ProbeResult) []float64 {
	if !req.DirectPlay || req.AudioCapture.Enabled || probe == nil || probe.Duration < cropSampleMinDuration {
		return nil
	}
	d := probe.Duration
	return []float64{0.2 * d, 0.5 * d, 0.8 * d}
}

// startPlaneLocked spawns a new data plane. Caller MUST hold m.mu AND have
// already run Probe/ProbeCrop (passed in as probe + cropRect) — this
// function must not perform network I/O while the mutex is held.
func (m *Manager) startPlaneLocked(req SessionRequest, offsetMs int,
	probe *ffmpeg.ProbeResult, cropRect *ffmpeg.CropRect, ffmpegPath string,
	generation uint64, guard sessionGuard, requireIdle bool) error {
	// 1. Preempt and await prior plane. Drop the lock while awaiting Done()
	//    so the plane's exit goroutine (which re-acquires m.mu to clear
	//    m.plane) is free to run.
	//
	//    On preempt, clean up the previous session's subtitle file IF the
	//    incoming request brought a DIFFERENT path (or no path). Play and
	//    SeekTo both pass the same req as m.active, so their SubtitlePath
	//    will match and cleanup is correctly skipped — the resumed plane
	//    still needs the file.
	var oldSubtitle string
	var oldOnStop func(string)
	var oldRef string
	if m.active != nil && m.active.req.SubtitlePath != req.SubtitlePath {
		oldSubtitle = m.active.req.SubtitlePath
	}
	if m.active != nil {
		oldOnStop = m.active.req.OnStop
		oldRef = m.active.req.AdapterRef
	}
	// genuinePreempt is true only when this StartSession actually replaces
	// a different adapter session (different AdapterRef), NOT when Play
	// (resume) or SeekTo replays the same SessionRequest into
	// startPlaneLocked. Same-session replay carries the same OnStop
	// closure and AdapterRef forward to the new activeSession, so firing
	// "preempted" notifications here would clear the adapter's ref while
	// core.Manager retains the session — see the DLNA Pause→Resume
	// regression where DLNA's onStopForRef sees its own ref → clears
	// currentRef → next SOAP action fails despite core having a healthy
	// active session.
	//
	// Architectural assumption: a new SessionRequest with the same
	// AdapterRef as the active session means "same session continues"
	// (DLNA Pause→Resume, DLNA live-edge reconnect, DLNA Seek). Adapters
	// whose protocol mints fresh server-side resources per seek MUST
	// vary AdapterRef across those boundaries to opt back into the
	// preempt path; otherwise OnStop will not fire on seek.
	//
	// Plex caveat (FIXME plex-orphan-transcode): Plex's companion adapter
	// currently sets AdapterRef = MediaKey and mints a fresh
	// TranscodeSessionID on every SeekTo. Under this gate, Plex seek
	// leaves an orphan TranscodeSessionID at PMS until PMS's own idle
	// timeout reaps it (~60–120 s). Migrating Plex's AdapterRef to
	// include TranscodeSessionID (e.g. MediaKey + ":" + TranscodeSessionID)
	// would restore explicit StopTranscodeSession on seek. Tracked
	// separately from the Phase 3 DLNA scope; PMS's reaper makes the
	// orphan benign at the controller-side and only observable in PMS
	// dashboards.
	genuinePreempt := oldRef != "" && oldRef != req.AdapterRef
	// A held pause frame stays on the CRT until this plane's INIT replaces
	// it, so resume and seek go straight from the still to the new picture.
	releasedHold := m.held != nil
	if releasedHold {
		m.releaseHeldLocked(false)
		if !m.startGuardMatchesLocked(guard, requireIdle) {
			return errAdapterRefChanged
		}
	}
	// planeSetupErr wraps a setup failure that leaves no plane running. If
	// the held frame was released without CLOSE, close the video now so the
	// still is not left on the CRT indefinitely.
	planeSetupErr := func(err error) error {
		if releasedHold && m.sender != nil {
			_ = m.sender.Send(groovy.BuildClose())
		}
		return fmt.Errorf("%w: %w", ErrPlaneError, err)
	}
	if m.cancelFn != nil {
		// The slog line is kept unconditional: it logs at debug volume
		// for operators tracing a replay path. For same-session replay
		// this is still technically a preempt of the prior PLANE
		// goroutine (it gets torn down and replaced), even though the
		// SESSION continues. The eventlog "cast-preempted" entry below
		// is operator-visible state and must match the OnStop
		// notification, so it is gated on genuinePreempt.
		slog.Info("preempting prior session for new request", "new_url", redactURL(req.StreamURL))
		if genuinePreempt {
			m.emit(eventlog.SeverityInfo, fmt.Sprintf("cast-preempted %s", oldRef))
		}
		prev := m.plane
		m.cancelFn()
		m.cancelFn = nil
		if prev != nil {
			m.mu.Unlock()
			<-prev.Done()
			m.mu.Lock()
			if !m.startGuardMatchesLocked(guard, requireIdle) {
				return errAdapterRefChanged
			}
		}
	}
	removeSubtitleFile(oldSubtitle)
	if genuinePreempt {
		notifySessionStop(oldOnStop, "preempted")
	}

	// Resolve the modeline preset from config (empty defaults to NTSC_480i).
	// Wrap with ErrPlaneError so adapters that fault-map can categorize
	// these as plane-setup failures rather than network-unreachable. In
	// practice these only fire on bridge config corruption — operator-
	// visible — so 501 (generic failure) is the right SOAP fault.
	preset, err := ResolvePreset(m.bridge.Video.Modeline)
	if err != nil {
		return planeSetupErr(err)
	}
	modeline := preset.Modeline
	rgbMode, err := resolveRGBMode(m.bridge.Video.RGBMode)
	if err != nil {
		return planeSetupErr(err)
	}

	// Groovy SWITCHRES carries full-frame vActive even for interlaced modes;
	// the sender transmits one field at a time, so fieldH is half-height there.
	fieldH := modeline.FieldHeight()
	bpp := bytesPerPixel(rgbMode)

	ctx, cancel := context.WithCancel(context.Background())
	m.cancelFn = cancel

	// Filter input headers through the policy's BlockedHeaders before they
	// reach FFmpeg. The filter belongs at this boundary (spec line 115) so
	// adapters can keep building InputHeaders / AudioInputHeaders naively
	// — they don't need to remember which header names are unsafe under a
	// constrained-input policy.
	inputHeaders := req.MediaInputPolicy.FilterHeaders(req.InputHeaders)
	audioInputHeaders := req.MediaInputPolicy.FilterHeaders(req.AudioInputHeaders)
	aspectMode, err := m.effectiveAspectMode(req)
	if err != nil {
		return planeSetupErr(err)
	}
	audioRate, audioChans, suppressAudio, normalizedProbe := effectiveSessionAudio(req, m.bridge.Audio, probe)
	probe = normalizedProbe

	spec := ffmpeg.PipelineSpec{
		InputURL:            req.StreamURL,
		InputHeaders:        inputHeaders,
		AudioInputURL:       req.AudioStreamURL,
		AudioInputHeaders:   audioInputHeaders,
		CaptureInput:        ffmpegCaptureSpec(req.AudioCapture),
		SuppressAudioOutput: suppressAudio,
		SeekSeconds:         float64(offsetMs) / 1000.0,
		UseSSSeek:           req.DirectPlay,
		SourceProbe:         probe,
		OutputWidth:         int(modeline.HActive),
		OutputHeight:        int(modeline.VActive),
		FieldOrder:          m.bridge.Video.InterlaceFieldOrder,
		OutputFpsExpr:       preset.FpsExpr,
		AspectMode:          aspectMode,
		CropRect:            cropRect,
		Visualizer:          ffmpegVisualizerSpec(artworkcache.Root(m.bridge.DataDir), req.Visualizer),
		SubtitleURL:         req.SubtitleURL,
		SubtitlePath:        req.SubtitlePath,
		SubtitleIndex:       req.SubtitleIndex,
		AudioSampleRate:     audioRate,
		AudioChannels:       audioChans,
		FFmpegPath:          ffmpegPath,
		Policy:              req.MediaInputPolicy,
	}
	// Interlace twitter only exists on interlaced output; progressive
	// modelines keep full vertical detail.
	if modeline.Interlaced() {
		spec.InterlaceFilter = m.bridge.Video.EffectiveInterlaceFilter()
	}
	picture := m.bridge.Video.PictureRect(int(modeline.HActive), int(modeline.VActive), modeline.Interlaced())
	spec.Picture = ffmpeg.PictureArea(picture)

	plane := newPlane(dataplane.PlaneConfig{
		Sender:              m.sender,
		SpawnSpec:           spec,
		Modeline:            modeline,
		FieldWidth:          int(modeline.HActive),
		FieldHeight:         fieldH,
		BytesPerPixel:       bpp,
		RGBMode:             rgbMode,
		Codec:               dataplane.Codec(m.bridge.Video.EffectiveCodec()),
		DeltaLZ4Enabled:     m.bridge.Video.DeltaLZ4Enabled,
		NLCNear:             m.bridge.Video.NLCNear,
		NLCPack:             nlcPackFromConfig(m.bridge.Video.EffectiveNLCPack()),
		AudioRate:           audioRate,
		AudioChans:          audioChans,
		SuppressAudioOutput: suppressAudio,
		OutputVolume:        m.effectiveOutputVolumeLocked(),
		OSD:                 m.osd,
		OSDPicture:          osdPicture(picture, modeline),
		Frames:              req.Frames,
		AudioDSP:            dspParamsFromConfig(m.bridge.Audio.DSP, audioRate, audioChans),
		SeekOffsetMs:        offsetMs,
		Generation:          generation,
		OnInit:              m.makeOnInitCallback(req.AdapterRef, m.bridge.Video.Modeline),
	})
	m.plane = plane
	m.lastFailure = SessionFailure{}
	meter := buildMeterHomeView(req, probe, cropRect, aspectMode, preset, modeline, fieldH, m.bridge.Video.RGBMode, audioRate, audioChans, m.bridge)
	m.active = &activeSession{
		req:          req,
		startedAt:    time.Now(),
		generation:   generation,
		baseOffsetMs: offsetMs,
		duration:     visualizerDuration(req, probe),
		meter:        meter,
	}

	go func() {
		runErr := plane.Run(ctx)
		m.handlePlaneExit(plane, runErr)
	}()
	return nil
}

// StartSession is the adapter-agnostic entry point. Adapters translate their
// protocol-specific requests into a SessionRequest and call this. Any
// existing session is preempted and the prior goroutine awaited.
func (m *Manager) StartSession(req SessionRequest) error {
	m.mu.Lock()
	m.lastFailure = SessionFailure{}
	req = m.normalizeVisualizerRequestLocked(req)
	m.mu.Unlock()
	if err := validateSessionRequest(req); err != nil {
		return err
	}
	probe, cropRect, ffmpegPath, err := m.probeForStart(req)
	if err != nil {
		return err
	}
	checkCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err = checkVisualizerFiltersForStart(checkCtx, ffmpegPath, req)
	cancel()
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	generation := m.allocateGenerationLocked()
	if err := m.startPlaneLocked(req, req.SeekOffsetMs, probe, cropRect, ffmpegPath, generation, sessionGuard{}, false); err != nil {
		return err
	}
	m.announceStartLocked(req)
	return m.fsm.Transition(EvPlayMedia)
}

// StartSessionIfAdapterRef starts req only when the active session still
// matches expectedRef. expectedRef == "" means "there must be no active
// session"; a non-empty expectedRef means "replace/replay this same adapter
// session only."
func (m *Manager) StartSessionIfAdapterRef(req SessionRequest, expectedRef string) (bool, error) {
	var started bool
	var err error
	if expectedRef == "" {
		_, started, err = m.startSessionIfSessionGuard(req, sessionGuard{}, true)
		return started, err
	}
	_, started, err = m.startSessionIfSessionGuard(req, adapterRefGuard(expectedRef), false)
	return started, err
}

// StartSessionIfSession starts req only when both AdapterRef and Generation
// still match the caller's full session key.
func (m *Manager) StartSessionIfSession(req SessionRequest, expectedRef string, generation uint64) (bool, error) {
	if expectedRef == "" || generation == 0 {
		return false, nil
	}
	_, started, err := m.startSessionIfSessionGuard(req, fullSessionGuard(expectedRef, generation), false)
	return started, err
}

// StartSessionIfIdle starts req only when no session is active.
func (m *Manager) StartSessionIfIdle(req SessionRequest) (bool, error) {
	_, started, err := m.startSessionIfSessionGuard(req, sessionGuard{}, true)
	return started, err
}

// StartSessionIfIdleSnapshot starts req only when no session is active and
// returns the exact session snapshot created by that start.
func (m *Manager) StartSessionIfIdleSnapshot(req SessionRequest) (SessionStatus, bool, error) {
	return m.startSessionIfSessionGuard(req, sessionGuard{}, true)
}

func (m *Manager) startSessionIfSessionGuard(req SessionRequest, guard sessionGuard, requireIdle bool) (SessionStatus, bool, error) {
	m.mu.Lock()
	matched := m.startGuardMatchesLocked(guard, requireIdle)
	if matched {
		m.lastFailure = SessionFailure{}
		req = m.normalizeVisualizerRequestLocked(req)
	}
	m.mu.Unlock()
	if !matched {
		return SessionStatus{}, false, nil
	}

	if err := validateSessionRequest(req); err != nil {
		m.mu.Lock()
		stillMatched := m.startGuardMatchesLocked(guard, requireIdle)
		m.mu.Unlock()
		if !stillMatched {
			return SessionStatus{}, false, nil
		}
		return SessionStatus{}, true, err
	}
	probe, cropRect, ffmpegPath, err := m.probeForStart(req)
	if err != nil {
		m.mu.Lock()
		stillMatched := m.startGuardMatchesLocked(guard, requireIdle)
		m.mu.Unlock()
		if !stillMatched {
			return SessionStatus{}, false, nil
		}
		return SessionStatus{}, true, err
	}
	checkCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err = checkVisualizerFiltersForStart(checkCtx, ffmpegPath, req)
	cancel()
	if err != nil {
		m.mu.Lock()
		stillMatched := m.startGuardMatchesLocked(guard, requireIdle)
		m.mu.Unlock()
		if !stillMatched {
			return SessionStatus{}, false, nil
		}
		return SessionStatus{}, true, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.startGuardMatchesLocked(guard, requireIdle) {
		return SessionStatus{}, false, nil
	}
	generation := m.allocateGenerationLocked()
	if err := m.startPlaneLocked(req, req.SeekOffsetMs, probe, cropRect, ffmpegPath, generation, guard, requireIdle); err != nil {
		if errors.Is(err, errAdapterRefChanged) {
			return SessionStatus{}, false, nil
		}
		return SessionStatus{}, true, err
	}
	m.announceStartLocked(req)
	if err := m.fsm.Transition(EvPlayMedia); err != nil {
		return m.statusLocked(), true, err
	}
	return m.statusLocked(), true, nil
}

// Pause stops the data plane and transitions the FSM to Paused. The current
// plane position is snapshotted so Play can resume from it. Returns an error
// if there is no active session or the adapter does not advertise CanPause.
func (m *Manager) Pause() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pauseLocked(sessionGuard{})
}

// PauseIfAdapterRef pauses the active session only when the current
// AdapterRef still matches ref. It lets adapters avoid a Status()+Pause()
// check-then-act race against cross-adapter preemption.
func (m *Manager) PauseIfAdapterRef(ref string) (bool, error) {
	if ref == "" {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	guard := adapterRefGuard(ref)
	if !m.sessionGuardMatchesLocked(guard) {
		return false, nil
	}
	if err := m.pauseLocked(guard); err != nil {
		if errors.Is(err, errAdapterRefChanged) {
			return false, nil
		}
		return true, err
	}
	return true, nil
}

// PauseIfSession pauses the active session only when both AdapterRef and
// Generation still match the caller's full session key.
func (m *Manager) PauseIfSession(ref string, generation uint64) (bool, error) {
	if ref == "" || generation == 0 {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	guard := fullSessionGuard(ref, generation)
	if !m.sessionGuardMatchesLocked(guard) {
		return false, nil
	}
	if err := m.pauseLocked(guard); err != nil {
		if errors.Is(err, errAdapterRefChanged) {
			return false, nil
		}
		return true, err
	}
	return true, nil
}

func (m *Manager) pauseLocked(guard sessionGuard) error {
	if m.active == nil {
		return fmt.Errorf("no session to pause")
	}
	if !m.sessionGuardMatchesLocked(guard) {
		return errAdapterRefChanged
	}
	if !m.active.req.Capabilities.CanPause {
		return fmt.Errorf("adapter does not support pause")
	}
	if m.holdPausedFrameLocked() {
		return m.fsm.Transition(EvPause)
	}
	// Snapshot current plane position so Play() can resume from it.
	if m.plane != nil {
		m.active.pausedPosition = m.plane.Position()
	}
	if m.cancelFn != nil {
		slog.Debug("pausing active session")
		prev := m.plane
		m.cancelFn()
		m.cancelFn = nil
		if prev != nil {
			m.mu.Unlock()
			<-prev.Done()
			m.mu.Lock()
			if !m.sessionGuardMatchesLocked(guard) {
				return errAdapterRefChanged
			}
		}
	}
	return m.fsm.Transition(EvPause)
}

// holdPausedFrameLocked tries to pause by holding the plane's last frame on
// the CRT (bridge.video.pause_hold_minutes) instead of cancelling it, whose
// CLOSE resets the core's video. On success the plane moves from m.plane to
// m.held, the session looks paused with no plane, and the position is
// snapshotted from the now-frozen plane. It reports false, leaving the
// plane untouched for the plain pause path, when the hold is off, the plane
// cannot hold, or it has no frame yet.
func (m *Manager) holdPausedFrameLocked() bool {
	maxHold := m.bridge.Video.PauseHoldDuration()
	if maxHold <= 0 || m.plane == nil || m.cancelFn == nil || m.held != nil {
		return false
	}
	holder, ok := m.plane.(stillHolder)
	if !ok || !holder.HoldStill(maxHold) {
		return false
	}
	plane := m.plane
	m.active.pausedPosition = plane.Position()
	// handlePlaneExit ignores a plane that is no longer m.plane, so keep
	// the probed codec and core visible here, as it would.
	if codec := plane.EffectiveCodec(); codec != "" {
		m.active.meter.Pipeline.Codec = string(codec)
	}
	if core := plane.Core(); core != groovy.CoreUnknown {
		m.active.meter.Pipeline.MisterCore = core.String()
	}
	m.held = &heldPlane{plane: plane, holder: holder, cancel: m.cancelFn}
	m.plane = nil
	m.cancelFn = nil
	slog.Debug("pausing active session; holding last frame", "max_hold", maxHold)
	m.osd.ShowTransport(osd.TransportPause, m.now())
	return true
}

// releaseHeldLocked stops the held pause frame and waits for its plane to
// exit. sendClose=false leaves the still on the CRT for the next plane's
// INIT; true closes the video as a plain stop does. Like every plane
// teardown it drops m.mu while waiting, so callers re-check their guard.
func (m *Manager) releaseHeldLocked(sendClose bool) {
	h := m.held
	if h == nil {
		return
	}
	m.held = nil
	if !sendClose {
		h.holder.SkipCloseOnCancel()
	}
	h.cancel()
	m.mu.Unlock()
	<-h.plane.Done()
	m.mu.Lock()
}

// Play resumes a paused session by respawning the data plane at the
// snapshotted pause position.
func (m *Manager) Play() error {
	_, err := m.playIfSessionGuard(sessionGuard{})
	return err
}

// PlayIfAdapterRef resumes the active paused session only when the current
// AdapterRef still matches ref. It avoids a Status()+Play() check-then-act
// race against cross-adapter preemption.
func (m *Manager) PlayIfAdapterRef(ref string) (bool, error) {
	if ref == "" {
		return false, nil
	}
	return m.playIfSessionGuard(adapterRefGuard(ref))
}

// PlayIfSession resumes the active paused session only when both AdapterRef
// and Generation still match the caller's full session key.
func (m *Manager) PlayIfSession(ref string, generation uint64) (bool, error) {
	if ref == "" || generation == 0 {
		return false, nil
	}
	return m.playIfSessionGuard(fullSessionGuard(ref, generation))
}

func (m *Manager) playIfSessionGuard(guard sessionGuard) (bool, error) {
	// Capture the active request outside the lock so we can probe against
	// the same URL without holding the mutex.
	m.mu.Lock()
	a := m.active
	if a == nil {
		m.mu.Unlock()
		if guard.enabled() {
			return false, nil
		}
		return true, fmt.Errorf("no session to resume")
	}
	if !m.sessionGuardMatchesLocked(guard) {
		m.mu.Unlock()
		return false, nil
	}
	req := a.req
	generation := a.generation
	resumeMs := int(a.pausedPosition / time.Millisecond)
	if resumeMs <= 0 {
		resumeMs = a.baseOffsetMs
	}
	m.mu.Unlock()

	if err := validateSessionRequest(req); err != nil {
		if guard.enabled() {
			m.mu.Lock()
			matched := m.sessionGuardMatchesLocked(guard)
			m.mu.Unlock()
			if !matched {
				return false, nil
			}
		}
		return true, err
	}
	probe, cropRect, ffmpegPath, err := m.probeForStart(req)
	if err != nil {
		if guard.enabled() {
			m.mu.Lock()
			matched := m.sessionGuardMatchesLocked(guard)
			m.mu.Unlock()
			if !matched {
				return false, nil
			}
		}
		return true, err
	}
	checkCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err = checkVisualizerFiltersForStart(checkCtx, ffmpegPath, req)
	cancel()
	if err != nil {
		if guard.enabled() {
			m.mu.Lock()
			matched := m.sessionGuardMatchesLocked(guard)
			m.mu.Unlock()
			if !matched {
				return false, nil
			}
		}
		return true, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.sessionGuardMatchesLocked(guard) {
		return false, nil
	}
	if err := m.startPlaneLocked(req, resumeMs, probe, cropRect, ffmpegPath, generation, guard, false); err != nil {
		if errors.Is(err, errAdapterRefChanged) {
			return false, nil
		}
		return true, err
	}
	m.osd.ShowTransport(osd.TransportPlay, m.now())
	return true, m.fsm.Transition(EvPlay)
}

// SetInterlaceFieldOrder changes the interlace polarity live —
// both the in-memory bridge config and, if a cast is active, the
// running Plane's SetFieldOrder. Dual-write so the setting sticks
// across cast-restart boundaries:
//
//   - Future sessions see m.bridge.Video.InterlaceFieldOrder.
//   - The currently-emitting session sees the new polarity on the
//     next field tick via Plane.fieldOrderFlip.
//
// Without the dual-write, a mid-cast flip would be forgotten when
// the session naturally ends + a new one starts.
func (m *Manager) SetInterlaceFieldOrder(order string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch order {
	case "tff", "bff":
	default:
		return fmt.Errorf("interlace_field_order must be tff or bff, got %q", order)
	}
	m.bridge.Video.InterlaceFieldOrder = order
	if m.plane != nil {
		return m.plane.SetFieldOrder(order)
	}
	if m.held != nil {
		return m.held.holder.SetFieldOrder(order)
	}
	return nil
}

// AudioScopes returns the latest published audio-analysis snapshot from
// the active plane, or nil if no plane is active (idle, paused, between
// sessions). Returned pointer is read-only — callers MUST NOT mutate
// the pointee.
//
// Brief m.mu lock to load m.plane, then atomic.Pointer load on the
// plane itself. With many chassis tabs at 30 Hz, audio-tick stalls
// during session-lifecycle ops (start/stop/pause/seek/preempt) are
// acceptable; see spec §Lock-jitter acknowledgment.
func (m *Manager) AudioScopes() *AudioScopeSnapshot {
	m.mu.Lock()
	p := m.plane
	m.mu.Unlock()
	if p == nil {
		return nil
	}
	return p.AudioScopes()
}

// OutputVolume returns the current global software output gain under m.mu.
// It tracks the in-memory bridge config updated by SetOutputVolume,
// UpdateBridge, and the UI saver hot-swap path.
func (m *Manager) OutputVolume() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bridge.Audio.OutputVolume
}

// OutputMuted returns the current transient output mute state. Mute is runtime
// state only: it never rewrites the persisted output volume.
func (m *Manager) OutputMuted() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.outputMuted
}

// SetOutputVolume changes the global software gain live and stores it for
// future session rebuilds. The dataplane applies the gain immediately before
// each outgoing PCM AUDIO packet.
func (m *Manager) SetOutputVolume(volume int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if volume < 0 || volume > 100 {
		return fmt.Errorf("audio.output_volume must be in 0..100, got %d", volume)
	}
	m.bridge.Audio.OutputVolume = volume
	m.osd.ShowVolume(volume, m.outputMuted, m.now())
	if m.plane != nil {
		return m.plane.SetOutputVolume(m.effectiveOutputVolumeLocked())
	}
	return nil
}

// SetOutputMuted toggles transient output mute without changing the saved
// output volume. While muted, active and future planes receive an effective
// output volume of 0; unmuting restores the saved output volume.
func (m *Manager) SetOutputMuted(muted bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.outputMuted = muted
	m.osd.ShowVolume(m.bridge.Audio.OutputVolume, muted, m.now())
	if m.plane != nil {
		return m.plane.SetOutputVolume(m.effectiveOutputVolumeLocked())
	}
	return nil
}

// announceStartLocked shows the channel banner and PLAY for a newly started
// session. Resume and seek announce only their transport action.
func (m *Manager) announceStartLocked(req SessionRequest) {
	if req.QuietOSD {
		return
	}
	now := m.now()
	label := req.ChannelLabel
	if label == "" {
		label = req.Source
	}
	if label != "" {
		m.osd.ShowChannel(label, now)
	}
	m.osd.ShowTransport(osd.TransportPlay, now)
}

func (m *Manager) effectiveOutputVolumeLocked() int {
	if m.outputMuted {
		return 0
	}
	return m.bridge.Audio.OutputVolume
}

// AudioDSP returns the current runtime tone/EQ params under m.mu. On process
// start and new casts this equals the persisted bridge config; during an
// active preview it may run ahead of disk.
func (m *Manager) AudioDSP() config.AudioDSP {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.audioDSPRuntime
}

// AudioDSPPersisted reports whether the runtime params equal the persisted
// bridge snapshot (false while a preview is auditioning).
func (m *Manager) AudioDSPPersisted() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.audioDSPPersisted
}

// SetAudioDSP is the committed path: validate, update persisted + runtime
// state, and apply live to the active plane. Mirrors SetOutputVolume's
// dual-write. m.mu guards only the in-memory fields and the atomic coeff
// swap (no I/O under the lock); disk persistence happens in the uiserver
// saver before this is called via applyHotSwapSideEffects.
func (m *Manager) SetAudioDSP(dsp config.AudioDSP) error {
	if err := config.ValidateAudioDSP(dsp); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bridge.Audio.DSP = dsp
	m.audioDSPRuntime = dsp
	m.audioDSPPersisted = true
	if m.plane != nil {
		return m.plane.SetAudioDSP(dspParamsFromConfig(dsp, m.bridge.Audio.SampleRate, m.bridge.Audio.Channels))
	}
	return nil
}

// PreviewAudioDSP is the unpersisted drag path: validate, update only the
// runtime snapshot (not m.bridge), and apply live. The next cast still starts
// from persisted config until a commit (SetAudioDSP) lands.
func (m *Manager) PreviewAudioDSP(dsp config.AudioDSP) error {
	if err := config.ValidateAudioDSP(dsp); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.audioDSPRuntime = dsp
	m.audioDSPPersisted = false
	if m.plane != nil {
		return m.plane.SetAudioDSP(dspParamsFromConfig(dsp, m.bridge.Audio.SampleRate, m.bridge.Audio.Channels))
	}
	return nil
}

// dspParamsFromConfig maps the persisted/runtime config.AudioDSP into the
// dataplane's plain audiodsp.Params (no config dependency leaks into the
// dataplane). EQ is copied into the fixed-size array; a normalized config
// always carries exactly 10 bands.
func dspParamsFromConfig(a config.AudioDSP, sampleRate, channels int) audiodsp.Params {
	p := audiodsp.Params{
		Enabled:    a.Enabled,
		Mono:       a.Mono,
		Subsonic:   a.Subsonic,
		Loudness:   a.Loudness,
		Bass:       a.Bass,
		Mid:        a.Mid,
		Treble:     a.Treble,
		Balance:    a.Balance,
		SampleRate: sampleRate,
		Channels:   channels,
	}
	for i := 0; i < len(p.EQ) && i < len(a.EQ); i++ {
		p.EQ[i] = a.EQ[i]
	}
	return p
}

// CurrentInterlaceOrder returns the in-memory interlace field order.
// Integration tests use this to assert that a UI save reached the
// manager; production runtime reads it directly via bridge fields.
func (m *Manager) CurrentInterlaceOrder() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bridge.Video.InterlaceFieldOrder
}

// UpdateBridge replaces the manager's in-memory bridge config. Used
// by the UI save path for restart-cast fields: the updated bridge
// must be visible to the next session-rebuild path, so we stash it
// here rather than relying on main.go's copy. Does NOT drop the
// active cast — callers do that via DropActiveCast as part of the
// restart-cast dispatch sequence.
func (m *Manager) UpdateBridge(b config.BridgeConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bridge = b
	// The display re-reads its options every field, so OSD settings are
	// hot-swap with no plane involvement.
	m.osd.SetOptions(osdOptions(b.OSD))
}

// VisualizerMode returns the live bridge's visualizer mode under
// m.mu. Tracks the in-memory bridge updated by UpdateBridge.
// Pure in-memory read; honors the "Manager.mu is never held across
// network I/O" invariant.
func (m *Manager) VisualizerMode() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bridge.Visualizer.Mode
}

// DropActiveCast terminates the current cast session (if any) with the
// given reason logged. Idempotent — returns nil when no session is
// active. Called by the UI save path for restart-cast field changes:
// the ffmpeg pipeline can't reconfigure mid-cast, so we drop and let
// the next play request rebuild with the new settings. Returns the
// FSM transition error if any.
func (m *Manager) DropActiveCast(reason string) error {
	m.mu.Lock()
	if m.active == nil && m.plane == nil {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()
	slog.Debug("dropping active cast", "reason", reason)
	return m.Stop()
}

// Stop tears down any active session. Idempotent — calling Stop when already
// idle is a no-op that leaves the FSM in Idle.
func (m *Manager) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopLocked(sessionGuard{})
}

// StopIfAdapterRef stops the active session only when the current AdapterRef
// still matches ref. It lets adapters avoid a Status()+Stop() check-then-act
// race against cross-adapter preemption.
func (m *Manager) StopIfAdapterRef(ref string) (bool, error) {
	if ref == "" {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	guard := adapterRefGuard(ref)
	if !m.sessionGuardMatchesLocked(guard) {
		return false, nil
	}
	if err := m.stopLocked(guard); err != nil {
		if errors.Is(err, errAdapterRefChanged) {
			return false, nil
		}
		return true, err
	}
	return true, nil
}

// StopIfSession stops the active session only when both AdapterRef and
// Generation still match the caller's full session key.
func (m *Manager) StopIfSession(ref string, generation uint64) (bool, error) {
	if ref == "" || generation == 0 {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	guard := fullSessionGuard(ref, generation)
	if !m.sessionGuardMatchesLocked(guard) {
		return false, nil
	}
	if err := m.stopLocked(guard); err != nil {
		if errors.Is(err, errAdapterRefChanged) {
			return false, nil
		}
		return true, err
	}
	return true, nil
}

// UpdateNowPlayingIfSession replaces the active session's Title and
// DisplayMetadata (the VFD rows) when both AdapterRef and Generation still
// match, so a live source can follow track changes without restarting
// the session. The overlay text itself lives in the adapter's
// Visualizer.LiveTextDir. Reports whether the session matched.
func (m *Manager) UpdateNowPlayingIfSession(ref string, generation uint64, title string, display DisplayMetadata) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.sessionMatchesLocked(ref, generation) {
		return false
	}
	m.active.req.Title = title
	m.active.req.DisplayMetadata = display
	return true
}

func (m *Manager) stopLocked(guard sessionGuard) error {
	var subtitlePath string
	var onStop func(string)
	var adapterRef string
	if !m.sessionGuardMatchesLocked(guard) {
		return errAdapterRefChanged
	}
	if m.active != nil {
		subtitlePath = m.active.req.SubtitlePath
		onStop = m.active.req.OnStop
		adapterRef = m.active.req.AdapterRef
	}
	if m.active != nil || m.plane != nil {
		slog.Debug("stopping active session")
	}
	if m.held != nil {
		m.releaseHeldLocked(true)
		if !m.sessionGuardMatchesLocked(guard) {
			return errAdapterRefChanged
		}
	}
	if m.cancelFn != nil {
		prev := m.plane
		m.cancelFn()
		m.cancelFn = nil
		if prev != nil {
			m.mu.Unlock()
			<-prev.Done()
			m.mu.Lock()
			if !m.sessionGuardMatchesLocked(guard) {
				return errAdapterRefChanged
			}
		}
	}
	m.active = nil
	if adapterRef != "" {
		m.emit(eventlog.SeverityInfo, fmt.Sprintf("cast-ended %s", adapterRef))
	}
	removeSubtitleFile(subtitlePath)
	notifySessionStop(onStop, "stopped")
	return m.fsm.Transition(EvStop)
}

// SeekTo tears down the active plane and respawns it at offsetMs. The FSM
// stays in Playing (or Paused) per the Seek semantics; only the data plane
// changes. Requires an active session whose adapter advertises CanSeek.
func (m *Manager) SeekTo(offsetMs int) error {
	_, err := m.seekToIfSessionGuard(sessionGuard{}, offsetMs)
	return err
}

// SeekToIfAdapterRef seeks the active session only when the current
// AdapterRef still matches ref. It lets adapters avoid a Status()+SeekTo()
// check-then-act race against cross-adapter preemption.
func (m *Manager) SeekToIfAdapterRef(ref string, offsetMs int) (bool, error) {
	if ref == "" {
		return false, nil
	}
	return m.seekToIfSessionGuard(adapterRefGuard(ref), offsetMs)
}

// SeekToIfSession seeks the active session only when both AdapterRef and
// Generation still match the caller's full session key.
func (m *Manager) SeekToIfSession(ref string, generation uint64, offsetMs int) (bool, error) {
	if ref == "" || generation == 0 {
		return false, nil
	}
	return m.seekToIfSessionGuard(fullSessionGuard(ref, generation), offsetMs)
}

func (m *Manager) seekToIfSessionGuard(guard sessionGuard, offsetMs int) (bool, error) {
	m.mu.Lock()
	a := m.active
	if a == nil {
		m.mu.Unlock()
		if guard.enabled() {
			return false, nil
		}
		return true, fmt.Errorf("no session")
	}
	if !m.sessionGuardMatchesLocked(guard) {
		m.mu.Unlock()
		return false, nil
	}
	if !a.req.Capabilities.CanSeek {
		m.mu.Unlock()
		return true, fmt.Errorf("adapter does not support seek")
	}
	req := a.req
	generation := a.generation
	m.mu.Unlock()

	if err := validateSessionRequest(req); err != nil {
		if guard.enabled() {
			m.mu.Lock()
			matched := m.sessionGuardMatchesLocked(guard)
			m.mu.Unlock()
			if !matched {
				return false, nil
			}
		}
		return true, err
	}
	probe, cropRect, ffmpegPath, err := m.probeForStart(req)
	if err != nil {
		if guard.enabled() {
			m.mu.Lock()
			matched := m.sessionGuardMatchesLocked(guard)
			m.mu.Unlock()
			if !matched {
				return false, nil
			}
		}
		return true, err
	}
	checkCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err = checkVisualizerFiltersForStart(checkCtx, ffmpegPath, req)
	cancel()
	if err != nil {
		if guard.enabled() {
			m.mu.Lock()
			matched := m.sessionGuardMatchesLocked(guard)
			m.mu.Unlock()
			if !matched {
				return false, nil
			}
		}
		return true, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.sessionGuardMatchesLocked(guard) {
		return false, nil
	}
	from := m.statusLocked().Position
	if err := m.startPlaneLocked(req, offsetMs, probe, cropRect, ffmpegPath, generation, guard, false); err != nil {
		if errors.Is(err, errAdapterRefChanged) {
			return false, nil
		}
		return true, err
	}
	direction := osd.TransportFastForward
	if time.Duration(offsetMs)*time.Millisecond < from {
		direction = osd.TransportRewind
	}
	m.osd.ShowTransport(direction, m.now())
	// Seek keeps state=playing; FSM's Seek event is a no-op transition.
	return true, m.fsm.Transition(EvSeek)
}

// Status returns the live session status, including the running plane's
// current playback position (for timeline broadcasts). Safe to call from
// any goroutine; the adapter's timeline loop typically polls this at 1 Hz.
func (m *Manager) Status() SessionStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked()
}

func (m *Manager) statusLocked() SessionStatus {
	st := SessionStatus{State: m.fsm.State(), MediaKind: MediaKindVideo}
	if m.active != nil {
		st.MediaKind = NormalizeMediaKind(m.active.req.MediaKind)
		st.AdapterRef = m.active.req.AdapterRef
		st.StartedAt = m.active.startedAt
		st.Duration = m.active.duration
		st.Generation = m.active.generation
		if m.plane != nil {
			st.Position = m.plane.Position()
		} else {
			st.Position = m.active.pausedPosition
		}
	}
	return st
}

// StatusHomeView builds the aggregated view consumed by the UI Status
// home and Diagnostics pages. Composes from the active session, the
// running plane (if any), and the bridge config. Mu is held for the
// snapshot only — no I/O, no allocations beyond the returned struct.
//
// See docs/specs/2026-05-08-ui-redesign-pr2-design.md §S3.
func (m *Manager) StatusHomeView() StatusHomeView {
	m.mu.Lock()
	defer m.mu.Unlock()

	view := StatusHomeView{State: m.fsm.State(), MediaKind: MediaKindVideo}
	view.AudioDSP = m.audioDSPRuntime
	view.AudioDSPEngaged = m.audioDSPRuntime.Engaged()
	view.AudioDSPPersisted = m.audioDSPPersisted
	view.LastFailure = m.lastFailure
	if m.active != nil {
		view.MediaKind = NormalizeMediaKind(m.active.req.MediaKind)
		view.Title = m.active.req.Title
		view.Display = m.active.req.DisplayMetadata
		view.AdapterRef = m.active.req.AdapterRef
		view.Source = m.active.req.Source
		view.StartedAt = m.active.startedAt
		view.Duration = m.active.duration
		view.Generation = m.active.generation
		view.Modeline = m.bridge.Video.Modeline
		view.Position = m.active.pausedPosition
		view.Meter = m.active.meter
		view.Meter.Pipeline.FieldOrder = m.bridge.Video.InterlaceFieldOrder
		view.Meter.Pipeline.AudioOutputVolume = m.bridge.Audio.OutputVolume
		view.Meter.Runtime.StartedAt = m.active.startedAt
		view.Meter.Runtime.Generation = m.active.generation
	}
	if m.plane != nil {
		blits := m.plane.BlitsTotal()
		frames := m.plane.FramesTotal()
		underruns := m.plane.Underruns()
		wireBytes := m.plane.WireBytes()
		lastACKAge := m.plane.LastACKAge()
		linkHealth := m.plane.LinkHealth()
		if codec := m.plane.EffectiveCodec(); codec != "" {
			view.Meter.Pipeline.Codec = string(codec)
		}
		if core := m.plane.Core(); core != groovy.CoreUnknown {
			view.Meter.Pipeline.MisterCore = core.String()
		}
		view.Modeline = m.bridge.Video.Modeline
		view.Position = m.plane.Position()
		view.BlitsTotal = blits
		view.FramesTotal = frames
		view.Underruns = underruns
		view.WireBytes = wireBytes
		view.LastACKAge = lastACKAge
		view.LinkHealth = linkHealth
		view.Meter.Runtime.BlitsTotal = blits
		view.Meter.Runtime.FramesTotal = frames
		view.Meter.Runtime.Underruns = underruns
		view.Meter.Runtime.WireBytes = wireBytes
		view.Meter.Runtime.LastACKAge = lastACKAge
		view.Meter.Runtime.LinkHealth = linkHealth
	}
	return view
}

// probeDuration turns ffprobe's floating-point seconds into a time.Duration.
// Unknown/invalid durations collapse to zero so live streams and malformed
// sources don't advertise nonsense to Plex timelines.
func probeDuration(probe *ffmpeg.ProbeResult) time.Duration {
	if probe == nil || probe.Duration <= 0 {
		return 0
	}
	return time.Duration(probe.Duration * float64(time.Second))
}

// resolveRGBMode maps config's `rgb_mode` string to the Groovy wire byte.
func resolveRGBMode(name string) (byte, error) {
	switch name {
	case "", "rgb888":
		return groovy.RGBMode888, nil
	case "rgba8888":
		return groovy.RGBMode8888, nil
	case "rgb565":
		return groovy.RGBMode565, nil
	}
	return 0, fmt.Errorf("unknown rgb_mode %q", name)
}

// bytesPerPixel returns the raw-video byte stride per pixel for a given RGB
// mode. RGB888 → 3, RGBA8888 → 4, RGB565 → 2.
func bytesPerPixel(rgbMode byte) int {
	switch rgbMode {
	case groovy.RGBMode8888:
		return 4
	case groovy.RGBMode565:
		return 2
	}
	return 3
}
