package chassis

import (
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/adapters"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/config"
)

// controlTag returns the opening tag of the control with the given element id.
func controlTag(t *testing.T, html, id string) string {
	t.Helper()
	tag := regexp.MustCompile(`<[a-z]+ [^>]*id="` + regexp.QuoteMeta(id) + `"[^>]*>`).FindString(html)
	if tag == "" {
		t.Fatalf("no control with id %q", id)
	}
	return tag
}

func liveAudioPane(name string) AdapterPaneData {
	return AdapterPaneData{
		Name: name,
		Fields: []adapters.FieldDef{
			{Key: "enabled", Label: "Enabled", Kind: adapters.KindBool, ApplyScope: adapters.ScopeRestartCast},
			{Key: "name", Label: "Speaker Name", Kind: adapters.KindText, ApplyScope: adapters.ScopeRestartCast},
			{Key: "audio_output", Label: "Audio Output", Kind: adapters.KindEnum,
				Enum: []string{"monitor", "visual_only"}, ApplyScope: adapters.ScopeNextCast},
		},
		Values: map[string]any{"enabled": true, "name": "CRT", "audio_output": "visual_only"},
	}
}

// Enum adapter fields rendered a dropdown with nothing in it.
func TestSettings_AdapterEnumFieldOffersItsChoices(t *testing.T) {
	t.Parallel()
	s := renderDrawer(t, SettingsData{Adapters: []AdapterPaneData{liveAudioPane("spotify")}})
	for _, want := range []string{`value="monitor"`, `value="visual_only"`} {
		if !strings.Contains(s, want) {
			t.Errorf("audio output is missing the choice %s", want)
		}
	}
	if !regexp.MustCompile(`value="visual_only"[^>]* (selected|checked)`).MatchString(s) {
		t.Error("the saved choice is not selected")
	}
}

// A setting may only say it stops playback when saving it does. Bridge and
// Plex settings drop whatever is playing, the others only their own cast,
// and Jellyfin's bitrate and the YouTube format wait for the next cast.
func TestSettings_FieldsDeclareWhatTheyStop(t *testing.T) {
	t.Parallel()
	recast := func(name, key string) AdapterPaneData {
		return AdapterPaneData{Name: name, Values: map[string]any{key: "x"}, Fields: []adapters.FieldDef{
			{Key: key, Label: key, Kind: adapters.KindText, ApplyScope: adapters.ScopeRestartCast}}}
	}
	s := renderDrawer(t, SettingsData{Adapters: []AdapterPaneData{
		recast("plex", "profile_name"),
		recast("jellyfin", "max_video_bitrate_kbps"),
		recast("streams", "youtube_format"),
		recast("torrent", "download_dir"),
		liveAudioPane("spotify"),
	}})
	for id, want := range map[string]string{
		"fld-bridge-video_aspect_mode":           `data-stops="any"`,
		"fld-bridge-video_interlace_field_order": "",
		"fld-bridge-mister_host":                 "",
		"fld-plex-profile_name":                  `data-stops="any"`,
		"fld-torrent-download_dir":               `data-stops="own"`,
		"fld-spotify-name":                       `data-stops="own"`,
		"fld-spotify-audio_output":               "",
		"fld-jellyfin-max_video_bitrate_kbps":    "",
		"fld-streams-youtube_format":             "",
	} {
		tag := controlTag(t, s, id)
		if want == "" && strings.Contains(tag, "data-stops") {
			t.Errorf("%s does not stop playback: %s", id, tag)
		} else if !strings.Contains(tag, want) {
			t.Errorf("%s should carry %s: %s", id, want, tag)
		}
	}
}

type savedBridge struct {
	BridgeSettingsSaver
	cfg config.BridgeConfig
}

func (b savedBridge) Current() config.BridgeConfig { return b.cfg }

type changingAdapter struct {
	AdapterSettingsSaver
	name string
}

func (a *changingAdapter) Fields(name string) ([]adapters.FieldDef, bool) {
	if name != "dlna" {
		return nil, false
	}
	return []adapters.FieldDef{{Key: "device_name", Label: "Device Name", Kind: adapters.KindText,
		ApplyScope: adapters.ScopeRestartBridge}}, true
}

func (a *changingAdapter) Current(string) (map[string]any, bool) {
	return map[string]any{"device_name": a.name}, true
}

// Whether a restart is needed is a fact the bridge knows: the value it
// started with next to the value on disk.
func TestSettings_RestartFieldsCarryTheRunningValue(t *testing.T) {
	t.Parallel()
	cfg := nonZeroConfig()
	cfg.Bridge.MiSTer.Host = "192.168.1.50"
	saved := cfg.Bridge
	saved.MiSTer.Host = "192.168.1.60"
	cfg.BridgeSaver = savedBridge{cfg: saved}
	dlna := &changingAdapter{name: "Living room"}
	cfg.AdapterSettingsSaver = dlna

	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dlna.name = "Bedroom" // renamed since the bridge started
	rec := httptest.NewRecorder()
	s.handleIndex(rec, httptest.NewRequest("GET", "/ui/", nil))
	body := rec.Body.String()

	host := controlTag(t, body, "fld-bridge-mister_host")
	if !strings.Contains(host, `value="192.168.1.60"`) || !strings.Contains(host, `data-running="192.168.1.50"`) {
		t.Errorf("host should show the saved value and carry the running one: %s", host)
	}
	name := controlTag(t, body, "fld-dlna-device_name")
	if !strings.Contains(name, `value="Bedroom"`) || !strings.Contains(name, `data-running="Living room"`) {
		t.Errorf("DLNA name should show the saved value and carry the running one: %s", name)
	}
	if tag := controlTag(t, body, "fld-bridge-video_aspect_mode"); strings.Contains(tag, "data-running") {
		t.Errorf("aspect needs no restart: %s", tag)
	}
}
