// Package uiserver wires the production BridgeSaver / AdapterSaver
// implementations used by cmd/mister-groovy-relay and exercised directly
// by integration tests. Keeping these types in a dedicated package (not
// the cmd binary) lets tests drive the same save path the operator hits,
// eliminating the "integration test reimplements main.go" drift that the
// review flagged as C3.
package uiserver

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/adapters"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/config"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/eventlog"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/logging"
)

// FirstRunMarker is the dot-prefixed sentinel file placed in data_dir
// once the operator dismisses the first-run banner. Missing = banner
// still shows; present = banner hidden. Filesystem-based so dismissal
// survives process restart without mutating config.toml.
const FirstRunMarker = ".first-run-complete"

// Core is the subset of core.Manager the saver needs. Declared as an
// interface so tests can inject a fake without pulling in the full
// ffmpeg/dataplane stack and so the package avoids a circular import
// via core -> config -> uiserver.
type Core interface {
	UpdateBridge(b config.BridgeConfig)
	SetInterlaceFieldOrder(order string) error
	SetOutputVolume(volume int) error
	SetAudioDSP(dsp config.AudioDSP) error
	DropActiveCast(reason string) error
}

type OverrideUpdater interface {
	UpdateOverride(string)
}

type ToolResolvers struct {
	FFmpeg  OverrideUpdater
	FFprobe OverrideUpdater
	YTDLP   OverrideUpdater
}

// BridgeSaver implements the chassis BridgeSaver + first-run contract with real
// per-field scope dispatch (design §9). Current() returns the live
// in-memory bridge for prefill; Save() diffs old vs new, runs pre-flight
// probes for bindable restart-bridge fields, persists to disk via a
// bridge-only rewrite (preserves adapter sections), and dispatches the
// runtime side effects.
//
// Ordering contract: pre-flight -> disk write -> in-memory / core update.
// If any step fails, in-memory state is unchanged so callers can retry
// without the on-disk file and the live Manager drifting apart.
type BridgeSaver struct {
	path     string
	sec      *config.Sectioned
	core     Core
	registry *adapters.Registry
	tools    ToolResolvers
	eventLog *eventlog.Log
	mu       sync.Mutex
}

// NewBridgeSaver constructs a BridgeSaver bound to the given config
// path, in-memory sectioned config, and running core.Manager. The
// registry is accepted for future multi-adapter coordination (field
// probes that cross adapter boundaries); unused today.
func NewBridgeSaver(path string, sec *config.Sectioned, core Core, registry *adapters.Registry, tools ...ToolResolvers) *BridgeSaver {
	s := &BridgeSaver{path: path, sec: sec, core: core, registry: registry}
	if len(tools) > 0 {
		s.tools = tools[0]
	}
	return s
}

// WithEventLog wires the event-log ring buffer. Nil disables emission;
// callers that want events must call this after construction.
func (r *BridgeSaver) WithEventLog(log *eventlog.Log) { r.eventLog = log }

// Mu exposes the shared serialization mutex so AdapterSaver can
// coordinate with bridge saves on the same file. Both paths read-modify-
// write the same config.toml, so concurrent saves must serialize.
func (r *BridgeSaver) Mu() *sync.Mutex { return &r.mu }

// Current returns a snapshot of the live bridge config for UI prefill.
func (r *BridgeSaver) Current() config.BridgeConfig {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sec.Bridge
}

// IsFirstRun reports first-run state: true until DismissFirstRun
// runs once. Re-reads the sentinel every call so container restarts or
// external tooling that touches the marker file are picked up.
func (r *BridgeSaver) IsFirstRun() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err := os.Stat(filepath.Join(r.sec.Bridge.DataDir, FirstRunMarker))
	return os.IsNotExist(err)
}

// DismissFirstRun ends first-run: writes the sentinel
// file so subsequent page loads skip the quick-start banner.
func (r *BridgeSaver) DismissFirstRun() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	path := filepath.Join(r.sec.Bridge.DataDir, FirstRunMarker)
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	return f.Close()
}

// Save validates + persists a candidate bridge config and applies the
// per-field scope. Order of operations:
//
//  1. Diff old -> new, aggregate max scope.
//  2. Pre-flight probes for bindable restart-bridge fields.
//  3. Marshal + WriteAtomic (on-disk rewrite, adapter sections intact).
//  4. Update in-memory sec.Bridge + core.Manager's bridge copy.
//  5. Apply per-scope side effects (hot-swap interlace, drop cast).
//
// Step 4 comes AFTER step 3 on purpose (review fix I4): a failed write
// must not leave memory ahead of disk. If step 5 fails after step 4,
// disk + memory still agree — only the runtime side effect is missing,
// which the returned error signals to the caller.
func (r *BridgeSaver) Save(newCfg config.BridgeConfig) (adapters.ApplyScope, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.saveLocked(newCfg)
}

// SaveOutputVolume atomically persists only bridge.audio.output_volume against
// the latest in-memory bridge snapshot. This keeps the Now Playing banner
// slider from overwriting unrelated settings with a stale full-config copy.
func (r *BridgeSaver) SaveOutputVolume(volume int) (adapters.ApplyScope, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.sec.Bridge
	next.Audio.OutputVolume = volume
	return r.saveLocked(next)
}

// SaveAudioDSP atomically persists bridge.audio.dsp against the latest
// in-memory bridge snapshot, then applies it live via the saveLocked
// hot-swap pipeline (audio.dsp → ScopeHotSwap → core.SetAudioDSP).
func (r *BridgeSaver) SaveAudioDSP(dsp config.AudioDSP) (adapters.ApplyScope, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.sec.Bridge
	next.Audio.DSP = dsp
	return r.saveLocked(next)
}

// SaveAudioDSPMemory stores a voicing (tone + EQ) into slot 1..3, replacing
// any existing entry for that slot, and persists it. Returns the applied
// scope from saveLocked. Mono/balance/loudness/volume are not stored.
func (r *BridgeSaver) SaveAudioDSPMemory(slot int, name string, voicing config.AudioDSP) (adapters.ApplyScope, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.sec.Bridge
	mem := config.AudioDSPMemory{
		Slot:   slot,
		Name:   name,
		Stored: true,
		Bass:   voicing.Bass,
		Mid:    voicing.Mid,
		Treble: voicing.Treble,
		EQ:     append([]float64(nil), voicing.EQ...),
	}
	replaced := false
	for i := range next.Audio.DSP.Memory {
		if next.Audio.DSP.Memory[i].Slot == slot {
			next.Audio.DSP.Memory[i] = mem
			replaced = true
			break
		}
	}
	if !replaced {
		next.Audio.DSP.Memory = append(append([]config.AudioDSPMemory(nil), next.Audio.DSP.Memory...), mem)
	}
	return r.saveLocked(next)
}

// RecallAudioDSPMemory returns the stored voicing for a slot, or ok=false if
// the slot is empty. The chassis applies it via SaveAudioDSP (commit) — this
// method only reads.
func (r *BridgeSaver) RecallAudioDSPMemory(slot int) (config.AudioDSPMemory, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range r.sec.Bridge.Audio.DSP.Memory {
		if m.Slot == slot && m.Stored {
			return m, true
		}
	}
	return config.AudioDSPMemory{}, false
}

// SaveVisualizerMode atomically persists only bridge.visualizer.mode
// against the latest in-memory bridge snapshot. Mirrors the
// SaveOutputVolume pattern so concurrent saves of other fields don't
// race against the in-memory current() snapshot. Returns the applied
// scope (ScopeNextCast when the mode changes unless a future
// scopeForBridgeField update changes it) and any validation/write error.
func (r *BridgeSaver) SaveVisualizerMode(mode string) (adapters.ApplyScope, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.sec.Bridge
	next.Visualizer.Mode = mode
	return r.saveLocked(next)
}

// SaveTouched atomically applies the given mutation against the latest
// in-memory bridge snapshot under r.mu. This closes the TOCTOU window
// the chassis settings drawer would otherwise have between Current()
// and Save(): two parallel auto-saves on different fields could each
// snapshot the same pre-mutation Bridge, each overlay their own field,
// and the second Save would clobber the first writer's field with its
// pre-save value. Apply runs under the lock — it MUST NOT call back
// into any BridgeSaver method (would deadlock).
func (r *BridgeSaver) SaveTouched(apply func(*config.BridgeConfig)) (adapters.ApplyScope, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.sec.Bridge
	apply(&next)
	return r.saveLocked(next)
}

func (r *BridgeSaver) saveLocked(newCfg config.BridgeConfig) (adapters.ApplyScope, error) {
	candidate := &config.Sectioned{Bridge: newCfg}
	if err := candidate.Validate(); err != nil {
		return 0, &settingsError{
			status: http.StatusBadRequest,
			chip:   "BAD INPUT",
			cause:  fmt.Errorf("validate bridge config: %w", err),
		}
	}
	newCfg = candidate.Bridge

	old := r.sec.Bridge
	changed := diffBridgeConfig(old, newCfg)

	scope := adapters.ScopeHotSwap
	for _, k := range changed {
		scope = adapters.MaxScope(scope, scopeForBridgeField(k))
	}

	// Pre-flight probes for bindable restart-bridge fields. Failing
	// here leaves disk + in-memory untouched, matching the bridge
	// panel's "validate before write" contract.
	if scope == adapters.ScopeRestartBridge {
		if containsStr(changed, "ui.http_port") && newCfg.UI.HTTPPort != old.UI.HTTPPort {
			if err := config.ProbeTCPPort(newCfg.UI.HTTPPort); err != nil {
				return 0, &settingsError{
					status: http.StatusConflict,
					chip:   "PORT IN USE",
					cause:  fmt.Errorf("ui.http_port pre-flight failed: %w", err),
				}
			}
		}
		if containsStr(changed, "mister.source_port") && newCfg.MiSTer.SourcePort != old.MiSTer.SourcePort {
			if err := config.ProbeUDPPort(newCfg.MiSTer.SourcePort); err != nil {
				return 0, &settingsError{
					status: http.StatusConflict,
					chip:   "PORT IN USE",
					cause:  fmt.Errorf("mister.source_port pre-flight failed: %w", err),
				}
			}
		}
		if containsStr(changed, "data_dir") && newCfg.DataDir != old.DataDir {
			if err := config.ProbeDirWritable(newCfg.DataDir); err != nil {
				return 0, &settingsError{
					status: http.StatusConflict,
					chip:   "PATH NOT WRITABLE",
					cause:  fmt.Errorf("data_dir pre-flight failed: %w", err),
				}
			}
		}
	}

	// Write-first so a disk failure can't leave memory + disk skewed.
	// We marshal against a local candidate Sectioned snapshot — the
	// on-disk rewrite (marshalBridgeSection) reads the existing file
	// to preserve adapter sections, then splices in the new [bridge*]
	// blocks from newCfg.
	buf, err := marshalBridgeSection(newCfg, r.path)
	if err != nil {
		return 0, fmt.Errorf("marshal: %w", err)
	}
	if err := config.WriteAtomic(r.path, buf); err != nil {
		return 0, fmt.Errorf("write: %w", err)
	}

	// Disk now reflects newCfg. Move in-memory state to match.
	r.sec.Bridge = newCfg
	r.core.UpdateBridge(newCfg)
	r.updateToolResolvers(changed, newCfg)

	// Emit persistence event. This fires as soon as disk + in-memory
	// state agree, before any later side effect (drop-cast, etc.) that
	// may fail. Spec §S7: "bridge-config-saved" source="bridge".
	if r.eventLog != nil {
		r.eventLog.Append(eventlog.Entry{
			Time:     time.Now(),
			Severity: eventlog.SeverityInfo,
			Source:   "bridge",
			Message:  fmt.Sprintf("bridge-config-saved scope=%s", scope.String()),
		})
	}

	// Notify subscribers BEFORE dropping the active cast. Subscriber
	// notifications are atomic stores (instant); dropping cuts the live
	// session and any controller-issued retry that lands between drop
	// and notify would otherwise build its request URL from the stale
	// modeline mirror. Notify-first closes that microsecond window.
	modelineChanged := containsStr(changed, "video.modeline")
	var dropErr error
	if modelineChanged {
		r.notifyVideoConfigSubscribers(newCfg.Video.Modeline)
		if err := r.core.DropActiveCast("bridge config change"); err != nil {
			dropErr = fmt.Errorf("drop-cast: %w", err)
		}
	}

	// Apply per scope.
	switch scope {
	case adapters.ScopeHotSwap:
		if err := r.applyHotSwapSideEffects(changed, newCfg); err != nil {
			return scope, err
		}

	case adapters.ScopeNextCast:
		if err := r.applyHotSwapSideEffects(changed, newCfg); err != nil {
			return scope, err
		}

	case adapters.ScopeRestartCast:
		// UpdateBridge already ran above so the next session picks up
		// the new aspect_mode / audio settings. Now drop the active
		// cast so the pipeline rebuilds.
		if !modelineChanged {
			if err := r.core.DropActiveCast("bridge config change"); err != nil {
				return scope, fmt.Errorf("drop-cast: %w", err)
			}
		}

	case adapters.ScopeRestartBridge:
		// Nothing to do at runtime; file is persisted, UI flashes
		// restart-required toast with the docker command.
	}

	if dropErr != nil {
		return scope, dropErr
	}
	return scope, nil
}

func (r *BridgeSaver) applyHotSwapSideEffects(changed []string, newCfg config.BridgeConfig) error {
	if containsStr(changed, "video.interlace_field_order") {
		if err := r.core.SetInterlaceFieldOrder(newCfg.Video.InterlaceFieldOrder); err != nil {
			return fmt.Errorf("interlace hot-swap: %w", err)
		}
	}
	if containsStr(changed, "audio.output_volume") {
		if err := r.core.SetOutputVolume(newCfg.Audio.OutputVolume); err != nil {
			return fmt.Errorf("output volume hot-swap: %w", err)
		}
	}
	if containsStr(changed, "audio.dsp") {
		if err := r.core.SetAudioDSP(newCfg.Audio.DSP); err != nil {
			return fmt.Errorf("audio dsp hot-swap: %w", err)
		}
	}
	if containsStr(changed, "logging.debug") {
		if newCfg.Logging.Debug {
			logging.SetLevel("debug")
		} else {
			logging.SetLevel("info")
		}
	}
	return nil
}

// notifyVideoConfigSubscribers fans the new modeline name out to every adapter
// implementing adapters.VideoConfigSubscriber. Called synchronously from Save;
// implementations MUST NOT block on network I/O — defer any HTTP/WS work to a
// goroutine (see jellyfin.Adapter.republishCapabilities for the pattern).
func (r *BridgeSaver) notifyVideoConfigSubscribers(modelineName string) {
	if r.registry == nil {
		return
	}
	for _, a := range r.registry.List() {
		if sub, ok := a.(adapters.VideoConfigSubscriber); ok {
			sub.OnVideoConfigChanged(modelineName)
		}
	}
}

func (r *BridgeSaver) updateToolResolvers(changed []string, newCfg config.BridgeConfig) {
	if containsStr(changed, "ffmpeg_path") && r.tools.FFmpeg != nil {
		r.tools.FFmpeg.UpdateOverride(newCfg.FFmpegPath)
	}
	if containsStr(changed, "ffprobe_path") && r.tools.FFprobe != nil {
		r.tools.FFprobe.UpdateOverride(newCfg.FFprobePath)
	}
	if containsStr(changed, "ytdlp_path") && r.tools.YTDLP != nil {
		r.tools.YTDLP.UpdateOverride(newCfg.YTDLPPath)
	}
}

func containsStr(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

// marshalBridgeSection rewrites only the [bridge*] tables of the TOML
// file, preserving [adapters.*] sections intact. Avoids round-tripping
// toml.Primitive values through the encoder. Side effect: the new
// [bridge] block always lands at EOF regardless of where it was
// originally — TOML is order-insensitive so the bridge still reads it
// correctly, but users inspecting the file will see the re-ordering
// after first save.
func marshalBridgeSection(newCfg config.BridgeConfig, path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	without := stripBridgeSections(data)

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(struct {
		Bridge config.BridgeConfig `toml:"bridge"`
	}{newCfg}); err != nil {
		return nil, err
	}
	return append(append(without, []byte("\n")...), buf.Bytes()...), nil
}

// stripBridgeSections removes every line from a `[bridge` header
// through the next non-bridge header (or EOF). Matches `[bridge]` and
// any `[bridge.<sub>]` child table; does not match siblings like
// `[bridgehost]` because the prefix check requires either `]` or `.`
// to follow "bridge".
func stripBridgeSections(doc []byte) []byte {
	lines := strings.Split(string(doc), "\n")
	out := make([]string, 0, len(lines))
	skipping := false
	for _, ln := range lines {
		tr := strings.TrimSpace(ln)
		if strings.HasPrefix(tr, "[bridge]") || strings.HasPrefix(tr, "[bridge.") {
			skipping = true
			continue
		}
		if skipping && strings.HasPrefix(tr, "[") && strings.HasSuffix(tr, "]") {
			skipping = false
		}
		if !skipping {
			out = append(out, ln)
		}
	}
	return []byte(strings.Join(out, "\n"))
}

func diffBridgeConfig(oldCfg, newCfg config.BridgeConfig) []string {
	var keys []string
	if oldCfg.DataDir != newCfg.DataDir {
		keys = append(keys, "data_dir")
	}
	if oldCfg.FFmpegPath != newCfg.FFmpegPath {
		keys = append(keys, "ffmpeg_path")
	}
	if oldCfg.FFprobePath != newCfg.FFprobePath {
		keys = append(keys, "ffprobe_path")
	}
	if oldCfg.YTDLPPath != newCfg.YTDLPPath {
		keys = append(keys, "ytdlp_path")
	}
	if oldCfg.HostIP != newCfg.HostIP {
		keys = append(keys, "host_ip")
	}
	if oldCfg.Video.Modeline != newCfg.Video.Modeline {
		keys = append(keys, "video.modeline")
	}
	if oldCfg.Video.InterlaceFieldOrder != newCfg.Video.InterlaceFieldOrder {
		keys = append(keys, "video.interlace_field_order")
	}
	if oldCfg.Video.AspectMode != newCfg.Video.AspectMode {
		keys = append(keys, "video.aspect_mode")
	}
	// Compare effective values: an unset filter means the default, so a
	// form without the key must not look like a change and drop the cast.
	if oldCfg.Video.EffectiveInterlaceFilter() != newCfg.Video.EffectiveInterlaceFilter() {
		keys = append(keys, "video.interlace_filter")
	}
	// Effective sizes, like the filter above: unset means 100%.
	if oldCfg.Video.EffectivePictureHSize() != newCfg.Video.EffectivePictureHSize() {
		keys = append(keys, "video.picture_h_size")
	}
	if oldCfg.Video.EffectivePictureVSize() != newCfg.Video.EffectivePictureVSize() {
		keys = append(keys, "video.picture_v_size")
	}
	if oldCfg.Video.PictureHOffset != newCfg.Video.PictureHOffset {
		keys = append(keys, "video.picture_h_offset")
	}
	if oldCfg.Video.PictureVOffset != newCfg.Video.PictureVOffset {
		keys = append(keys, "video.picture_v_offset")
	}
	if oldCfg.Video.PauseHoldMinutes != newCfg.Video.PauseHoldMinutes {
		keys = append(keys, "video.pause_hold_minutes")
	}
	if oldCfg.Video.RGBMode != newCfg.Video.RGBMode {
		keys = append(keys, "video.rgb_mode")
	}
	if oldCfg.Video.EffectiveCodec() != newCfg.Video.EffectiveCodec() {
		keys = append(keys, "video.codec")
	}
	if oldCfg.Video.NLCNear != newCfg.Video.NLCNear {
		keys = append(keys, "video.nlc_near")
	}
	if oldCfg.Video.EffectiveNLCPack() != newCfg.Video.EffectiveNLCPack() {
		keys = append(keys, "video.nlc_pack")
	}
	if oldCfg.Video.DeltaLZ4Enabled != newCfg.Video.DeltaLZ4Enabled {
		keys = append(keys, "video.delta_lz4_enabled")
	}
	if oldCfg.Audio.SampleRate != newCfg.Audio.SampleRate {
		keys = append(keys, "audio.sample_rate")
	}
	if oldCfg.Audio.Channels != newCfg.Audio.Channels {
		keys = append(keys, "audio.channels")
	}
	if oldCfg.Audio.OutputVolume != newCfg.Audio.OutputVolume {
		keys = append(keys, "audio.output_volume")
	}
	if !audioDSPEqual(oldCfg.Audio.DSP, newCfg.Audio.DSP) {
		keys = append(keys, "audio.dsp")
	}
	if oldCfg.Visualizer.Mode != newCfg.Visualizer.Mode {
		keys = append(keys, "visualizer.mode")
	}
	if oldCfg.OSD.Enabled != newCfg.OSD.Enabled {
		keys = append(keys, "osd.enabled")
	}
	if oldCfg.OSD.Clock != newCfg.OSD.Clock {
		keys = append(keys, "osd.clock")
	}
	if oldCfg.OSD.Clock24h != newCfg.OSD.Clock24h {
		keys = append(keys, "osd.clock_24h")
	}
	if oldCfg.MiSTer.Host != newCfg.MiSTer.Host {
		keys = append(keys, "mister.host")
	}
	if oldCfg.MiSTer.Port != newCfg.MiSTer.Port {
		keys = append(keys, "mister.port")
	}
	if oldCfg.MiSTer.SourcePort != newCfg.MiSTer.SourcePort {
		keys = append(keys, "mister.source_port")
	}
	if oldCfg.MiSTer.SSHUser != newCfg.MiSTer.SSHUser {
		keys = append(keys, "mister.ssh_user")
	}
	if oldCfg.MiSTer.SSHPassword != newCfg.MiSTer.SSHPassword {
		keys = append(keys, "mister.ssh_password")
	}
	if oldCfg.UI.HTTPPort != newCfg.UI.HTTPPort {
		keys = append(keys, "ui.http_port")
	}
	if oldCfg.HLSBuffer.Enabled != newCfg.HLSBuffer.Enabled {
		keys = append(keys, "hls_buffer.enabled")
	}
	if oldCfg.HLSBuffer.LiveEdgeSegments != newCfg.HLSBuffer.LiveEdgeSegments {
		keys = append(keys, "hls_buffer.live_edge_segments")
	}
	if oldCfg.HLSBuffer.StartSegments != newCfg.HLSBuffer.StartSegments {
		keys = append(keys, "hls_buffer.start_segments")
	}
	if oldCfg.HLSBuffer.MaxCachedSegments != newCfg.HLSBuffer.MaxCachedSegments {
		keys = append(keys, "hls_buffer.max_cached_segments")
	}
	if oldCfg.HLSBuffer.MaxCacheBytes != newCfg.HLSBuffer.MaxCacheBytes {
		keys = append(keys, "hls_buffer.max_cache_bytes")
	}
	if oldCfg.HLSBuffer.MaxPlaylistBytes != newCfg.HLSBuffer.MaxPlaylistBytes {
		keys = append(keys, "hls_buffer.max_playlist_bytes")
	}
	if oldCfg.HLSBuffer.MaxSegmentBytes != newCfg.HLSBuffer.MaxSegmentBytes {
		keys = append(keys, "hls_buffer.max_segment_bytes")
	}
	if oldCfg.HLSBuffer.SegmentTimeoutSeconds != newCfg.HLSBuffer.SegmentTimeoutSeconds {
		keys = append(keys, "hls_buffer.segment_timeout_seconds")
	}
	if oldCfg.HLSBuffer.PlaylistTimeoutSeconds != newCfg.HLSBuffer.PlaylistTimeoutSeconds {
		keys = append(keys, "hls_buffer.playlist_timeout_seconds")
	}
	if oldCfg.HLSBuffer.MaxVariantHeight != newCfg.HLSBuffer.MaxVariantHeight {
		keys = append(keys, "hls_buffer.max_variant_height")
	}
	if oldCfg.HLSBuffer.StaleCacheReapHours != newCfg.HLSBuffer.StaleCacheReapHours {
		keys = append(keys, "hls_buffer.stale_cache_reap_hours")
	}
	if oldCfg.Logging.Debug != newCfg.Logging.Debug {
		keys = append(keys, "logging.debug")
	}
	return keys
}

// audioDSPEqual reports value equality across the full DSP config including
// the EQ slice and memory slots. reflect.DeepEqual is used because EQ and
// Memory are slices (== is illegal on them).
func audioDSPEqual(a, b config.AudioDSP) bool {
	return reflect.DeepEqual(a, b)
}

func scopeForBridgeField(key string) adapters.ApplyScope {
	switch key {
	case "visualizer.mode":
		return adapters.ScopeNextCast
	case "video.interlace_field_order":
		return adapters.ScopeHotSwap
	case "video.pause_hold_minutes":
		// Read by Manager at each pause; a hold already on screen keeps
		// the limit it started with.
		return adapters.ScopeHotSwap
	case "audio.output_volume":
		return adapters.ScopeHotSwap
	case "audio.dsp":
		return adapters.ScopeHotSwap
	case "osd.enabled", "osd.clock", "osd.clock_24h":
		// Applied by Manager.UpdateBridge; the display re-reads its
		// options on every field.
		return adapters.ScopeHotSwap
	case "mister.ssh_user", "mister.ssh_password":
		return adapters.ScopeHotSwap
	case "logging.debug":
		// Flipping the log level on an in-flight session is the
		// whole point of this checkbox — the operator wants Debug
		// records flowing now, not after a docker restart.
		return adapters.ScopeHotSwap
	case "ffmpeg_path", "ffprobe_path", "ytdlp_path":
		return adapters.ScopeHotSwap
	case "video.modeline",
		"video.aspect_mode",
		"video.interlace_filter",
		"video.picture_h_size",
		"video.picture_v_size",
		"video.picture_h_offset",
		"video.picture_v_offset",
		"video.rgb_mode",
		"video.codec",
		"video.nlc_near",
		"video.nlc_pack",
		"video.delta_lz4_enabled",
		"audio.sample_rate",
		"audio.channels",
		"hls_buffer.enabled",
		"hls_buffer.live_edge_segments",
		"hls_buffer.start_segments",
		"hls_buffer.max_cached_segments",
		"hls_buffer.max_cache_bytes",
		"hls_buffer.max_playlist_bytes",
		"hls_buffer.max_segment_bytes",
		"hls_buffer.segment_timeout_seconds",
		"hls_buffer.playlist_timeout_seconds",
		"hls_buffer.max_variant_height",
		"hls_buffer.stale_cache_reap_hours":
		return adapters.ScopeRestartCast
	default:
		// mister.host, mister.port, mister.source_port, host_ip,
		// data_dir, ui.http_port — all restart-bridge.
		return adapters.ScopeRestartBridge
	}
}

// settingsError is the typed wrapper around validation/preflight errors
// that BridgeSaver.Save returns starting in Phase 4A. The chassis
// handler matches against an interface { StatusCode() int; Chip() string }
// structurally (errors.As against the interface in Go 1.21+) so
// internal/chassis can map status + chip into its JSON envelope without
// importing internal/uiserver.
//
// Existing /ui/* callers that ignore typed errors are unaffected; the
// concrete error still wraps the underlying cause via Unwrap.
type settingsError struct {
	status int
	chip   string
	cause  error
}

func (e *settingsError) Error() string {
	if e.cause != nil {
		return e.chip + ": " + e.cause.Error()
	}
	return e.chip
}
func (e *settingsError) StatusCode() int { return e.status }
func (e *settingsError) Chip() string    { return e.chip }
func (e *settingsError) Unwrap() error   { return e.cause }
