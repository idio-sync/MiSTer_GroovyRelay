package ffmpeg

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// CropRect is a locked crop window produced by Task 5.4's probe pass.
// When non-nil (auto mode) it replaces the default pad-to-fit behaviour.
type CropRect struct {
	W, H, X, Y int
}

type VisualizerMode string

const (
	VisualizerModeRetroAnalyzer     VisualizerMode = "retro_analyzer"
	VisualizerModeOscilloscopeWave  VisualizerMode = "oscilloscope_wave"
	VisualizerModeStereoScope       VisualizerMode = "stereo_scope"
	VisualizerModeVUCabinet         VisualizerMode = "vu_cabinet"
	VisualizerModeSpectrumWaterfall VisualizerMode = "spectrum_waterfall"
	VisualizerModeRasterPulse       VisualizerMode = "raster_pulse"
	VisualizerModeCoverVU           VisualizerMode = "cover_vu"
	VisualizerModeCoverSpectrum     VisualizerMode = "cover_spectrum"
)

type VisualizerMetadata struct {
	Title       string
	Artist      string
	Album       string
	Duration    time.Duration
	ArtworkPath string
}

type VisualizerSpec struct {
	Enabled  bool
	Mode     VisualizerMode
	Metadata VisualizerMetadata

	// LiveTextDir, when non-empty, renders the title/artist/album lines
	// from text files in this directory (see WriteVisualizerText) that
	// drawtext reloads every frame, so a live source can change them
	// mid-session without restarting the pipeline. The files must exist
	// before the pipeline spawns and must never be removed while it runs:
	// drawtext aborts the graph when a reload fails.
	LiveTextDir string

	// DrawTextAvailable is populated by ffmpeg.Spawn after probing the
	// resolved FFmpeg binary. BuildCommand stays pure and renders bars-only
	// when this is false.
	DrawTextAvailable        bool
	RequiredFiltersAvailable bool
}

// PipelineSpec is the full set of knobs the filter-chain/command builder needs.
// Callers (the control plane) construct one PipelineSpec per playback session
// and hand it to Spawn.
type PipelineSpec struct {
	InputURL     string
	InputHeaders map[string]string // for Plex transcode URL tokens
	SeekSeconds  float64
	UseSSSeek    bool         // true on direct-play (pass -ss); false on transcode (offset is in URL)
	SourceProbe  *ProbeResult // includes first audio stream presence/rate when available

	// AudioInputURL, when non-empty, makes ffmpeg take a SECOND -i input
	// for audio-only. This is the YouTube DASH path: yt-dlp returns a
	// video-only stream URL and an audio-only stream URL, and the bridge
	// muxes them via `-map 0:v -map 1:a`. Empty string preserves the
	// single-input behavior used by Plex and progressive (pre-merged)
	// YouTube formats. AudioInputHeaders apply only to the second input.
	AudioInputURL       string
	AudioInputHeaders   map[string]string
	SuppressAudioOutput bool
	CaptureInput        CaptureInputSpec

	OutputWidth  int
	OutputHeight int
	FieldOrder   string // "tff" | "bff"
	// OutputFpsExpr is the ffmpeg "fps=" filter argument the pipeline
	// uses to coerce source content to the modeline's field cadence.
	// "60000/1001" for NTSC modes (any), "50/1" for PAL modes (any).
	// Empty string defaults to "60000/1001" so spec literals built by
	// hand in tests retain pre-multi-resolution behavior.
	OutputFpsExpr string
	AspectMode    string // "letterbox" | "zoom" | "auto"
	CropRect      *CropRect
	// InterlaceFilter is the vertical low-pass against interlace twitter:
	// "light", "full", or ""/"off" for none. The control plane sets it
	// only for interlaced modelines. See interlaceFilter.
	InterlaceFilter string
	// Picture is where the picture lands in the OutputWidth×OutputHeight
	// raster (the operator's CRT size/position calibration). The zero value
	// fills the raster. See pictureArea.
	Picture    PictureArea
	Visualizer VisualizerSpec

	SubtitleURL   string // deprecated; libass cannot fetch URLs. Use SubtitlePath.
	SubtitlePath  string // local filesystem path the filter graph passes to libass
	SubtitleIndex int

	AudioSampleRate int
	AudioChannels   int

	VideoPipePath string // "pipe:3", a named pipe path, or "-" for stdout
	AudioPipePath string // "pipe:4", etc.
	FFmpegPath    string // empty = "ffmpeg"

	// Policy gates how ffmpeg dereferences InputURL (and AudioInputURL
	// when set). Applied to BOTH inputs in the dual-input path so a DLNA
	// adapter that only validated the primary URL cannot leak the policy
	// at the secondary input. Zero value preserves historical argv shape.
	// See MediaInputPolicy in policy.go.
	//
	// Note: BlockedHeaders is NOT applied here. The caller (core.Manager)
	// is responsible for filtering InputHeaders / AudioInputHeaders before
	// they reach this struct so that BuildCommand stays a pure argv
	// builder over already-validated inputs (spec line 115 puts the
	// header filter at the core/FFmpeg boundary).
	Policy MediaInputPolicy
}

// audioOutputEnabled reports whether the ffmpeg command should emit the s16le
// audio output. Production callers always provide SourceProbe, so clips with
// no audio stream naturally degrade to video-only instead of failing on
// `-map 0:a:0`.
//
// When AudioInputURL is set (DASH dual-stream path), audio is unconditionally
// enabled: the existence of a separately-resolved audio URL is itself the
// signal that the source has audio, and SourceProbe (which sees only the
// video-only DASH stream) cannot tell us so.
func audioOutputEnabled(s PipelineSpec) bool {
	if s.SuppressAudioOutput {
		return false
	}
	if s.AudioSampleRate <= 0 || s.AudioChannels <= 0 {
		return false
	}
	if s.AudioInputURL != "" {
		return true
	}
	if s.SourceProbe != nil && s.SourceProbe.AudioRate <= 0 {
		return false
	}
	return true
}

func audioInputMap(s PipelineSpec) string {
	if s.AudioInputURL != "" {
		return "1:a:0"
	}
	return "0:a:0"
}

func visualizerAudioInputMap(s PipelineSpec) string {
	return audioInputMap(s)
}

// PictureArea is a picture rectangle in output-raster pixels and full-frame
// lines. X/Y may be negative, and X+W / Y+H may exceed the raster, when the
// picture is shifted partly off-screen; the off-raster part is cropped.
type PictureArea struct {
	X, Y, W, H int
}

// audioGapFilter writes silence wherever the source's audio timestamps have a
// gap, including before a late first sample. The s16le output carries no
// timestamps and the data plane pairs it with video by position, so an
// unfilled gap would make all later audio play early.
const audioGapFilter = "aresample=async=1:first_pts=0"

// pictureArea resolves s.Picture, treating an empty rect as the full raster.
func pictureArea(s PipelineSpec) PictureArea {
	if s.Picture.W <= 0 || s.Picture.H <= 0 {
		return PictureArea{W: s.OutputWidth, H: s.OutputHeight}
	}
	return s.Picture
}

// picturePlacement returns the filters that place a picture already scaled
// to pictureArea(s).W×H into the output raster: crop whatever an offset
// pushed off-raster, then pad the rest with black. Nil when the picture
// fills the raster exactly, so the default chain is unchanged.
func picturePlacement(s PipelineSpec) []string {
	a := pictureArea(s)
	if a == (PictureArea{W: s.OutputWidth, H: s.OutputHeight}) {
		return nil
	}
	x0, y0 := max(a.X, 0), max(a.Y, 0)
	x1, y1 := min(a.X+a.W, s.OutputWidth), min(a.Y+a.H, s.OutputHeight)
	if x1 <= x0 || y1 <= y0 {
		return nil // entirely off-raster; config bounds rule this out
	}
	var out []string
	if x0 != a.X || y0 != a.Y || x1 != a.X+a.W || y1 != a.Y+a.H {
		out = append(out, fmt.Sprintf("crop=%d:%d:%d:%d", x1-x0, y1-y0, x0-a.X, y0-a.Y))
	}
	return append(out, fmt.Sprintf("pad=w=%d:h=%d:x=%d:y=%d:color=black", s.OutputWidth, s.OutputHeight, x0, y0))
}

// visibleDARNum / visibleDARDen describe the displayed aspect of the output
// buffer on the target CRT. All four shipped modelines drive a 15 kHz analog
// CRT whose visible area is 4:3, so the 720×N output buffer is rendered with
// non-square pixels (8:9 PAR for NTSC 480i, etc.) and undoes any horizontal
// stretch we apply in the filter chain. To get correct aspect on screen the
// source is fitted by its display aspect relative to 4:3, not to the raster's
// W:H. See displayAspectFitScale.
//
// v1 hardcodes 4:3 because every shipped preset is a 4:3 CRT preset; if we
// ever need to support 16:9 NTSC monitors or non-4:3 arcade tubes this would
// become a per-modeline or per-bridge config knob.
const (
	visibleDARNum = 4
	visibleDARDen = 3
)

// cropFilter renders the locked crop rect. When the probed frame size is
// known, the rect is expressed as a fraction of the current input (iw/ih) so
// a mid-stream resolution change scales the crop instead of failing the graph
// reconfigure: Twitch's stitched pre-roll is 1080p, so the probe locks a
// 1920x1080 rect that no longer fits the 720p live stream after the ad.
func cropFilter(r CropRect, probe *ProbeResult) string {
	if probe == nil || probe.Width <= 0 || probe.Height <= 0 {
		return fmt.Sprintf("crop=%d:%d:%d:%d", r.W, r.H, r.X, r.Y)
	}
	w, h := probe.Width, probe.Height
	return fmt.Sprintf("crop=iw*%d/%d:ih*%d/%d:iw*%d/%d:ih*%d/%d",
		r.W, w, r.H, h, r.X, w, r.Y, h)
}

// logicalCanvas returns the square-pixel (W,H) the visualizer is drawn on
// before its anamorphic stretch to (OutputWidth, OutputHeight). Video sources
// skip it and scale straight to the raster. For NTSC 480i
// (480 high) it returns (640, 480); for NTSC 240p (240 high) it returns
// (320, 240); PAL 576i (576 high) → (768, 576); PAL 288p (288 high) → (384,
// 288). All four are even on both axes so subsequent scale/pad/crop don't
// need fractional-pixel rounding.
func logicalCanvas(outputHeight int) (int, int) {
	w := outputHeight * visibleDARNum / visibleDARDen
	if w%2 != 0 {
		w++
	}
	return w, outputHeight
}

// buildFilterChain assembles the comma-delimited ffmpeg `-vf` expression.
//
// Contract: the chain emits full-height progressive BGR24 frames at the
// modeline's field cadence (PipelineSpec.OutputFpsExpr; defaults to 59.94 Hz).
// For interlaced output modes the data plane row-stripes those frames into one
// 720x240 field per tick, mirroring the approach used by working MiSTerCast /
// Mistglow senders. We intentionally avoid ffmpeg's interlace/separatefields
// path here because it has proven less interoperable with the Groovy receiver.
//
// Order is load-bearing:
//  1. bwdif (only if interlaced source) → one progressive frame per input field.
//  2. crop/scale/pad for aspect mode, straight into OutputWidth×OutputHeight
//     (or the calibrated picture area's size).
//  3. subtitle burn-in on the fitted picture, then placement of the
//     picture area in the raster, then the interlace low-pass.
//  4. format=bgr24, then fps=<OutputFpsExpr> → normalize every source to the
//     modeline's field cadence. fps runs last because it duplicates frames
//     (2.5x for film); any filter after it would redo identical work per
//     duplicate (~39% more total ffmpeg CPU on 1080p24 film).
//
// The aspect fit treats the picture area as a 4:3 screen whatever its pixel
// dimensions, so a 4:3 source fills it exactly and a 16:9 source gets correct
// top/bottom letterbox bars. The picture is resampled once: going through a
// square-pixel canvas first (640 wide at 480i, 320 at 240p) would discard
// horizontal detail the 720-wide raster can show.
func buildFilterChain(s PipelineSpec) string {
	var filters []string

	// 1. Deinterlace source if needed. send_field = 1 output frame per
	//    input field, so a 60i source keeps its 59.94 distinct moments per
	//    second: the data plane blits one output frame per field tick, and
	//    send_frame + fps doubling would repeat every frame (half the
	//    motion, visible judder on sports/broadcast/video-shot material).
	//    50i sources become 50p, which fps then maps to the field rate.
	if s.SourceProbe != nil && s.SourceProbe.Interlaced {
		filters = append(filters, "bwdif=mode=send_field")
	}

	// 2. Aspect / crop into the picture area. The fit is
	//    computed from the source's display aspect (ffmpeg's `dar` =
	//    iw/ih*sar) rather than its storage dimensions: anamorphic sources
	//    (DVD 720x480 at SAR 32:27 or 8:9, HDV 1440x1080 at 4:3) otherwise
	//    land at the wrong aspect. The crop rect is in storage pixels, so it
	//    runs first and leaves SAR intact for the fit.
	area := pictureArea(s)
	sar := displaySampleAspect(area.W, area.H)
	switch {
	case s.AspectMode == "auto" && s.CropRect != nil:
		filters = append(filters,
			cropFilter(*s.CropRect, s.SourceProbe),
			displayAspectFitScale(area.W, area.H, "min"),
			sar,
			fmt.Sprintf("pad=w=%d:h=%d:x=(ow-iw)/2:y=(oh-ih)/2:color=black", area.W, area.H),
		)
	case s.AspectMode == "zoom":
		filters = append(filters,
			displayAspectFitScale(area.W, area.H, "max"),
			sar,
			fmt.Sprintf("crop=%d:%d", area.W, area.H),
		)
	default: // letterbox, or auto with no probed rect yet
		filters = append(filters,
			displayAspectFitScale(area.W, area.H, "min"),
			sar,
			fmt.Sprintf("pad=w=%d:h=%d:x=(ow-iw)/2:y=(oh-ih)/2:color=black", area.W, area.H),
		)
	}

	// 3. Subtitle burn-in on the fitted picture. Only filesystem paths
	//    work for libass; URL-sourced captions must be downloaded by the
	//    adapter first. Burning after the fit renders glyphs at the
	//    raster's resolution and lets them use the letterbox bars.
	if s.SubtitlePath != "" {
		filters = append(filters,
			fmt.Sprintf("subtitles=filename='%s':si=%d", escapeSubtitlePath(s.SubtitlePath), s.SubtitleIndex))
	}

	// 3a. Place the calibrated picture in the raster. After subtitles so
	//     they stay inside the picture the CRT actually shows.
	filters = append(filters, picturePlacement(s)...)

	// 3b. Interlace anti-twitter low-pass, after subtitles and placement
	//     so burned-in text and the picture's edge are filtered too.
	if f := interlaceFilter(s.InterlaceFilter); f != "" {
		filters = append(filters, f)
	}

	// 4. Convert to the wire pixel format at source rate, then normalize to
	//    the modeline's field cadence. The data plane treats each output
	//    frame as the source for one field tick. NTSC presets emit
	//    "fps=60000/1001"; PAL presets emit "fps=50/1". Empty OutputFpsExpr
	//    defaults to NTSC for back-compat with hand-built specs in tests.
	fpsExpr := s.OutputFpsExpr
	if fpsExpr == "" {
		fpsExpr = "60000/1001"
	}
	filters = append(filters, "format=bgr24", "fps="+fpsExpr)

	return strings.Join(filters, ",")
}

// displayAspectFitScale returns a scale step that sizes the source by its
// display aspect into a w×h box shown at 4:3: bound="min" fits inside the box
// (letterbox/pillarbox), bound="max" covers it (zoom; caller crops). Unlike
// force_original_aspect_ratio, which fits by storage dimensions, `dar`
// includes the sample aspect ratio (ffmpeg treats an unknown SAR as 1:1).
// round() rather than trunc() keeps an exact-aspect source from losing a
// pixel to float error (a 4:3 DVD must fill 720x480, not 718x480).
func displayAspectFitScale(w, h int, bound string) string {
	return fmt.Sprintf("scale=w='%s(%d,2*round(%d*dar*%d/%d))':h='%s(%d,2*round(%d*%d/dar/%d))'",
		bound, w, w, visibleDARDen, 2*visibleDARNum,
		bound, h, h, visibleDARNum, 2*visibleDARDen)
}

// displaySampleAspect returns the setsar step labelling a w×h picture that is
// shown at 4:3 (8/9 for 720×480), for later filters that read the aspect.
func displaySampleAspect(w, h int) string {
	num, den := h*visibleDARNum, w*visibleDARDen
	a, b := num, den
	for b != 0 {
		a, b = b, a%b
	}
	if a == 0 {
		return "setsar=1"
	}
	return fmt.Sprintf("setsar=%d/%d", num/a, den/a)
}

// interlaceFilter returns the vertical low-pass for an interlaced CRT, or ""
// for none. A 1-line horizontal edge lives in one field and flashes at half
// the field rate ("twitter"): burned-in subtitles, visualizer text, thin
// lines in animation, native 480-line sources that are never scaled. The
// classic fix (console "deflicker", TV encoders) spreads each line into
// its neighbours so both fields carry it:
//
//	light: 1-6-1 — halves 1-line flicker, barely softer
//	full:  1-2-1 — removes 1-line flicker, visibly softer
//
// convolution normalizes by the kernel sum when rdiv is unset.
func interlaceFilter(mode string) string {
	var k string
	switch mode {
	case "light":
		k = "0 1 0 0 6 0 0 1 0"
	case "full":
		k = "0 1 0 0 2 0 0 1 0"
	default:
		return ""
	}
	return fmt.Sprintf("convolution=0m='%[1]s':1m='%[1]s':2m='%[1]s'", k)
}

func escapeSubtitlePath(p string) string {
	return escapeSubtitlePathFor(runtime.GOOS, p)
}

func escapeSubtitlePathFor(goos, p string) string {
	if goos == "windows" {
		p = strings.ReplaceAll(p, `\`, "/")
	}
	p = strings.ReplaceAll(p, `\`, `\\`)
	p = strings.ReplaceAll(p, `'`, `'\''`)
	return p
}

func escapeFilterPath(p string) string {
	return escapeFilterPathFor(runtime.GOOS, p)
}

// escapeFilterPathFor escapes a filesystem path for a single-quoted filter
// option such as drawtext `textfile='...'`. The filtergraph layer strips the
// quotes, then the filter's own option parser splits on `:` and consumes
// backslashes, so a Windows drive colon must reach it as `\:`.
func escapeFilterPathFor(goos, p string) string {
	if goos == "windows" {
		p = strings.ReplaceAll(p, `\`, "/")
	}
	p = strings.ReplaceAll(p, `\`, `\\`)
	p = strings.ReplaceAll(p, ":", `\:`)
	p = strings.ReplaceAll(p, `'`, `'\''`)
	return p
}

// escapeFilterText escapes user-supplied metadata for inclusion inside a
// drawtext `text='...'` value, which crosses three parsers in turn:
//
//  1. The filtergraph parser copies the single-quoted region literally and
//     drops the quotes, so `'` must close the quote, emit `\'`, and reopen:
//     `'\''`. Bracket / comma / semicolon are inert inside the quotes.
//  2. drawtext's option parser then consumes backslash escapes, ends the
//     value at `:`, and treats a bare `'` as a quote, so `\`, `:`, and `'`
//     each need a backslash here.
//  3. drawtext's text expansion consumes backslash escapes again and reads
//     `%` as the start of `%{...}`, so `\` and `%` need one more.
//
// Hence `\` → `\\\\`, `%` → `\\%`, `:` → `\:`, and `'` → `\'\''`.
func escapeFilterText(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\r', '\n', '\t':
			b.WriteByte(' ')
		case '\'':
			b.WriteString(`\'\''`)
		case '\\':
			b.WriteString(`\\\\`)
		case ':':
			b.WriteString(`\:`)
		case '%':
			b.WriteString(`\\%`)
		default:
			if r < 0x20 {
				b.WriteByte(' ')
				continue
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

const (
	visualizerTextRoleArtist   = "artist"
	visualizerTextRoleTitle    = "title"
	visualizerTextRoleAlbum    = "album"
	visualizerTextRoleProgress = "progress"
)

const (
	visualizerMetadataColor = "0x9dff9d"
	visualizerAlbumColor    = "0x7fdc7f"
	visualizerProgressColor = "0x70c870"
)

type visualizerTextLine struct {
	Text        string
	Role        string
	FontSize    int
	FontColor   string
	X           string
	Y           string
	WindowWidth int
	Marquee     bool
	// File, when set, makes the line render the contents of this text
	// file (reloaded every frame) instead of Text.
	File string
}

type visualizerOverlayLayout struct {
	SideMargin    int
	MetadataX     int
	MetadataWidth int
	MetadataY     []string
	ProgressX     string
	ProgressY     string
	ShowProgress  bool
}

func clampInt(v, min, max int) int {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

func visualizerLayoutFor(mode VisualizerMode, logicalW int) visualizerOverlayLayout {
	sideMargin := 24
	if logicalW < 640 {
		sideMargin = 16
	}
	progressReserve := clampInt((logicalW*35+50)/100, 128, 240)
	metadataWidth := logicalW - sideMargin - progressReserve
	showProgress := metadataWidth >= 160
	if !showProgress {
		metadataWidth = logicalW - sideMargin*2
		if metadataWidth < 0 {
			metadataWidth = 0
		}
	}
	layout := visualizerOverlayLayout{SideMargin: sideMargin, MetadataX: sideMargin, MetadataWidth: metadataWidth, ShowProgress: showProgress}
	switch mode {
	case VisualizerModeStereoScope:
		layout.MetadataY = []string{"h-88", "h-64", "h-40"}
	default:
		layout.MetadataY = []string{"24", "48", "72"}
	}
	if showProgress {
		layout.ProgressX = fmt.Sprintf("w-tw-%d", sideMargin)
		layout.ProgressY = layout.MetadataY[0]
	}
	return layout
}

func visualizerMetadataLine(layout visualizerOverlayLayout, role, text, y string, fontSize int, color string) visualizerTextLine {
	return visualizerTextLine{Text: strings.ToUpper(strings.TrimSpace(text)), Role: role, FontSize: fontSize, FontColor: color, X: fmt.Sprintf("%d", layout.MetadataX), Y: y, WindowWidth: layout.MetadataWidth, Marquee: true}
}

func visualizerLiveLine(layout visualizerOverlayLayout, role, file, y string, fontSize int, color string) visualizerTextLine {
	line := visualizerMetadataLine(layout, role, "", y, fontSize, color)
	line.File = file
	return line
}

func visualizerTextLines(s PipelineSpec) []visualizerTextLine {
	md := s.Visualizer.Metadata
	logicalW, _ := logicalCanvas(s.OutputHeight)
	layout := visualizerLayoutFor(s.Visualizer.Mode, logicalW)
	lines := make([]visualizerTextLine, 0, 4)
	if dir := s.Visualizer.LiveTextDir; dir != "" {
		// Live text reserves all three slots: which lines are blank can
		// change mid-session, so the layout cannot collapse around them.
		lines = append(lines,
			visualizerLiveLine(layout, visualizerTextRoleTitle, filepath.Join(dir, VisualizerTitleFile), layout.MetadataY[0], 20, visualizerMetadataColor),
			visualizerLiveLine(layout, visualizerTextRoleArtist, filepath.Join(dir, VisualizerArtistFile), layout.MetadataY[1], 20, visualizerMetadataColor),
			visualizerLiveLine(layout, visualizerTextRoleAlbum, filepath.Join(dir, VisualizerAlbumFile), layout.MetadataY[2], 18, visualizerAlbumColor),
		)
		return lines
	}
	y := 0
	title := strings.TrimSpace(md.Title)
	if title == "" {
		title = "Now Playing"
	}
	lines = append(lines, visualizerMetadataLine(layout, visualizerTextRoleTitle, title, layout.MetadataY[y], 20, visualizerMetadataColor))
	y++
	if artist := strings.TrimSpace(md.Artist); artist != "" {
		lines = append(lines, visualizerMetadataLine(layout, visualizerTextRoleArtist, artist, layout.MetadataY[y], 20, visualizerMetadataColor))
		y++
	}
	if album := strings.TrimSpace(md.Album); album != "" {
		lines = append(lines, visualizerMetadataLine(layout, visualizerTextRoleAlbum, album, layout.MetadataY[y], 18, visualizerAlbumColor))
	}
	if md.Duration > 0 && layout.ShowProgress {
		lines = append(lines, visualizerTextLine{Text: "%{pts\\:hms} / " + formatDurationClock(md.Duration), Role: visualizerTextRoleProgress, FontSize: 16, FontColor: visualizerProgressColor, X: layout.ProgressX, Y: layout.ProgressY})
	}
	return lines
}

func visualizerDrawText(line visualizerTextLine) string {
	return escapeFilterText(line.Text)
}

// visualizerProgressText preserves the %{pts\:hms} expression at the head
// of a progress line (drawtext evaluates it as a runtime timestamp), while
// escaping any user-supplied tail (the formatted clock string) so colons
// in the clock don't terminate the drawtext value.
func visualizerProgressText(line visualizerTextLine) string {
	const prefix = "%{pts\\:hms} / "
	if strings.HasPrefix(line.Text, prefix) {
		return prefix + escapeFilterText(strings.TrimPrefix(line.Text, prefix))
	}
	return visualizerDrawText(line)
}

func visualizerLineLayerHeight(fontSize int) int {
	return fontSize + 4
}

func visualizerMarqueeX(line visualizerTextLine) string {
	if !line.Marquee {
		return line.X
	}
	return fmt.Sprintf("if(lte(tw,%d),0,-mod(max(t-1.5,0)*24,tw+24))", line.WindowWidth)
}

func visualizerLineLayerFilter(line visualizerTextLine, idx int) string {
	// expansion=none keeps file contents literal, so WriteVisualizerText
	// needs no drawtext escaping.
	source := fmt.Sprintf("text='%s'", visualizerDrawText(line))
	if line.File != "" {
		source = fmt.Sprintf("textfile='%s':reload=1:expansion=none", escapeFilterPath(line.File))
	}
	return fmt.Sprintf(
		"color=c=black@0.0:s=%dx%d,format=rgba,drawtext=%s:x='%s':y=0:fontsize=%d:fontcolor=%s:box=1:boxcolor=0x00000099[vizline%d]",
		line.WindowWidth,
		visualizerLineLayerHeight(line.FontSize),
		source,
		visualizerMarqueeX(line),
		line.FontSize,
		line.FontColor,
		idx,
	)
}

func visualizerOverlayY(line visualizerTextLine) string {
	if strings.HasPrefix(line.Y, "h-") {
		return "H-" + strings.TrimPrefix(line.Y, "h-")
	}
	return line.Y
}

func visualizerOverlayFilter(base string, line visualizerTextLine, idx int, next string) string {
	return fmt.Sprintf("[%s][vizline%d]overlay=x=%s:y=%s:format=auto[%s]", base, idx, line.X, visualizerOverlayY(line), next)
}

func visualizerProgressFilter(base string, line visualizerTextLine, next string) string {
	return fmt.Sprintf(
		"[%s]drawtext=text='%s':x=%s:y=%s:fontsize=%d:fontcolor=%s:box=1:boxcolor=0x00000099[%s]",
		base,
		visualizerProgressText(line),
		line.X,
		line.Y,
		line.FontSize,
		line.FontColor,
		next,
	)
}

func formatDurationClock(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	total := int(d.Round(time.Second).Seconds())
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

func RequiredVisualizerFilters(mode VisualizerMode) []string {
	switch mode {
	case VisualizerModeRetroAnalyzer:
		return []string{"showfreqs"}
	case VisualizerModeOscilloscopeWave:
		return []string{"showwaves"}
	case VisualizerModeStereoScope:
		return []string{"avectorscope"}
	case VisualizerModeVUCabinet:
		return []string{"showvolume", "scale", "pad", "drawbox", "drawgrid"}
	case VisualizerModeSpectrumWaterfall:
		return []string{"showspectrum"}
	case VisualizerModeRasterPulse:
		return []string{"showwaves", "format", "split", "hflip", "blend"}
	case VisualizerModeCoverVU:
		return []string{"showvolume", "color", "fps", "format", "scale", "crop", "overlay"}
	case VisualizerModeCoverSpectrum:
		return []string{"showfreqs", "color", "fps", "format", "scale", "crop", "overlay"}
	default:
		return nil
	}
}

func RequiredVisualizerOverlayFilters() []string {
	return []string{"color", "drawtext", "overlay"}
}

func isSupportedVisualizerMode(mode VisualizerMode) bool {
	return len(RequiredVisualizerFilters(mode)) > 0
}

func visualizerCoreGraph(mode VisualizerMode, audioMap string, logicalW, logicalH int) (string, string) {
	switch mode {
	case VisualizerModeRetroAnalyzer:
		return fmt.Sprintf("[%s]showfreqs=s=%dx%d:mode=bar:ascale=log:fscale=log:colors=0x70ff70[viz0]", audioMap, logicalW, logicalH), "viz0"
	case VisualizerModeOscilloscopeWave:
		return fmt.Sprintf("[%s]showwaves=s=%dx%d:mode=line:colors=0x58e8ff[viz0]", audioMap, logicalW, logicalH), "viz0"
	case VisualizerModeStereoScope:
		return fmt.Sprintf("[%s]avectorscope=s=%dx%d:mode=lissajous:draw=line:scale=lin:swap=0,format=rgba[viz0]", audioMap, logicalW, logicalH), "viz0"
	case VisualizerModeVUCabinet:
		meterH := logicalH / 5
		if meterH < 24 {
			meterH = 24
		}
		return fmt.Sprintf("[%s]showvolume=w=%d:h=%d:f=0.95:b=4:t=0:v=0:o=h:s=2:p=0.20:m=r:ds=lin:dm=0.7:dmc=0xfff06b,scale=w=%d:h=%d:force_original_aspect_ratio=decrease,pad=w=%d:h=%d:x=(ow-iw)/2:y=(oh-ih)/2:color=0x05050a,drawbox=x=8:y=8:w=iw-16:h=ih-16:color=0x29ffc6@0.65:t=2,drawgrid=w=iw/8:h=ih/4:t=1:c=0x29ffc6@0.18[viz0]", audioMap, logicalW-64, meterH, logicalW, logicalH, logicalW, logicalH), "viz0"
	case VisualizerModeSpectrumWaterfall:
		return fmt.Sprintf("[%s]showspectrum=s=%dx%d:slide=scroll:mode=combined:color=intensity:scale=cbrt:fscale=log:overlap=0.5:saturation=1.4:legend=0,format=rgba[viz0]", audioMap, logicalW, logicalH), "viz0"
	case VisualizerModeRasterPulse:
		return fmt.Sprintf("[%s]showwaves=s=%dx%d:mode=cline:colors=0x58e8ff|0xff4fd8:scale=sqrt,format=rgba,split[wave_a][wave_b];[wave_b]hflip[wave_flip];[wave_a][wave_flip]blend=all_mode=screen:all_opacity=0.70[viz0]", audioMap, logicalW, logicalH), "viz0"
	default:
		return "", ""
	}
}

func visualizerModeUsesArtwork(mode VisualizerMode) bool {
	return mode == VisualizerModeCoverVU || mode == VisualizerModeCoverSpectrum
}

func visualizerArtworkInput(s PipelineSpec) ([]string, string) {
	if !visualizerModeUsesArtwork(s.Visualizer.Mode) || s.Visualizer.Metadata.ArtworkPath == "" {
		return nil, ""
	}
	idx := 1
	if s.AudioInputURL != "" {
		idx = 2
	}
	return []string{"-loop", "1", "-i", s.Visualizer.Metadata.ArtworkPath}, fmt.Sprintf("%d:v:0", idx)
}

func coverSquareSize(logicalW, logicalH int) int {
	size := logicalH * 3 / 5
	if capW := logicalW - 64; capW > 0 && size > capW {
		size = capW
	}
	if size < 96 {
		size = 96
	}
	if size%2 != 0 {
		size--
	}
	return size
}

func coverArtBranch(label string, coverSize int, fpsExpr string) string {
	if label == "" {
		return fmt.Sprintf("color=c=0x101018:s=%dx%d,format=rgba[cover_art]", coverSize, coverSize)
	}
	return fmt.Sprintf("[%s]fps=%s,format=rgba,scale=w=%d:h=%d:force_original_aspect_ratio=increase,crop=%d:%d[cover_art]",
		label, fpsExpr, coverSize, coverSize, coverSize, coverSize)
}

func coverModeGraph(s PipelineSpec, mode VisualizerMode, logicalW, logicalH int, fpsExpr string) (string, string) {
	coverSize := coverSquareSize(logicalW, logicalH)
	_, artworkLabel := visualizerArtworkInput(s)
	margin := 24
	if logicalW < 640 {
		margin = 16
	}
	coverX := margin
	coverY := (logicalH - coverSize) / 2
	meterX := coverX + coverSize + margin
	meterW := logicalW - meterX - margin
	meterH := coverSize
	if meterW < 96 {
		meterX = margin
		meterW = logicalW - margin*2
		meterH = logicalH / 4
		if meterH < 48 {
			meterH = 48
		}
	}
	parts := []string{
		fmt.Sprintf("color=c=0x05050a:s=%dx%d,format=rgba[cover_bg]", logicalW, logicalH),
		coverArtBranch(artworkLabel, coverSize, fpsExpr),
		fmt.Sprintf("[cover_bg][cover_art]overlay=x=%d:y=%d:format=auto[cover_base]", coverX, coverY),
	}
	audioMap := visualizerAudioInputMap(s)
	switch mode {
	case VisualizerModeCoverVU:
		vH := meterH / 4
		if vH < 32 {
			vH = 32
		}
		parts = append(parts,
			fmt.Sprintf("[%s]showvolume=w=%d:h=%d:f=0.95:b=4:t=0:v=0:o=h:s=2:p=0.20:m=r:ds=lin:dm=0.7:dmc=0xfff06b,scale=w=%d:h=%d:force_original_aspect_ratio=decrease,format=rgba[cover_meter]",
				audioMap, meterW, vH, meterW, meterH),
			fmt.Sprintf("[cover_base][cover_meter]overlay=x=%d:y=(H-h)/2:format=auto:shortest=1[viz0]", meterX),
		)
	case VisualizerModeCoverSpectrum:
		parts = append(parts,
			fmt.Sprintf("[%s]showfreqs=s=%dx%d:mode=bar:ascale=log:fscale=log:colors=0x70ff70|0xfff06b,format=rgba[cover_meter]",
				audioMap, meterW, meterH),
			fmt.Sprintf("[cover_base][cover_meter]overlay=x=%d:y=(H-h)/2:format=auto:shortest=1[viz0]", meterX),
		)
	}
	return strings.Join(parts, ";"), "viz0"
}

func buildVisualizerFilterChain(s PipelineSpec) (string, error) {
	if !isSupportedVisualizerMode(s.Visualizer.Mode) {
		return "", fmt.Errorf("unsupported visualizer mode %q", s.Visualizer.Mode)
	}
	if !s.Visualizer.RequiredFiltersAvailable {
		return "", fmt.Errorf("required visualizer filter unavailable for mode %q", s.Visualizer.Mode)
	}
	fpsExpr := s.OutputFpsExpr
	if fpsExpr == "" {
		fpsExpr = "60000/1001"
	}
	logicalW, logicalH := logicalCanvas(s.OutputHeight)
	var graph, label string
	if visualizerModeUsesArtwork(s.Visualizer.Mode) {
		graph, label = coverModeGraph(s, s.Visualizer.Mode, logicalW, logicalH, fpsExpr)
	} else {
		graph, label = visualizerCoreGraph(s.Visualizer.Mode, visualizerAudioInputMap(s), logicalW, logicalH)
	}
	if graph == "" || label == "" {
		return "", fmt.Errorf("unsupported visualizer mode %q", s.Visualizer.Mode)
	}
	parts := []string{graph}
	if s.Visualizer.DrawTextAvailable {
		lineLayer := 0
		for i, line := range visualizerTextLines(s) {
			next := fmt.Sprintf("viztext%d", i)
			if line.Role == visualizerTextRoleProgress {
				parts = append(parts, visualizerProgressFilter(label, line, next))
				label = next
				continue
			}
			parts = append(parts, visualizerLineLayerFilter(line, lineLayer))
			parts = append(parts, visualizerOverlayFilter(label, line, lineLayer, next))
			lineLayer++
			label = next
		}
	}
	area := pictureArea(s)
	tail := picturePlacement(s)
	if f := interlaceFilter(s.InterlaceFilter); f != "" {
		tail = append(tail, f)
	}
	tail = append(tail, "format=bgr24")
	parts = append(parts, fmt.Sprintf("[%s]fps=%s,scale=w=%d:h=%d,%s[visualizer_video]",
		label, fpsExpr, area.W, area.H, strings.Join(tail, ",")))
	return strings.Join(parts, ";"), nil
}

func ffmpegPathFor(s PipelineSpec) string {
	if s.FFmpegPath != "" {
		return s.FFmpegPath
	}
	return "ffmpeg"
}

// BuildCommand returns a ready-to-run *exec.Cmd for the pipeline described by
// s. The caller is responsible for wiring up the platform stream transport
// before starting the command.
//
// Seeking:
//   - Transcode path: the transcode URL encodes `offset=` server-side; do NOT
//     pass -ss. Caller sets UseSSSeek=false.
//   - Direct-play path: pass -ss <seconds> BEFORE -i so ffmpeg fast-seeks the
//     container. Caller sets UseSSSeek=true.
//
// Dual-input (DASH) path:
//
//	When s.AudioInputURL is non-empty, ffmpeg is invoked with TWO -i inputs:
//	the video-only stream as input 0 and the audio-only stream as input 1.
//	The audio output then maps `-map 1:a:0` instead of `-map 0:a:0`. Each
//	input gets its own `-headers` block (yt-dlp may return different
//	User-Agent / Origin / cookies per stream). On the direct-play seek
//	path, `-ss` is repeated before each `-i` so both streams seek to the
//	same offset and stay in sync.
func BuildCommand(ctx context.Context, s PipelineSpec) *exec.Cmd {
	args := []string{
		"-hide_banner",
		"-loglevel", "warning",
		"-fflags", "+genpts",
	}

	dualInput := s.AudioInputURL != ""

	// Input 0 (video). On direct-play seek, -ss precedes -i for fast-seek.
	// Policy flags must immediately precede their input (FFmpeg input
	// options apply to the next -i), so they go AFTER -ss but BEFORE
	// -headers / -i. When Policy is the zero value, Apply is a no-op
	// and argv is identical to the pre-policy implementation.
	if s.UseSSSeek && s.SeekSeconds > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", s.SeekSeconds))
	}
	if s.CaptureInput.Enabled {
		args = appendCaptureInputArgs(args, s.CaptureInput)
	} else {
		args = s.Policy.Apply(args)
		args = appendHeadersArg(args, s.InputHeaders)
		args = append(args, "-i", s.InputURL)
	}

	// Input 1 (audio), DASH path only. Repeat -ss before this -i so the
	// audio stream starts at the same offset as video — without it the two
	// streams would drift on every seek. Policy flags repeat too so the
	// secondary input is constrained identically.
	if dualInput {
		if s.UseSSSeek && s.SeekSeconds > 0 {
			args = append(args, "-ss", fmt.Sprintf("%.3f", s.SeekSeconds))
		}
		args = s.Policy.Apply(args)
		args = appendHeadersArg(args, s.AudioInputHeaders)
		args = append(args, "-i", s.AudioInputURL)
	}

	if s.Visualizer.Enabled {
		if artArgs, _ := visualizerArtworkInput(s); len(artArgs) > 0 {
			args = append(args, artArgs...)
		}
		audioMap := visualizerAudioInputMap(s)
		graph, err := buildVisualizerFilterChain(s)
		if err != nil {
			cmd := exec.CommandContext(ctx, ffmpegPathFor(s), "-version")
			cmd.Err = err
			return cmd
		}
		args = append(args,
			"-filter_complex", graph,
			"-map", "[visualizer_video]",
			"-pix_fmt", "bgr24",
			"-f", "rawvideo",
			s.VideoPipePath,
		)
		if audioOutputEnabled(s) {
			args = append(args,
				"-map", audioMap,
				"-af", audioGapFilter,
				"-ar", fmt.Sprintf("%d", s.AudioSampleRate),
				"-ac", fmt.Sprintf("%d", s.AudioChannels),
				"-f", "s16le",
				s.AudioPipePath,
			)
		}
		return exec.CommandContext(ctx, ffmpegPathFor(s), args...)
	}

	// Video output: raw full-height bgr24 progressive frames to the video
	// pipe. The data plane row-stripes these into interlaced fields when the
	// active modeline is interlaced. This matches the working MiSTerCast /
	// Mistglow senders' de facto wire byte order for Groovy mode 0
	// ("rgb888"), despite the historical name.
	args = append(args,
		"-map", "0:v:0",
		"-vf", buildFilterChain(s),
		"-pix_fmt", "bgr24",
		"-f", "rawvideo",
		s.VideoPipePath,
	)

	// Audio output: s16le PCM to the audio pipe. Omitted entirely when the
	// probe says the source has no audio stream; otherwise ffmpeg would fail
	// the session before any video is emitted.
	if audioOutputEnabled(s) {
		audioMap := audioInputMap(s)
		args = append(args,
			"-map", audioMap,
			"-af", audioGapFilter,
			"-ar", fmt.Sprintf("%d", s.AudioSampleRate),
			"-ac", fmt.Sprintf("%d", s.AudioChannels),
			"-f", "s16le",
			s.AudioPipePath,
		)
	}

	return exec.CommandContext(ctx, ffmpegPathFor(s), args...)
}

// appendHeadersArg formats `headers` into a single `-headers <CRLF-joined>`
// argv pair and appends it to args. Sorted by key for deterministic output
// (tests depend on this). Returns args unchanged when headers is empty —
// ffmpeg accepts no -headers and uses defaults.
func appendHeadersArg(args []string, headers map[string]string) []string {
	if len(headers) == 0 {
		return args
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		sb.WriteString(k)
		sb.WriteString(": ")
		sb.WriteString(headers[k])
		sb.WriteString("\r\n")
	}
	return append(args, "-headers", sb.String())
}
