package chassis

import (
	"context"
	"fmt"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/adapters"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/config"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/core"
)

// SessionViewer is the narrow read-only view of bridge session state
// the chassis needs. *core.Manager satisfies this structurally via its
// StatusHomeView() method. Tests inject fakes; production wires
// *core.Manager.
//
// Phase 1 / Spec 2 consumes only StatusHomeView(). Spec 3 (transport
// controls) will extend this interface with Pause / Play / Stop / SeekTo
// or introduce a sibling SessionController interface — to be decided
// in that spec's review.
type SessionViewer interface {
	StatusHomeView() core.StatusHomeView
}

// TransportViewer is the read-only playback banner source for chassis
// transport data. Optional; nil/unowned snapshots render read-only.
type TransportViewer interface {
	PlaybackViewForSnapshot(ctx context.Context, snap core.StatusHomeView) (adapters.PlaybackBannerAdapterView, bool)
}

// TransportController handles playback control actions from chassis
// transport UI. Optional; later tasks own HTTP handlers.
type TransportController interface {
	HandlePlaybackAction(ctx context.Context, req adapters.PlaybackActionRequest) (adapters.PlaybackActionResult, error)
}

// snapshotFromSession builds the page-render data from current bridge
// session state. When sv is nil OR the bridge is idle, falls back to
// idleSnapshot. When live (playing or paused), overrides VFD
// primary/secondary/tertiary tiers + State; queue stays 0/0 placeholder
// until a later spec surfaces real queue data on StatusHomeView.
// Visualizer mode is always
// sourced from vv when available, falling back to cfg.
//
// State mapping (per spec):
//
//	core.StateIdle    -> chassis StateIdle ("idle")
//	core.StatePlaying -> chassis StateLive ("live")
//	core.StatePaused  -> chassis StateLive ("live")
//
// Paused maps to live so the chassis stays bright during transport
// pause; the transport-row controls (Spec 3) own pause indication.
func snapshotFromSession(cfg Config, sv SessionViewer, vv VisualizerViewer, volv VolumeViewer, tv TransportViewer, aux AUXStarter, now time.Time) ReceiverPageData {
	if sv == nil {
		base := idleSnapshot(cfg, now)
		applyAUXSourceState(&base, aux)
		applySourceLampState(&base, cfg.SourceAvailabilityViewers, "", "")
		base.Visualizer.ActiveMode = liveVisualizerMode(cfg, vv)
		// Idle path: idleSnapshot seeded base.Transport.OutputVolume from
		// cfg already. A non-nil volv overrides with the live value so the
		// knob tracks runtime hot-swaps even without an active cast.
		if volv != nil {
			base.Transport.OutputVolume = volv.OutputVolume()
		}
		if cfg.MuteViewer != nil {
			base.Transport.OutputMuted = cfg.MuteViewer.OutputMuted()
		}
		// Keep the relocated volume knob (rendered from AudioStrip) in sync
		// with the transport's resolved volume, mirroring snapshotFromStatusView.
		base.AudioStrip.OutputVolume = base.Transport.OutputVolume
		base.AudioStrip.OutputMuted = base.Transport.OutputMuted
		return base
	}
	return snapshotFromStatusView(cfg, sv.StatusHomeView(), vv, volv, tv, aux, now)
}

// castFailureHold is how long the idle display keeps a failed cast's reason
// up: long enough to look over from the source device and read it.
const castFailureHold = 30 * time.Second

func castFailureText(reason core.FailureReason) string {
	switch reason {
	case core.FailureMisterUnreachable:
		return "MISTER NOT RESPONDING"
	case core.FailureSourceUnplayable:
		return "SOURCE COULD NOT BE PLAYED"
	default:
		return "PLAYBACK ERROR"
	}
}

// snapshotFromStatusView is snapshotFromSession's worker variant for
// callers that already hold a StatusHomeView (Server.buildSnapshot reads
// the view once and reuses it for both transport data and meter
// sampling, keeping the per-tick StatusHomeView() count at one).
func snapshotFromStatusView(cfg Config, view core.StatusHomeView, vv VisualizerViewer, volv VolumeViewer, tv TransportViewer, aux AUXStarter, now time.Time) ReceiverPageData {
	base := idleSnapshot(cfg, now)
	switch view.State {
	case core.StatePlaying, core.StatePaused:
		base.State = StateLive
		base.VFD.State = string(StateLive)
		base.VFD.Primary, base.VFD.Secondary, base.VFD.Tertiary = vfdTiersFromView(view)
		base.VFD.Legends = vfdLegendsFromView(view)
		// QueueCurrent / QueueTotal stay 0/0 (Phase 1 placeholder).
		// SystemTime + Uptime are computed in idleSnapshot from `now` and
		// cfg.StartedAt; they remain valid in live state.
		base.Transport = buildTransportData(view, tv, context.Background())
	default:
		// idle/unknown keep idleSnapshot data, except that a cast that
		// just died says so before the display returns to STANDBY.
		if f := view.LastFailure; !f.At.IsZero() && now.Sub(f.At) < castFailureHold {
			base.VFD.Primary = "CAST FAILED"
			base.VFD.Secondary = castFailureText(f.Reason)
			base.VFD.Tertiary = f.Title
		}
	}
	// Apply the live volume read AFTER the live branch's
	// base.Transport = buildTransportData(...) so a live overwrite cannot
	// erase the value seeded by idleSnapshot.
	if volv != nil {
		base.Transport.OutputVolume = volv.OutputVolume()
	} else {
		base.Transport.OutputVolume = cfg.Bridge.Audio.OutputVolume
	}
	if cfg.MuteViewer != nil {
		base.Transport.OutputMuted = cfg.MuteViewer.OutputMuted()
	}
	// AudioStrip: for live sessions use view.AudioDSP (runtime params);
	// idle/unknown keep idleSnapshot's config-seeded value unchanged.
	// The volume is taken from base.Transport.OutputVolume which was just
	// resolved above, so both fields stay in sync.
	switch view.State {
	case core.StatePlaying, core.StatePaused:
		base.AudioStrip = audioStripFromDSP(view.AudioDSP, view.AudioDSPEngaged, view.AudioDSPPersisted, base.Transport.OutputVolume, base.Transport.OutputMuted)
	default:
		base.AudioStrip.OutputVolume = base.Transport.OutputVolume
		base.AudioStrip.OutputMuted = base.Transport.OutputMuted
	}
	applyAUXSourceState(&base, aux)
	base.Visualizer.ActiveMode = liveVisualizerMode(cfg, vv)
	providerID, channelID := parseStreamsAdapterRef(view.AdapterRef)
	base.Presets = buildPresetsData(cfg.PresetViewer, providerID, channelID)
	// applySourceLampState runs AFTER applyAUXSourceState so the AUX
	// slot's Active/Lit handling is not clobbered. The helper guards
	// AUX (Action != "") internally.
	activeSource, activeRef := "", ""
	switch view.State {
	case core.StatePlaying, core.StatePaused:
		activeSource, activeRef = view.Source, view.AdapterRef
	}
	applySourceLampState(&base, cfg.SourceAvailabilityViewers, activeSource, activeRef)
	if cfg.StreamsCatalogViewer != nil && cfg.PresetViewer != nil {
		base.Catalog = buildCatalogData(
			cfg.StreamsCatalogViewer.Catalog(),
			cfg.PresetViewer.Presets(),
			view.AdapterRef,
		)
		// Bridge the catalog count down to PresetsData so the preset-bank
		// template (whose `.` is PresetsData) can render the BROWSE label.
		base.Presets.CatalogTotalChannels = base.Catalog.TotalChannels
	}
	return base
}

func liveVisualizerMode(cfg Config, vv VisualizerViewer) string {
	if vv == nil {
		return defaultVisualizerMode(cfg)
	}
	return config.NormalizeVisualizerMode(vv.VisualizerMode())
}

func buildTransportData(view core.StatusHomeView, tv TransportViewer, ctx context.Context) TransportData {
	percent := computeSeekFillPercent(view.Position, view.Duration)
	out := TransportData{
		State:           transportStateFromCore(view.State),
		SeekFillPercent: percent,
		ElapsedTime:     formatPlaybackPosition(view.Position),
		TotalTime:       formatPlaybackDuration(view.Duration),
		OffsetMS:        clampMSNonNegative(int(view.Position / time.Millisecond)),
		DurationMS:      clampMSNonNegative(int(view.Duration / time.Millisecond)),
		AdapterRef:      view.AdapterRef,
		Source:          normalizeSourceID(view.Source),
		Generation:      view.Generation,
	}
	if percent > 0 || view.Duration > 0 {
		out.PercentPlayed = fmt.Sprintf("%d%%", percent)
	}
	if tv == nil {
		return out
	}

	adapterView, owns := tv.PlaybackViewForSnapshot(ctx, view)
	if !owns {
		return out
	}
	if adapterView.Seek != nil {
		if adapterView.Seek.DurationMS > 0 {
			out.DurationMS = adapterView.Seek.DurationMS
		}
		if adapterView.Seek.OffsetMS >= 0 {
			out.OffsetMS = adapterView.Seek.OffsetMS
		}
	}
	out.ActionsEnabled = actionsEnabledFromAdapterView(adapterView)
	return out
}

func transportStateFromCore(s core.State) string {
	switch s {
	case core.StatePlaying:
		return "playing"
	case core.StatePaused:
		return "paused"
	default:
		return "stopped"
	}
}

func computeSeekFillPercent(pos, dur time.Duration) int {
	if dur <= 0 {
		return 0
	}
	percent := int((float64(pos) / float64(dur)) * 100)
	if percent < 0 {
		return 0
	}
	if percent > 100 {
		return 100
	}
	return percent
}

func clampMSNonNegative(v int) int {
	if v < 0 {
		return 0
	}
	return v
}

func actionsEnabledFromAdapterView(view adapters.PlaybackBannerAdapterView) ActionsEnabled {
	var out ActionsEnabled
	for _, action := range view.Actions {
		if !action.Enabled {
			continue
		}
		switch action.ID {
		case adapters.PlaybackActionPrevious:
			out.Previous = true
		case adapters.PlaybackActionNext:
			out.Next = true
		case adapters.PlaybackActionPause, adapters.PlaybackActionResume:
			out.PauseResume = true
		case adapters.PlaybackActionStop:
			out.Stop = true
		case adapters.PlaybackActionReplay:
			out.Replay = true
		}
	}
	out.Seek = view.Seek != nil && view.Seek.Enabled
	return out
}

// vfdTiersFromView maps the adapter-composed DisplayMetadata onto the
// VFD's three rows. Primary falls back to the legacy Title so adapters
// that have not yet populated DisplayMetadata still show their label.
func vfdTiersFromView(view core.StatusHomeView) (primary, secondary, tertiary string) {
	primary = view.Display.Primary
	if primary == "" {
		primary = view.Title
	}
	return primary, view.Display.Secondary, view.Display.Tertiary
}

// vfdLegendText is lit while the display carries a message from the bridge
// (STANDBY, CAST FAILED) rather than something that is playing.
const vfdLegendText = "text"

// vfdLegendsFromView lights TITLE for the headline row plus the legend for
// each lower row that has text and a known kind.
func vfdLegendsFromView(view core.StatusHomeView) string {
	legends := "title"
	if view.Display.Secondary != "" && view.Display.SecondaryTag != "" {
		legends += " " + string(view.Display.SecondaryTag)
	}
	if view.Display.Tertiary != "" && view.Display.TertiaryTag != "" {
		legends += " " + string(view.Display.TertiaryTag)
	}
	return legends
}

// formatPlaybackPosition renders the current position. Negative durations
// clamp to "00:00"; non-negative durations truncate to whole seconds.
// Below one hour → "MM:SS"; >= one hour → "H:MM:SS" (single-digit hours
// for < 10h; multi-digit hours expand naturally via %d).
func formatPlaybackPosition(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return formatPlaybackClock(d)
}

// formatPlaybackDuration renders the total duration. d <= 0 means
// "unknown" per spec §"Field mapping" and renders as "--:--"; positive
// durations use the same MM:SS / H:MM:SS formatting as position.
func formatPlaybackDuration(d time.Duration) string {
	if d <= 0 {
		return "--:--"
	}
	return formatPlaybackClock(d)
}

// formatPlaybackClock is the shared MM:SS / H:MM:SS formatter. d is
// assumed non-negative — callers clamp.
func formatPlaybackClock(d time.Duration) string {
	total := int(d / time.Second)
	hours := total / 3600
	minutes := (total / 60) % 60
	seconds := total % 60
	if hours > 0 {
		// Single-digit hours per spec example ("1:04:05"). %d (not %02d)
		// for the hours component; minutes/seconds always two digits.
		return fmt.Sprintf("%d:%02d:%02d", hours, minutes, seconds)
	}
	return fmt.Sprintf("%02d:%02d", minutes, seconds)
}
