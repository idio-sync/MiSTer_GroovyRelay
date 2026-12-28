package chassis

import (
	"bytes"
	"io/fs"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/adapters"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/core"
)

func readChassisCSS(t *testing.T) string {
	t.Helper()
	b, err := chassisStaticFS.ReadFile("static/chassis.css")
	if err != nil {
		t.Fatalf("ReadFile(static/chassis.css): %v", err)
	}
	return regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(b), "")
}

// oklchLuminance returns the WCAG relative luminance of an oklch colour.
func oklchLuminance(l, c, h float64) float64 {
	a, b := c*math.Cos(h*math.Pi/180), c*math.Sin(h*math.Pi/180)
	lc := math.Pow(l+0.3963377774*a+0.2158037573*b, 3)
	mc := math.Pow(l-0.1055613458*a-0.0638541728*b, 3)
	sc := math.Pow(l-0.0894841775*a-1.2914855480*b, 3)
	clip := func(v float64) float64 { return math.Max(0, math.Min(1, v)) }
	return 0.2126*clip(4.0767416621*lc-3.3077115913*mc+0.2309699292*sc) +
		0.7152*clip(-1.2684380046*lc+2.6097574011*mc-0.3413193965*sc) +
		0.0722*clip(-0.0041960863*lc-0.7034186147*mc+1.7076147010*sc)
}

// Text a person is meant to read is at least 9px. Only artwork, never
// lettering, may be smaller.
func TestChassisCSS_NoLetteringBelowNinePixels(t *testing.T) {
	t.Parallel()
	sized := regexp.MustCompile(`font(?:-size)?:[^;{}]*?\b([0-9.]+)px`)
	check := func(name, src string) {
		for _, m := range sized.FindAllStringSubmatch(src, -1) {
			if px, err := strconv.ParseFloat(m[1], 64); err == nil && px < 9 {
				t.Errorf("%s: %q is below the 9px floor", name, m[0])
			}
		}
	}
	check("chassis.css", readChassisCSS(t))
	names, err := fs.Glob(chassisTemplatesFS, "templates/*.html")
	if err != nil || len(names) == 0 {
		t.Fatalf("glob templates: %v (%d files)", err, len(names))
	}
	for _, name := range names {
		b, err := chassisTemplatesFS.ReadFile(name)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", name, err)
		}
		check(name, string(b))
	}
}

// The caption and secondary inks must reach 4.5:1 on the lit glass.
func TestChassisCSS_GlassInksAreReadable(t *testing.T) {
	t.Parallel()
	css := readChassisCSS(t)
	glass := oklchLuminance(0.14, 0.04, 175)
	for _, token := range []string{"--vfd-caption", "--vfd-dim"} {
		m := regexp.MustCompile(regexp.QuoteMeta(token) + `: oklch\(([0-9.]+) ([0-9.]+) ([0-9.]+)\);`).FindStringSubmatch(css)
		if m == nil {
			t.Errorf("%s must be an opaque oklch() colour, so its contrast does not depend on what is behind it", token)
			continue
		}
		var v [3]float64
		for i := range v {
			v[i], _ = strconv.ParseFloat(m[i+1], 64)
		}
		if ratio := (oklchLuminance(v[0], v[1], v[2]) + 0.05) / (glass + 0.05); ratio < 4.5 {
			t.Errorf("%s contrast on the glass = %.2f:1, want at least 4.5:1", token, ratio)
		}
	}
}

// --vfd-faded (about 1.5:1) is for unlit segments and legends, never captions.
func TestChassisCSS_CaptionsUseTheCaptionInk(t *testing.T) {
	t.Parallel()
	css := readChassisCSS(t)
	for _, sel := range []string{
		"body.receiver .meter-screen.meter-screen--compact .stat .k",
		"body.receiver .meter-screen--compact .meter-source-strip .key,\nbody.receiver .meter-screen--compact .meter-readout-line .key",
		"body.receiver .gonio .lbl",
		"body.receiver .gonio-wrap .gonio-lbl,\nbody.receiver .aux-lbl",
		"body.receiver .tr-vu .ch-lbl,\nbody.receiver .tr-vu .vu-phase .lbl,\nbody.receiver .tr-vu .vu-lufs .lbl",
		"body.receiver .tr-vu .vu-phase .scale",
		"body.receiver .vfd .vfd-queue-memory",
		"body.receiver .catalog-rail-group .count",
		"body.receiver .action-btn.ghost",
	} {
		if rule := cssRuleBlock(t, css, sel); !strings.Contains(rule, "color: var(--vfd-caption);") {
			t.Errorf("%q must use --vfd-caption: %s", sel, rule)
		}
	}
	meter, err := chassisTemplatesFS.ReadFile("templates/meter.html")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(meter, []byte("--vfd-faded")) {
		t.Error("meter.html still prints a caption in --vfd-faded")
	}
	if rule := cssRuleBlock(t, css, "body.receiver .source-cluster .lamp.unavailable .nameplate"); !strings.Contains(rule, "color: var(--silk-dim);") {
		t.Errorf("unconfigured sources keep a readable name: %s", rule)
	}
}

// Every labelled strip shares one label column, so content starts on one line.
func TestChassisCSS_StripsShareOneLabelColumn(t *testing.T) {
	t.Parallel()
	css := readChassisCSS(t)
	if !strings.Contains(css, "--strip-col: 96px;") || !strings.Contains(css, "--strip-gap: 14px;") {
		t.Error("chassis.css must define --strip-col: 96px and --strip-gap: 14px")
	}
	for _, sel := range []string{
		"body.receiver .transport-strip",
		"body.receiver .section-strip",
		"body.receiver .preset-strip,\nbody.receiver .preset-section",
		"body.receiver .history-section,\nbody.receiver .event-log-section",
		"body.receiver #catalog-drawer",
		"body.receiver .audio-strip",
	} {
		rule := cssRuleBlock(t, css, sel)
		if !strings.Contains(rule, "grid-template-columns: var(--strip-col) ") || !strings.Contains(rule, "gap: var(--strip-gap);") {
			t.Errorf("%q must use the shared label column and gap: %s", sel, rule)
		}
	}
	if m := regexp.MustCompile(`grid-template-columns: (?:(?:80|60|48)px (?:1fr|auto)|(?:80|60)px minmax)`).FindString(css); m != "" {
		t.Errorf("a strip still sets its own label column: %q", m)
	}
}

func TestChassisCSS_DeckCaptionsShareOneLine(t *testing.T) {
	t.Parallel()
	css := readChassisCSS(t)
	if rule := cssRuleBlock(t, css, "body.receiver .audio-deck .deck-sect"); !strings.Contains(rule, "justify-content: flex-start;") {
		t.Errorf("deck captions must sit at the top of their section: %s", rule)
	}
}

func TestChassisCSS_VisualizerKeysFillTheRow(t *testing.T) {
	t.Parallel()
	css := readChassisCSS(t)
	if rule := cssRuleBlock(t, css, "body.receiver .viz-section .viz-bank"); !strings.Contains(rule, "grid-template-columns: repeat(8, minmax(0, 1fr));") {
		t.Errorf("eight keys must divide the full row: %s", rule)
	}
	narrow := cssRuleBlockInAtRules(t, css, "@container chassis (max-width: 1180px)", "body.receiver .viz-section .viz-bank")
	if !strings.Contains(narrow, "repeat(4, minmax(0, 1fr))") {
		t.Errorf("a narrower chassis uses two full rows of four: %s", narrow)
	}
}

// Eight modes, eight drawings.
func TestVisualizerBank_EachModeHasItsOwnIcon(t *testing.T) {
	t.Parallel()
	tmpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	buttons := idleSnapshot(Config{}, time.Now()).Visualizer.Buttons
	if len(buttons) != 8 {
		t.Fatalf("got %d visualizer buttons, want 8", len(buttons))
	}
	for _, b := range buttons {
		var out bytes.Buffer
		if err := tmpl.ExecuteTemplate(&out, "viz-icon", b.IconKind); err != nil {
			t.Fatalf("viz-icon %q: %v", b.IconKind, err)
		}
		icon := strings.TrimSpace(out.String())
		if !strings.Contains(icon, "<svg") || !regexp.MustCompile(`<(path|circle|rect)`).MatchString(icon) {
			t.Errorf("%s has no drawn icon: %q", b.Label, icon)
		}
		if other, dup := seen[icon]; dup {
			t.Errorf("%s and %s share an icon", b.Label, other)
		}
		seen[icon] = b.Label
	}
}

// Typed values are Inter; segment faces are for read-only displays.
func TestChassisCSS_PastedURLsAreSetInInter(t *testing.T) {
	t.Parallel()
	css := readChassisCSS(t)
	for _, sel := range []string{
		"body.receiver .input-panel .paste-input",
		"body.receiver .input-panel .paste-input::placeholder",
	} {
		rule := cssRuleBlock(t, css, sel)
		if strings.Contains(rule, "DSEG") || strings.Contains(rule, "text-transform: uppercase") {
			t.Errorf("%q must not use a segment face or capitals: %s", sel, rule)
		}
	}
	rule := cssRuleBlock(t, css, "body.receiver .input-panel .paste-input")
	for _, want := range []string{"'Inter'", "'ss02'", "slashed-zero"} {
		if !strings.Contains(rule, want) {
			t.Errorf("paste input missing %q: %s", want, rule)
		}
	}
}

// Red means one of two things: on air (the pulsing lamp) or a fault. It is
// not a key colour, a tag colour, or a mark on channels that are not playing.
func TestChassisCSS_RedIsReservedForOnAirAndFaults(t *testing.T) {
	t.Parallel()
	css := readChassisCSS(t)
	for _, idleLive := range []string{"\nbody.receiver .preset.live::after {", "\nbody.receiver .ch-card.live::after {"} {
		if strings.Contains(css, idleLive) {
			t.Errorf("%s lights a lamp on a channel that is not playing", strings.TrimSpace(idleLive))
		}
	}
	for _, sel := range []string{"body.receiver .preset.lit.live::after", "body.receiver .ch-card.tuned.live::after"} {
		rule := cssRuleBlock(t, css, sel)
		if !strings.Contains(rule, "background: var(--lamp-red);") || !strings.Contains(rule, "animation: rec-pulse") {
			t.Errorf("%q must be the pulsing red on-air lamp: %s", sel, rule)
		}
	}
	redHue := regexp.MustCompile(`oklch\([0-9.]+ [0-9.]+ 2[0-9]\b|#ff[34]0[34]0|#b81818|#4a0c0c|--lamp-red`)
	for _, sel := range []string{
		"body.receiver .cast-btn",
		"body.receiver .cast-btn[disabled],\nbody.receiver .cast-btn.disabled",
		"body.receiver .scope.reboot",
		"body.receiver .settings-restart",
		"body.receiver .settings-restart .restart-lamp",
		"body.receiver .catalog-tile.live .meta::before,\nbody.receiver .ch-card.live .meta::before",
	} {
		if rule := cssRuleBlock(t, css, sel); redHue.MatchString(rule) {
			t.Errorf("%q must not be red: %s", sel, rule)
		}
	}
}

// Dark panel neutrals share the faceplate's cool charcoal. Low-chroma hues
// around 75-80 read as brown beside it; real amber has far more chroma.
func TestChassisCSS_NeutralsAreCoolNotBrown(t *testing.T) {
	t.Parallel()
	warm := regexp.MustCompile(`oklch\([0-9.]+ 0\.0[012][0-9]* (?:7|8)[0-9]\b[^)]*\)`)
	found := warm.FindAllString(readChassisCSS(t), -1)
	if len(found) > 0 {
		t.Errorf("%d warm neutrals remain, first: %s", len(found), found[0])
	}
}

func TestSettingsRows_TagsShareOneFixedColumn(t *testing.T) {
	t.Parallel()
	css := readChassisCSS(t)
	for _, sel := range []string{
		"body.receiver .field-row",
		"body.receiver .field-row:has(> .row-end)",
		"body.receiver .hls-grid .field-row",
	} {
		if rule := cssRuleBlock(t, css, sel); !strings.Contains(rule, " var(--tag-col);") {
			t.Errorf("%q must end in the shared tag column: %s", sel, rule)
		}
	}
	if rule := cssRuleBlock(t, css, "body.receiver .field-row > .scope"); !strings.Contains(rule, "grid-column: -2;") {
		t.Errorf("tags must sit in the last column: %s", rule)
	}
	// A long help text makes the row tall; the unit stays level with its field.
	if rule := cssRuleBlock(t, css, "body.receiver .field-row:has(> .row-end) > .row-end"); !strings.Contains(rule, "align-self: start;") {
		t.Errorf("units must align with the top of their field: %s", rule)
	}
	row := string(fieldHelper(map[string]any{"Name": "n", "Type": "number", "Label": "L", "Value": "1", "Unit": "MB", "Scope": "recast"}))
	if !strings.Contains(row, `<span class="field-unit">MB</span></span><span class="scope recast">`) {
		t.Errorf("a row with a unit must keep its tag outside .row-end: %s", row)
	}
}

func TestPhoneRemote_KeysNamedTimeShownPasteNearTop(t *testing.T) {
	t.Parallel()
	tmpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	data := PresetsData{Slots: [12]PresetSlot{
		{Slot: 1, Filled: true, Title: "Toonami <East>"},
		{Slot: 2},
	}}
	if err := tmpl.ExecuteTemplate(&out, "remote-pad", data); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`aria-label="Preset 1, Toonami &lt;East&gt;"`,
		`<span class="remote-name" data-remote-name>Toonami &lt;East&gt;</span>`,
		`aria-label="Preset 2, empty"`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("remote pad missing %q in:\n%s", want, out.String())
		}
	}

	css := readChassisCSS(t)
	const at = "@container chassis (max-width: 600px)"
	if strings.Contains(cssRuleBlockInAtRules(t, css, at, "body.receiver .seek-time"), "display: none") {
		t.Error("the elapsed time must stay visible on a phone")
	}
	zones := cssRuleBlockInAtRules(t, css, at, `body.receiver:not([data-phone-view="panel"]) .zone--control,
  body.receiver:not([data-phone-view="panel"]) .zone--library`)
	if !strings.Contains(zones, "display: contents;") {
		t.Errorf("remote view must merge the control and library zones: %s", zones)
	}
	order := func(sel string) int {
		rule := cssRuleBlockInAtRules(t, css, at, `body.receiver:not([data-phone-view="panel"]) `+sel)
		m := regexp.MustCompile(`order: (\d+);`).FindStringSubmatch(rule)
		if m == nil {
			t.Fatalf("%s has no order: %s", sel, rule)
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	if tr, in, pad := order(".transport-strip"), order(".input-section"), order(".remote-pad"); !(tr < in && in < pad) {
		t.Errorf("remote order = transport %d, paste %d, keypad %d; paste belongs between them", tr, in, pad)
	}
}

// Links, torrents and local files all start from the INPUT row, so they
// share one INPUT lamp instead of leaving every source lamp dark.
func TestSourceLamps_InputLampCoversLinksTorrentsAndFiles(t *testing.T) {
	t.Parallel()
	lamp := func(viewers []adapters.SourceAvailabilityViewer, source, ref string) SourceButton {
		data := idleSnapshot(Config{}, time.Now())
		applySourceLampState(&data, viewers, source, ref)
		for _, b := range data.Source.Buttons {
			if b.Label == "INPUT" {
				return b
			}
		}
		t.Fatal("no INPUT lamp")
		return SourceButton{}
	}
	ready := fakeSourceViewer{id: "url", configured: "yes"}
	off := fakeSourceViewer{id: "localfiles", configured: "no"}
	broken := fakeSourceViewer{id: "torrent", configured: "yes", status: adapters.Status{State: adapters.StateError, LastError: "port in use"}}

	for _, source := range []string{"url", "torrent", "localfiles"} {
		if got := lamp(nil, source, ""); !got.Casting {
			t.Errorf("a %s cast must light INPUT: %+v", source, got)
		}
		if got := lamp(nil, "", source+":abc"); !got.Casting {
			t.Errorf("a %s ref must light INPUT: %+v", source, got)
		}
	}
	if got := lamp(nil, "plex", ""); got.Casting {
		t.Error("a Plex cast must not light INPUT")
	}
	for _, order := range [][]adapters.SourceAvailabilityViewer{{ready, off, broken}, {broken, off, ready}} {
		if got := lamp(order, "", ""); !got.Configured || got.Issue || got.LastError != "" {
			t.Errorf("one working way in keeps INPUT ready: %+v", got)
		}
	}
	if got := lamp([]adapters.SourceAvailabilityViewer{off, broken}, "", ""); !got.Issue || got.LastError != "port in use" {
		t.Errorf("INPUT reports the fault when nothing else works: %+v", got)
	}
	if got := lamp([]adapters.SourceAvailabilityViewer{off}, "", ""); got.Configured || got.Issue {
		t.Errorf("INPUT stays dark when everything is off: %+v", got)
	}
}

// The legends above the title say what the rows below them hold.
func TestVFDLegends_FollowWhatIsOnTheDisplay(t *testing.T) {
	t.Parallel()
	view := func(d core.DisplayMetadata) core.StatusHomeView {
		return core.StatusHomeView{State: core.StatePlaying, Source: "jellyfin", Display: d}
	}
	for _, tc := range []struct {
		name string
		view core.StatusHomeView
		want string
	}{
		{"standby is a message, not a title", core.StatusHomeView{State: core.StateIdle}, "text"},
		{"music", view(core.DisplayMetadata{Primary: "T", Secondary: "A", Tertiary: "B", SecondaryTag: core.DisplayTagArtist, TertiaryTag: core.DisplayTagAlbum}), "title artist album"},
		{"an empty row lights nothing", view(core.DisplayMetadata{Primary: "T", SecondaryTag: core.DisplayTagArtist, TertiaryTag: core.DisplayTagAlbum}), "title"},
		{"episode", view(core.DisplayMetadata{Primary: "Lost", Secondary: "The Constant", Tertiary: "S04E05", TertiaryTag: core.DisplayTagIndex}), "title index"},
	} {
		got := snapshotFromSession(nonZeroConfig(), &fakeSessionViewer{view: tc.view}, nil, nil, nil, nil, time.Now())
		if got.VFD.Legends != tc.want {
			t.Errorf("%s: legends = %q, want %q", tc.name, got.VFD.Legends, tc.want)
		}
	}
	if !vfdChanged(VFDData{Legends: "title"}, VFDData{Legends: "text"}) {
		t.Error("a legend change must be sent to open pages")
	}

	tmpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := tmpl.ExecuteTemplate(&out, "vfd", VFDData{State: "live", Primary: "T", Legends: "title artist"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`<span data-vfd-legend="title" class="on">TITLE</span>`,
		`<span data-vfd-legend="artist" class="on">ARTIST</span>`,
		`<span data-vfd-legend="album">ALBUM</span>`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("legend rail missing %q", want)
		}
	}
}

// A lamp that can never light is decoration; the bridge does not record.
func TestStatusBar_HasNoDeadRecLamp(t *testing.T) {
	t.Parallel()
	bar, err := chassisTemplatesFS.ReadFile("templates/status-bar.html")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(bar, []byte(">REC<")) {
		t.Error("the REC lamp has no state behind it")
	}
}

// Play order means nothing on a live channel, and took the room of its name.
func TestChassisCSS_LiveCardsDropThePlayMode(t *testing.T) {
	t.Parallel()
	if rule := cssRuleBlock(t, readChassisCSS(t), "body.receiver .ch-card.live .meta .mode"); !strings.Contains(rule, "display: none;") {
		t.Errorf("live cards must not print a play mode: %s", rule)
	}
}

// Pinned to the lamp's corner, LIVE printed over the end of INPUT on phones.
func TestChassisCSS_PhoneLampStatusHasItsOwnLine(t *testing.T) {
	t.Parallel()
	const phone = "@container chassis (max-width: 600px)"
	css := readChassisCSS(t)
	if lamp := cssRuleBlockInAtRules(t, css, phone, "body.receiver .source-cluster .lamp"); !strings.Contains(lamp, "grid-template-rows: 28px 13px 11px;") {
		t.Errorf("phone lamps need a row for the status word: %s", lamp)
	}
	state := cssRuleBlockInAtRules(t, css, phone, "body.receiver .source-cluster .lamp.issue .state")
	if strings.Contains(state, "position: absolute") {
		t.Errorf("phone lamp status must stay in the grid: %s", state)
	}
}
