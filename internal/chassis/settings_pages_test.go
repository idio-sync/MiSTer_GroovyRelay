package chassis

import (
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/adapters"
)

var setupPageIDs = []string{
	"mister", "picture", "sound",
	"streams", "plex", "jellyfin", "dlna", "spotify", "airplay", "url", "torrent", "localfiles",
	"buffer", "system",
}

// fullSettings has a pane for every source, each with a field the page
// layouts do not know about.
func fullSettings() SettingsData {
	data := SettingsData{Errors: map[string]string{}}
	for _, name := range settingsAdapterNames {
		data.Adapters = append(data.Adapters, AdapterPaneData{
			Name: name,
			Fields: []adapters.FieldDef{
				{Key: "enabled", Label: "Enabled", Kind: adapters.KindBool, ApplyScope: adapters.ScopeHotSwap},
				{Key: "added_later", Label: "Added Later", Kind: adapters.KindText, ApplyScope: adapters.ScopeHotSwap},
			},
			Values: map[string]any{"enabled": false, "added_later": "x"},
		})
	}
	return data
}

func TestSetup_MenuReachesEveryPage(t *testing.T) {
	t.Parallel()
	s := renderDrawer(t, fullSettings())
	var got []string
	for _, m := range regexp.MustCompile(`<section class="settings-page[^"]*" data-page="([a-z]+)"`).FindAllStringSubmatch(s, -1) {
		got = append(got, m[1])
	}
	if strings.Join(got, " ") != strings.Join(setupPageIDs, " ") {
		t.Errorf("pages = %v, want %v", got, setupPageIDs)
	}
	for _, id := range setupPageIDs {
		if n := strings.Count(s, `href="#setup/`+id+`"`); n != 1 {
			t.Errorf("menu links to %s: %d, want 1", id, n)
		}
	}
}

// Regrouping must not lose a setting: every bridge field the saver accepts
// has exactly one control, and an adapter field nobody placed on a page
// still shows up (under More).
func TestSetup_NoSettingIsLost(t *testing.T) {
	t.Parallel()
	s := renderDrawer(t, fullSettings())
	for key := range bridgeFieldDecoders {
		if n := strings.Count(s, `data-field="`+key+`"`); n != 1 {
			t.Errorf("bridge field %s has %d controls, want 1", key, n)
		}
	}
	for _, name := range settingsAdapterNames {
		if n := strings.Count(s, `id="fld-`+name+`-added_later"`); n != 1 {
			t.Errorf("%s: unplaced field has %d controls, want 1", name, n)
		}
		if n := strings.Count(s, `id="fld-`+name+`-enabled"`); n != 1 {
			t.Errorf("%s: %d on/off switches, want 1", name, n)
		}
	}
}

// Two pages can hold a field with the same name, so radio groups are named
// after their control, not their key.
func TestSetup_ShortChoicesAreRadioKeys(t *testing.T) {
	t.Parallel()
	s := renderDrawer(t, SettingsData{Adapters: []AdapterPaneData{liveAudioPane("spotify"), liveAudioPane("airplay")}})
	for _, name := range []string{"spotify", "airplay"} {
		id := "fld-" + name + "-audio_output"
		tag := controlTag(t, s, id)
		for _, want := range []string{`class="seg"`, `role="radiogroup"`, `data-key="audio_output"`, `data-adapter="` + name + `"`} {
			if !strings.Contains(tag, want) {
				t.Errorf("%s missing %s: %s", id, want, tag)
			}
		}
		if n := strings.Count(s, `type="radio" name="`+id+`"`); n != 2 {
			t.Errorf("%s has %d keys, want 2", id, n)
		}
	}
	if !strings.Contains(s, "Visualizer only") {
		t.Error("choices should read as words, not wire values")
	}
}

// The setup screen replaces the front panel, so it cannot sit inside it.
func TestSetup_ScreenSitsBesideTheFrontPanel(t *testing.T) {
	t.Parallel()
	s, err := New(nonZeroConfig())
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.handleIndex(rec, httptest.NewRequest("GET", "/ui/", nil))
	body := rec.Body.String()
	inner := body[strings.Index(body, `<div class="receiver-inner">`):]
	panel := strings.Index(inner, `id="settings-panel"`)
	if panel < 0 {
		t.Fatal("no setup screen after the front panel")
	}
	before := inner[:panel]
	if open, closed := strings.Count(before, "<div"), strings.Count(before, "</div>"); open != closed {
		t.Errorf("setup screen is nested in the front panel (%d divs open)", open-closed)
	}
	if !strings.Contains(body, "/ui/static/settings-nav.js") {
		t.Error("settings-nav.js is not loaded")
	}
}

func TestSetup_ScreenReplacesTheFrontPanelInCSS(t *testing.T) {
	t.Parallel()
	css := readChassisCSS(t)
	if r := cssRuleBlock(t, css, "body.receiver.settings-open .receiver-inner"); !strings.Contains(r, "display: none;") {
		t.Errorf("front panel should be hidden while setup is open:\n%s", r)
	}
	if r := cssRuleBlock(t, css, "body.receiver .settings-panel"); !strings.Contains(r, "display: none;") {
		t.Errorf("setup should be hidden until opened:\n%s", r)
	}
	// overflow-x: hidden makes .receiver a scroll container and the menu
	// would no longer stick.
	if r := cssRuleBlock(t, css, "body.receiver .receiver"); !strings.Contains(r, "overflow-x: clip;") {
		t.Errorf("receiver must clip, not scroll:\n%s", r)
	}
}

func TestSetup_BrowseNeedsAFolder(t *testing.T) {
	t.Parallel()
	pane := AdapterPaneData{Name: "localfiles", HasLibraryEditor: true, HasBrowseDrawer: true}
	render := func() bool {
		return strings.Contains(renderDrawer(t, SettingsData{Adapters: []AdapterPaneData{pane}}), `data-key="browse" hidden>`)
	}
	if !render() {
		t.Error("with no folders there is nothing to browse")
	}
	pane.Libraries = []LocalFileLibraryRow{{Name: "Movies", Root: "/media"}}
	if render() {
		t.Error("a saved folder should be browsable")
	}
}
