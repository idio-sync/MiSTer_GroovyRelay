package chassis

import (
	"fmt"
	"html/template"
	"strings"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/adapters"
)

// fieldCopy is how one adapter field reads on its setup page. Adapters own
// what a field is (key, kind, scope); this owns its words. A field without
// an entry still renders, under More, with its adapter's own label.
type fieldCopy struct {
	Label, Help, Unit, Placeholder string
	// Words are extra search terms: old names and jargon.
	Words          string
	Min, Max, Step string
	// Keys shows an enum as a row of keys instead of a dropdown.
	Keys bool
	// Bytes edits a raw byte count in this unit (KB, MB, GB).
	Bytes string
}

var adapterCopy = map[string]map[string]fieldCopy{
	"streams": {
		"manifest_url":                     {Label: "List address", Words: "manifest"},
		"youtube_format":                   {Label: "YouTube format", Help: "yt-dlp format selector."},
		"manifest_refresh_hours":           {Label: "Refresh list every", Unit: "hours", Min: "1", Max: "168"},
		"catalog_refresh_hours":            {Label: "Refresh channels every", Unit: "hours", Min: "1", Max: "168"},
		"max_manifest_bytes":               {Label: "Largest list", Bytes: "MB", Max: "8"},
		"max_catalog_bytes":                {Label: "Largest catalog", Bytes: "MB", Max: "64"},
		"max_items_per_channel":            {Label: "Items per channel", Min: "1", Max: "50000"},
		"max_consecutive_failures":         {Label: "Give up after", Unit: "failures in a row", Min: "1", Max: "100"},
		"manifest_request_timeout_seconds": {Label: "List timeout", Unit: "seconds", Min: "1", Max: "60"},
		"catalog_request_timeout_seconds":  {Label: "Catalog timeout", Unit: "seconds", Min: "1", Max: "120"},
		"allow_remote_manifest":            {Label: "Allow remote list"},
		"allow_cached_remote_manifest":     {Label: "Allow cached remote list"},
		"allow_local_manifest_urls":        {Label: "Allow local network addresses"},
		"remote_provider_allowed_hosts":    {Label: "Allowed provider hosts"},
	},
	"plex": {
		"device_name":            {Label: "Player name", Help: "The name shown in Plex’s cast list."},
		"auto_advance":           {Label: "Continuous play", Help: "Plays the next item in the Plex queue, even after the app that started it is closed."},
		"max_video_bitrate_kbps": {Label: "Video quality limit", Help: "The most Plex may send. Try 3000 to 8000 on wired networks for a cleaner picture.", Unit: "kbps", Min: "200", Max: "200000", Words: "transcode"},
		"server_url":             {Label: "Fixed server address", Help: "Skips automatic discovery, for example http://192.168.1.20:32400.", Placeholder: "Find automatically", Words: "pms"},
		"profile_name":           {Label: "Client profile", Help: "The capability profile sent to the Plex server."},
	},
	"jellyfin": {
		"server_url":             {Label: "Server address", Help: "For example http://192.168.1.20:8096, with no path.", Placeholder: "http://"},
		"auto_advance":           {Label: "Continuous play", Help: "Plays the next item in the Jellyfin queue."},
		"max_video_bitrate_kbps": {Label: "Video quality limit", Help: "Jellyfin lowers this by itself for slow clients.", Unit: "kbps", Min: "200", Max: "50000", Words: "transcode"},
		"device_name":            {Label: "Player name", Help: "The name in Jellyfin’s Cast menu.", Placeholder: "Same as bridge"},
	},
	"dlna": {
		"device_name":              {Label: "Player name", Help: "Shown in DLNA apps."},
		"autoplay_on_set_uri":      {Label: "Start without Play", Help: "For apps that choose a video but never send Play."},
		"allow_public_source_urls": {Label: "Allow internet addresses", Help: "Lets DLNA apps play from public addresses. Off is safer.", Words: "ssrf"},
	},
	"spotify": {
		"name":                {Label: "Speaker name", Help: "Shown in the Spotify app."},
		"audio_output":        {Label: "Audio output", Keys: true},
		"bitrate":             {Label: "Bitrate", Keys: true},
		"pause_grace_seconds": {Label: "Keep screen after pause", Help: "0 releases the CRT as soon as you pause.", Unit: "seconds", Min: "0", Max: "600"},
		"zeroconf_port":       {Label: "Discovery port", Help: "0 picks a free port.", Min: "0", Max: "65535"},
		"binary_path":         {Label: "librespot path", Help: "Included in the Docker image.", Placeholder: "Find automatically"},
	},
	"airplay": {
		"name":                {Label: "Speaker name", Help: "Shown in the AirPlay picker."},
		"audio_output":        {Label: "Audio output", Keys: true},
		"pause_grace_seconds": {Label: "Keep screen after pause", Help: "0 releases the CRT as soon as you pause.", Unit: "seconds", Min: "0", Max: "600"},
		"port":                {Label: "Control port", Help: "Change it if another AirPlay receiver on this host uses 5000.", Min: "1", Max: "65535"},
		"binary_path":         {Label: "shairport-sync path", Help: "Included in the Docker image.", Placeholder: "Find automatically"},
	},
	"url": {
		"ytdlp_enabled":                 {Label: "Use yt-dlp", Help: "Finds the video on pages from the sites below.", Words: "youtube"},
		"ytdlp_format":                  {Label: "yt-dlp format", Help: "The default prefers 720p or lower."},
		"ytdlp_resolve_timeout_seconds": {Label: "Give up after", Unit: "seconds", Min: "5", Max: "120"},
	},
	"torrent": {
		"traffic_acknowledged":     {Label: "I understand this shares data", Help: "Torrents upload to other people while you watch. Required before a torrent can play."},
		"download_dir":             {Label: "Download folder", Placeholder: "In the data folder"},
		"keep_completed":           {Label: "Keep finished downloads"},
		"max_cache_bytes":          {Label: "Largest cache", Bytes: "GB", Min: "1", Max: "1024"},
		"max_upload_rate_kbps":     {Label: "Upload limit", Help: "0 means no limit.", Unit: "kbps", Min: "0"},
		"max_download_rate_kbps":   {Label: "Download limit", Help: "0 means no limit.", Unit: "kbps", Min: "0"},
		"metadata_timeout_seconds": {Label: "Metadata timeout", Unit: "seconds", Min: "5", Max: "600"},
		"startup_buffer_seconds":   {Label: "Startup buffer", Unit: "seconds", Min: "0", Max: "120"},
		"listen_port":              {Label: "Listen port", Help: "0 picks a free port. Otherwise use 1024 to 65535."},
	},
}

// adapterMain lists the fields each source page shows up front, in order.
// Everything else goes under More.
var adapterMain = map[string][]string{
	"streams":  {"manifest_url", "youtube_format"},
	"plex":     {"device_name", "auto_advance", "max_video_bitrate_kbps"},
	"jellyfin": {"server_url", "auto_advance", "max_video_bitrate_kbps", "device_name"},
	"dlna":     {"device_name", "autoplay_on_set_uri", "allow_public_source_urls"},
	"spotify":  {"name", "audio_output", "bitrate", "pause_grace_seconds"},
	"airplay":  {"name", "audio_output", "pause_grace_seconds"},
	"url":      {"ytdlp_enabled"},
	"torrent":  {"traffic_acknowledged", "download_dir", "keep_completed"},
}

// enumLabels names the wire values that are not self-explanatory.
var enumLabels = map[string]string{
	"monitor":     "Play on MiSTer",
	"visual_only": "Visualizer only",
	"96":          "96 kbps",
	"160":         "160 kbps",
	"320":         "320 kbps",
}

// enumOptions turns an adapter field's allowed values into choices.
func enumOptions(values []string) []map[string]any {
	out := make([]map[string]any, 0, len(values))
	for _, v := range values {
		label := enumLabels[v]
		if label == "" {
			label = v
		}
		out = append(out, map[string]any{"Value": v, "Label": label})
	}
	return out
}

// adapterRow renders the named field of a source page, or nothing when the
// adapter does not have it.
func adapterRow(pane AdapterPaneData, key string) template.HTML {
	fd := fieldByKey(pane.Fields, key)
	if fd == nil {
		return ""
	}
	return renderAdapterField(pane, *fd)
}

func renderAdapterField(pane AdapterPaneData, fd adapters.FieldDef) template.HTML {
	c, known := adapterCopy[pane.Name][fd.Key]
	old := settingsLabel(fd.Label)
	if !known {
		c = fieldCopy{Label: old, Help: fd.Help}
	}
	if c.Placeholder == "" {
		c.Placeholder = fd.Placeholder
	}
	kind := fieldKindWire(fd.Kind)
	value := adapterFieldValue(pane.Values[fd.Key], kind)
	if c.Keys {
		kind = "keys"
	}
	args := map[string]any{
		"Name": fd.Key, "Adapter": pane.Name, "Type": kind,
		"Label": c.Label, "Help": c.Help, "Placeholder": c.Placeholder,
		"Unit": c.Unit, "BytesUnit": c.Bytes, "Min": c.Min, "Max": c.Max, "Step": c.Step,
		"Words": strings.TrimSpace(c.Words + " " + old),
		"Value": value, "Scope": adapterScopeWire(fd.ApplyScope), "Options": enumOptions(fd.Enum),
	}
	if pane.Running != nil {
		args["Running"] = adapterFieldValue(pane.Running[fd.Key], kind)
	}
	return fieldHelper(args)
}

// moreRows renders every field a source page does not show up front, so a
// field added to an adapter is never missing from setup.
func moreRows(pane AdapterPaneData) []template.HTML {
	shown := map[string]bool{"enabled": true}
	for _, key := range adapterMain[pane.Name] {
		shown[key] = true
	}
	var out []template.HTML
	refresh := providerRefreshRows(pane)
	for _, fd := range pane.Fields {
		if shown[fd.Key] || isProviderOverrideField(fd.Key) {
			continue
		}
		out = append(out, renderAdapterField(pane, fd))
		if fd.Key == "catalog_refresh_hours" {
			out = append(out, refresh...)
			refresh = nil
		}
	}
	return append(out, refresh...)
}

// providerRefreshRows are the per-provider refresh times, which override the
// one they follow.
func providerRefreshRows(pane AdapterPaneData) []template.HTML {
	out := make([]template.HTML, 0, len(pane.Providers))
	for _, p := range pane.Providers {
		value := ""
		if p.CatalogRefreshHours > 0 {
			value = itoaHelper(p.CatalogRefreshHours)
		}
		out = append(out, fieldHelper(map[string]any{
			"Name": fmt.Sprintf("providers.%s.catalog_refresh_hours", p.ID), "Adapter": pane.Name, "Type": "number",
			"Label": p.DisplayName + " refresh", "Help": "Overrides the time above for this provider.",
			"Unit": "hours", "Placeholder": "Same", "Min": "1", "Max": "168", "Value": value, "Scope": "hot",
		}))
	}
	return out
}

// settingsStops says what saving a restart-the-cast setting ends right away:
// "any" cast, only the source's "own", or "" when nothing is stopped and the
// change waits for the next cast. It mirrors the savers: BridgeSaver and the
// Plex adapter call DropActiveCast; Spotify, AirPlay and Torrent end only
// their own session; Jellyfin and Streams leave a running cast alone.
func settingsStops(adapter, scope string) string {
	if scope != "recast" {
		return ""
	}
	switch adapter {
	case "", "plex":
		return "any"
	case "spotify", "airplay", "torrent":
		return "own"
	}
	return ""
}

// enableStops is what turning the source on or off ends right away.
func enableStops(pane AdapterPaneData) string {
	fd := fieldByKey(pane.Fields, "enabled")
	if fd == nil {
		return ""
	}
	return settingsStops(pane.Name, adapterScopeWire(fd.ApplyScope))
}

// iconPaths are the setup screen's line icons, drawn on a 16-unit grid.
var iconPaths = map[string]string{
	"find":  `<circle cx="7" cy="7" r="4.5"/><path d="M10.5 10.5 14 14"/>`,
	"right": `<path d="m6 3.5 4.5 4.5L6 12.5"/>`,
	"down":  `<path d="m3.5 6 4.5 4.5L12.5 6"/>`,
	"back":  `<path d="M10 3 5 8l5 5"/>`,
	"close": `<path d="m4 4 8 8M12 4l-8 8"/>`,
}

func iconHelper(name string) template.HTML {
	return template.HTML(`<svg class="icon" viewBox="0 0 16 16" aria-hidden="true" focusable="false">` + iconPaths[name] + `</svg>`)
}
