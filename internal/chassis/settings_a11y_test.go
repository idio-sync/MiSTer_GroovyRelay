package chassis

import (
	"bytes"
	"regexp"
	"strings"
	"testing"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/adapters"
)

func TestTransport_GearAnnouncesSettingsDrawerState(t *testing.T) {
	t.Parallel()
	tmpl := parseTemplatesForTest(t)
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "transport", TransportData{}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	s := buf.String()
	for _, want := range []string{`aria-controls="settings-panel"`, `aria-expanded="false"`} {
		if !strings.Contains(s, want) {
			t.Errorf("gear button missing %s", want)
		}
	}
	drawer := renderDrawer(t, SettingsData{Errors: map[string]string{}})
	if !strings.Contains(drawer, `id="settings-panel"`) {
		t.Error("settings panel must carry the id the gear's aria-controls names")
	}
}

// Host tags were a tabindex span (no focus style) plus a ✕ span that
// keyboard users could not reach; both are real buttons now, and adding a
// host uses an inline field instead of window.prompt.
func TestSettingsURLHostEditor_UsesButtonsAndInlineAdd(t *testing.T) {
	t.Parallel()
	data := SettingsData{
		Errors: map[string]string{},
		Adapters: []AdapterPaneData{{
			Name:          "url",
			Fields:        []adapters.FieldDef{{Key: "enabled", Kind: adapters.KindBool, Label: "Enabled", ApplyScope: adapters.ScopeHotSwap}},
			Values:        map[string]any{"enabled": true},
			HasHostEditor: true,
			Hosts:         []string{"youtube.com"},
		}},
	}
	s := renderDrawer(t, data)
	for _, want := range []string{
		`<button type="button" class="x" data-remove-host="youtube.com" aria-label="Remove youtube.com">`,
		`<button type="button" class="setup-key small" data-add-host>`,
		`data-host-add-input`,
		`aria-label="New site"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("host editor missing %q", want)
		}
	}
	if strings.Contains(s, `<span class="tag add"`) {
		t.Error("add-host control must be a <button>, not a tabindex span")
	}

	js, err := chassisStaticFS.ReadFile("static/settings-drawer.js")
	if err != nil {
		t.Fatalf("read settings-drawer.js: %v", err)
	}
	// A prompt("...") call, not the word in a comment.
	if regexp.MustCompile(`(^|[^.\w])prompt\(\s*['"]`).Match(js) {
		t.Error("settings-drawer.js must not use window.prompt for adding hosts")
	}
}

func TestSettingsSwitches_HaveAccessibleNames(t *testing.T) {
	t.Parallel()
	data := SettingsData{
		Errors: map[string]string{},
		CatalogProviders: []CatalogProviderState{
			{ID: "mtv-rewind", DisplayName: "MTV Rewind", BadgeLabel: "MTV", ChannelCount: 1, Enabled: true},
		},
		Adapters: []AdapterPaneData{{
			Name:   "dlna",
			Fields: []adapters.FieldDef{{Key: "enabled", Kind: adapters.KindBool, Label: "Enabled", ApplyScope: adapters.ScopeHotSwap}},
			Values: map[string]any{"enabled": false},
		}},
	}
	s := renderDrawer(t, data)
	for _, want := range []string{
		`aria-label="Show MTV Rewind"`,
		`aria-label="Skip the live buffer for direct streams"`,
		`aria-label="Turn on DLNA"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("switch missing accessible name %q", want)
		}
	}
}

func TestSettingsLabel_SentenceCaseWithUnits(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"Catalog Request Timeout Seconds": "Catalog request timeout (s)",
		"Manifest Refresh Hours":          "Manifest refresh (h)",
		"Max Upload Rate Kbps":            "Max upload rate (kbps)",
		"Max Cache Bytes":                 "Max cache size",
		"Allow Local Manifest URLs":       "Allow local manifest URLs",
		"YouTube Format":                  "YouTube format",
		"Autoplay on SetAVTransportURI":   "Autoplay on SetAVTransportURI",
		"Max Video Bitrate (kbps)":        "Max video bitrate (kbps)",
		"yt-dlp resolver":                 "yt-dlp resolver",
		"Enabled":                         "Enabled",
	} {
		if got := settingsLabel(in); got != want {
			t.Errorf("settingsLabel(%q) = %q, want %q", in, got, want)
		}
	}
}
