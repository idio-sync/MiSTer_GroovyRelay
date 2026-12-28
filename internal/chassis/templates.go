package chassis

import (
	"bytes"
	"embed"
	"fmt"
	"html"
	"html/template"
	"math"
	"strconv"
	"strings"
	textTemplate "text/template"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/adapters"
)

// chassisTemplatesFS holds the html/template files used to render the
// chassis page. Embedded at build so the binary is self-contained;
// no filesystem reads at runtime.
//
//go:embed templates/*.html
var chassisTemplatesFS embed.FS

// chassisStaticFS holds chassis.css, chassis.js, and woff2 fonts.
// Embedded wholesale; served under /ui/static/ via Mount.
//
//go:embed static
var chassisStaticFS embed.FS

// templateFuncs supplies the helpers the chassis templates need.
//
// Chassis-specific helpers:
//   - htmlComment: emits trusted sentinel comments for composition tests.
//     html/template strips literal HTML comments from template output.
//   - pad2: zero-padded two-digit strings for clock display.
//   - dim: returns the CSS class string for inactive lamps.
//   - list: constructs a string slice for small template membership probes.
//   - options: constructs a []map[string]any from dict invocations, used to
//     build the Options arg the field helper consumes for select fields.
//   - until: returns n placeholders for repeated template elements.
var templateFuncs = template.FuncMap{
	"inc":        func(i int) int { return i + 1 },
	"replaceAll": strings.ReplaceAll,
	"hasPrefix":  strings.HasPrefix,
	"hasString": func(haystack []string, needle string) bool {
		for _, s := range haystack {
			if s == needle {
				return true
			}
		}
		return false
	},
	"pad2": func(n int) string {
		if n < 10 {
			return fmt.Sprintf("0%d", n)
		}
		return fmt.Sprintf("%d", n)
	},
	"dim": func(active bool) string {
		if active {
			return ""
		}
		return "dim"
	},
	"htmlComment": func(s string) template.HTML {
		return template.HTML("<!-- " + s + " -->")
	},
	"list":                    func(args ...string) []string { return args },
	"fields":                  strings.Fields,
	"options":                 optionsHelper,
	"until":                   func(n int) []struct{} { return make([]struct{}, n) },
	"volumeAngle":             volumeAngle,
	"lower":                   strings.ToLower,
	"upper":                   strings.ToUpper,
	"dict":                    dictHelper,
	"itoa":                    itoaHelper,
	"errOf":                   errOfHelper,
	"settingsScopeLabel":      settingsScopeLabelHelper,
	"stub":                    stubHelper,
	"field":                   fieldHelper,
	"humanizeBytes":           humanizeBytes,
	"boolStr":                 boolStr,
	"i64toa":                  i64toa,
	"ftoa":                    ftoa,
	"passwordPlaceholder":     passwordPlaceholder,
	"adapterPane":             adapterPane,
	"fieldKindWire":           fieldKindWire,
	"adapterScopeWire":        adapterScopeWire,
	"adapterFieldValue":       adapterFieldValue,
	"asInt64":                 asInt64,
	"isProviderOverrideField": isProviderOverrideField,
	"isStreamsBytesField":     isStreamsBytesField,
	"settingsLabel":           settingsLabel,
	"adapterBytesUnit":        adapterBytesUnit,
	"enumOptions":             enumOptions,
	"setKey":                  func(m map[string]any, k string, v any) string { m[k] = v; return "" },
	"dspKnobAngle": func(value, min, max any) int {
		v, lo, hi := dspToFloat(value), dspToFloat(min), dspToFloat(max)
		if hi == lo {
			return -135
		}
		return int(-135 + (v-lo)/(hi-lo)*270)
	},
	"fieldByKey": fieldByKey,
}

// adapterPane returns the AdapterPaneData for the named adapter from the
// SettingsData.Adapters slice. Returns a zero-value pane carrying only the
// name when the adapter is absent (offline test paths / unwired saver) so
// the sub-template renders an empty section rather than erroring.
func adapterPane(adapters []AdapterPaneData, name string) AdapterPaneData {
	for _, a := range adapters {
		if a.Name == name {
			return a
		}
	}
	return AdapterPaneData{Name: name}
}

// fieldByKey returns the FieldDef with the given key, or nil if absent.
// Used by the URL pane template to render specific standard fields in
// mockup order with the host editor interleaved.
func fieldByKey(fields []adapters.FieldDef, key string) *adapters.FieldDef {
	for i := range fields {
		if fields[i].Key == key {
			return &fields[i]
		}
	}
	return nil
}

// fieldKindWire maps an adapters.FieldKind to the Type token fieldHelper
// switches on ("switch"/"number"/"password"/"select"/"text").
func fieldKindWire(k adapters.FieldKind) string {
	switch k {
	case adapters.KindBool:
		return "switch"
	case adapters.KindInt:
		return "number"
	case adapters.KindSecret:
		return "password"
	case adapters.KindEnum:
		return "select"
	case adapters.KindText:
		return "text"
	}
	return "text"
}

// adapterScopeWire maps an adapters.ApplyScope to the chassis wire scope
// label ("hot"/"next"/"recast"/"reboot"). Unknown scopes degrade to "hot"
// so a forward-compatible field still renders a valid badge.
func adapterScopeWire(scope adapters.ApplyScope) string {
	label, ok := scopeLabel(scope)
	if !ok {
		return "hot"
	}
	return label
}

// adapterFieldValue stringifies a config value (sourced from the adapter
// saver's map[string]any) for the fieldHelper Value option. The kind hint
// lets bool values render as "true"/"false" for switch coercion.
func adapterFieldValue(v any, kind string) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case float64:
		return strconv.FormatInt(int64(x), 10)
	}
	return ""
}

// asInt64 coerces a config byte-ceiling value to int64 for humanizeBytes.
// TOML integers decode as int64; the int / float64 arms guard test and
// JSON-roundtrip paths.
func asInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	}
	return 0
}

// isProviderOverrideField reports whether a streams field key is a
// per-provider catalog-refresh override ("providers.<id>.catalog_refresh_hours").
// Those rows are rendered by the dedicated provider-override loop, not the
// generic field loop.
func isProviderOverrideField(key string) bool {
	return strings.HasPrefix(key, "providers.")
}

// isStreamsBytesField reports whether a streams field key is a byte-ceiling
// field that should render with a humanizeBytes row-end annotation.
func isStreamsBytesField(key string) bool {
	switch key {
	case "max_manifest_bytes", "max_catalog_bytes":
		return true
	}
	return false
}

// adapterBytesUnit picks the display unit for an adapter byte-ceiling
// field so the drawer edits "20" GB instead of "21474836480"; the wire
// value stays raw bytes (settings-drawer.js scales back via
// data-bytes-scale). The torrent cache budget spans GiB-TiB; the streams
// manifest/catalog ceilings are MiB-scale.
func adapterBytesUnit(key string) string {
	if key == "max_cache_bytes" {
		return "GB"
	}
	return "MB"
}

// settingsLabel renders an adapter FieldDef label in the drawer's label
// style: sentence case, with trailing unit words folded into a bracketed
// unit ("Catalog Request Timeout Seconds" -> "Catalog request timeout
// (s)", "Max Cache Bytes" -> "Max cache size"). Acronyms and mixed-case
// words (URL, HLS, YouTube, SetAVTransportURI, yt-dlp) are kept as-is.
// Display-only: adapters keep their original FieldDef labels.
func settingsLabel(label string) string {
	for _, suf := range []struct{ word, repl string }{
		{" Seconds", " (s)"},
		{" Hours", " (h)"},
		{" Kbps", " (kbps)"},
		{" Bytes", " size"},
	} {
		if strings.HasSuffix(label, suf.word) {
			label = strings.TrimSuffix(label, suf.word) + suf.repl
			break
		}
	}
	words := strings.Split(label, " ")
	for i := 1; i < len(words); i++ {
		w := words[i]
		if len(w) > 1 && w[0] >= 'A' && w[0] <= 'Z' && strings.ToLower(w[1:]) == w[1:] {
			words[i] = strings.ToLower(w)
		}
	}
	return strings.Join(words, " ")
}

// dspToFloat coerces a template any value (float64, int, or int64) to
// float64 for dspKnobAngle arithmetic. Returns 0 for unrecognised types.
func dspToFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	}
	return 0
}

// volumeAngle maps the output_volume (0..100) to the dial rotation in
// degrees over a -135..135 arc. Out-of-range inputs are clamped so the
// template helper is total — callers cannot blow up rendering by feeding
// an out-of-spec configured volume.
func volumeAngle(volume int) int {
	if volume < 0 {
		volume = 0
	}
	if volume > 100 {
		volume = 100
	}
	return -135 + int(math.Round(float64(volume)*2.7))
}

// dictHelper builds a map[string]any from alternating key-value pairs.
// Used by templates to pass option bags to {{ field }} (Go templates
// have no native named-arg syntax).
func dictHelper(pairs ...any) map[string]any {
	if len(pairs)%2 != 0 {
		panic("chassis: dict expects an even number of arguments")
	}
	m := make(map[string]any, len(pairs)/2)
	for i := 0; i < len(pairs); i += 2 {
		key, ok := pairs[i].(string)
		if !ok {
			panic("chassis: dict keys must be strings")
		}
		m[key] = pairs[i+1]
	}
	return m
}

// optionsHelper builds the []map[string]any shape fieldHelper expects for
// select Options. Templates call it as:
//
//	{{ options (dict "Value" "a") (dict "Value" "b" "Label" "Bee") }}
func optionsHelper(args ...map[string]any) []map[string]any {
	return args
}

// itoaHelper wraps strconv.Itoa for the FuncMap.
func itoaHelper(n int) string { return strconv.Itoa(n) }

// boolStr returns "true" or "false" for switch value coercion in
// templates. Use it to feed the `field` helper's Value when the
// underlying Go field is a bool.
func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// i64toa wraps strconv.FormatInt for int64-backed numeric inputs (e.g.
// HLS buffer's byte ceilings, which are int64 in BridgeConfig.HLSBuffer).
// Sibling of itoaHelper, which is int-only.
func i64toa(n int64) string {
	return strconv.FormatInt(n, 10)
}

// ftoa formats f with the fewest digits that round-trip (92.5, 100).
func ftoa(f float64) string {
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// passwordPlaceholder returns the placeholder string for the SSH
// password input: "••••••••" when a password is stored, "not set"
// otherwise. The chassis renders the password field with value="" at
// all times, so the placeholder is the only operator signal that a
// password is configured.
func passwordPlaceholder(stored string) string {
	if stored != "" {
		return "••••••••"
	}
	return "not set"
}

// humanizeBytes formats an int64 byte count as a human-readable string
// using base-1024 (IEC) with SI-style suffixes ("KB"/"MB"/"GB"), matching
// the chassis mockup verbatim (e.g. 268435456 → "256 MB"). The
// technically-correct KiB/MiB/GiB suffixes are intentionally not used —
// operator familiarity wins over technical purity. Values under 1024 are
// rendered with the "B" suffix and no decimal. Fractional values render
// with one decimal place ("1.5 MB"); whole-unit values render integral
// ("1 MB" — not "1.0 MB").
func humanizeBytes(n int64) string {
	const (
		KB int64 = 1024
		MB       = KB * 1024
		GB       = MB * 1024
	)
	switch {
	case n < KB:
		return fmt.Sprintf("%d B", n)
	case n < MB:
		return formatBytesScale(n, KB, "KB")
	case n < GB:
		return formatBytesScale(n, MB, "MB")
	default:
		return formatBytesScale(n, GB, "GB")
	}
}

// formatBytesScale renders n/unit with one decimal place when the result
// is fractional, integral otherwise. Used by humanizeBytes.
func formatBytesScale(n, unit int64, suffix string) string {
	if n%unit == 0 {
		return fmt.Sprintf("%d %s", n/unit, suffix)
	}
	return fmt.Sprintf("%.1f %s", float64(n)/float64(unit), suffix)
}

// bytesUnitScale maps the fieldHelper BytesUnit option ("KB"/"MB"/"GB") to
// its base-1024 multiplier. A byte-ceiling field declares the unit that
// matches its range (cache/segment in MB, the KB-scale playlist in KB) so
// the operator edits "256" instead of "268435456"; the raw byte count
// remains the wire value — settings-drawer.js multiplies the displayed
// number back by data-bytes-scale on save. Base-1024 to match humanizeBytes.
var bytesUnitScale = map[string]int64{
	"KB": 1024,
	"MB": 1024 * 1024,
	"GB": 1024 * 1024 * 1024,
}

// scaleBytesForDisplay renders a raw byte string in the given unit scale:
// integral when it divides evenly ("268435456" at MB -> "256"), otherwise a
// two-decimal value with trailing zeros trimmed ("200000000" at MB ->
// "190.73"). A non-numeric input is returned unchanged so a malformed value
// still round-trips into the field rather than vanishing.
func scaleBytesForDisplay(s string, scale int64) string {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || scale <= 0 {
		return s
	}
	if n%scale == 0 {
		return strconv.FormatInt(n/scale, 10)
	}
	out := strconv.FormatFloat(float64(n)/float64(scale), 'f', 2, 64)
	out = strings.TrimRight(out, "0")
	out = strings.TrimRight(out, ".")
	return out
}

// errOfHelper returns the error message for a given field name from a
// settings errors map, or "" if absent or the map is nil.
func errOfHelper(errs map[string]string, name string) string {
	if errs == nil {
		return ""
	}
	return errs[name]
}

// settingsScopeLabelHelper uppercases a scope key ("hot" -> "HOT", etc.).
func settingsScopeLabelHelper(scope string) string {
	return strings.ToUpper(scope)
}

// stubPaneArgs is the option struct settings-drawer.html's stub template
// expects. ID maps to data-pane; Title is the section heading; Spec is
// the "4B" / "4C" label.
type stubPaneArgs struct {
	ID    string
	Title string
	Spec  string
}

// stubHelper constructs a stubPaneArgs for use in templates.
func stubHelper(id, title, spec string) stubPaneArgs {
	return stubPaneArgs{ID: id, Title: title, Spec: spec}
}

// fieldHelper renders one field row. The option bag (built by dict in
// templates) supports the keys: Name, Type, Label, Help, Value,
// Placeholder, Scope, Unit, Options, InputWidth, Error, and Min / Max /
// Step for Type=number.
//
// All values are HTML-escaped. Type=switch renders a <button>, not an
// <input>; switches POST via client JS, not by form submission.
func fieldHelper(args map[string]any) template.HTML {
	get := func(key string) string {
		if v, ok := args[key]; ok {
			if s, ok := v.(string); ok {
				return s
			}
		}
		return ""
	}
	name := get("Name")
	typ := get("Type")
	label := get("Label")
	help := get("Help")
	value := get("Value")
	placeholder := get("Placeholder")
	adapter := get("Adapter")
	scope := get("Scope")
	stops := settingsStops(adapter, scope)
	if scope == "recast" && stops == "" {
		scope = "next" // nothing is stopped: it waits for the next cast
	}
	unit := get("Unit")
	bytesUnit := get("BytesUnit")
	inputWidth := get("InputWidth")
	errMsg := get("Error")
	rowEnd := get("RowEnd")
	var rangeAttr string
	for _, k := range []string{"Min", "Max", "Step"} {
		if v := get(k); v != "" {
			rangeAttr += fmt.Sprintf(` %s="%s"`, strings.ToLower(k), html.EscapeString(v))
		}
	}
	skipEmpty, _ := args["SkipEmpty"].(bool)

	// Identity attribute: bridge fields are addressed by data-field (the field
	// key); adapter fields by data-adapter (the adapter name). Mutually
	// exclusive so the 4A bridge JS handlers (which select [data-field]) never
	// match adapter inputs, and the 4D adapter JS handlers (which select
	// [data-adapter]) never match bridge inputs.
	identAttr := fmt.Sprintf(` data-field="%s"`, html.EscapeString(name))
	if adapter != "" {
		identAttr = fmt.Sprintf(` data-adapter="%s"`, html.EscapeString(adapter))
	}

	rowClass := "field-row"
	if errMsg != "" {
		rowClass += " has-err"
	}

	// Accessible name: the <label> points at the control via for=, and the
	// control is named by the label text alone (aria-labelledby) so the
	// help paragraph becomes its description rather than part of its name.
	scopeKey := "bridge"
	if adapter != "" {
		scopeKey = adapter
	}
	ctrlID := fieldControlID(scopeKey, name)
	a11yAttr := fmt.Sprintf(` id="%s" aria-labelledby="%s-l"`, ctrlID, ctrlID)
	if help != "" {
		a11yAttr += fmt.Sprintf(` aria-describedby="%s-h"`, ctrlID)
	}
	identAttr += a11yAttr
	if stops != "" {
		identAttr += fmt.Sprintf(` data-stops="%s"`, stops)
	}
	if running, ok := args["Running"].(string); ok && scope == "reboot" {
		identAttr += fmt.Sprintf(` data-running="%s"`, html.EscapeString(running))
	}

	// Label cell.
	var labelHTML string
	if help != "" {
		labelHTML = fmt.Sprintf(`<label for="%s"><span id="%s-l">%s</span> <span class="help" id="%s-h">%s</span></label>`,
			ctrlID, ctrlID, html.EscapeString(label), ctrlID, html.EscapeString(help))
	} else {
		labelHTML = fmt.Sprintf(`<label for="%s"><span id="%s-l">%s</span></label>`,
			ctrlID, ctrlID, html.EscapeString(label))
	}

	// Middle cell — type-specific.
	var middleHTML string
	switch typ {
	case "text", "path":
		extra := ""
		if typ == "path" {
			extra = " path"
		}
		hasValue := ""
		if value != "" {
			hasValue = " has-value"
		}
		middleHTML = fmt.Sprintf(`<input class="field-input%s%s" name="%s" value="%s" placeholder="%s"%s>`,
			extra, hasValue,
			html.EscapeString(name), html.EscapeString(value), html.EscapeString(placeholder), identAttr)
	case "number":
		// Byte-ceiling fields edit in a human unit (BytesUnit) while the wire
		// value stays raw bytes: scale the stored count down for display and
		// stamp data-bytes-scale so the client can multiply back on save. The
		// unit label rides the same .row-end path as a plain Unit, so set unit
		// from BytesUnit here.
		bytesAttr := ""
		if bytesUnit != "" {
			if scale, ok := bytesUnitScale[bytesUnit]; ok {
				value = scaleBytesForDisplay(value, scale)
				bytesAttr = fmt.Sprintf(` data-bytes-scale="%d"`, scale)
				unit = bytesUnit
			}
		}
		hasValue := ""
		if value != "" {
			hasValue = " has-value"
		}
		style := ""
		if inputWidth != "" {
			style = fmt.Sprintf(` style="max-width:%s"`, html.EscapeString(inputWidth))
		}
		middleHTML = fmt.Sprintf(`<input class="field-input num%s" type="number" name="%s" value="%s"%s%s%s%s>`,
			hasValue, html.EscapeString(name), html.EscapeString(value), rangeAttr, style, bytesAttr, identAttr)
	case "password":
		// 4B password rendering: never echo the stored password into the
		// HTML response — render value="" always. Placeholder communicates
		// stored-vs-not-set state to the operator (passwordPlaceholder
		// helper picks "••••••••" or "not set"). has-value is omitted
		// because the input is always empty at server-render time;
		// the client JS adds has-value on operator input.
		skipAttr := ""
		if skipEmpty {
			skipAttr = ` data-skip-empty="true"`
		}
		middleHTML = fmt.Sprintf(`<input class="field-input" type="password" name="%s" value="" placeholder="%s"%s%s>`,
			html.EscapeString(name), html.EscapeString(placeholder), skipAttr, identAttr)
		_ = value // value is intentionally not used for password — preserve-on-empty lives in the server overlay
	case "select":
		options, _ := args["Options"].([]map[string]any)
		var b strings.Builder
		fmt.Fprintf(&b, `<select class="field-input has-value" name="%s"%s>`, html.EscapeString(name), identAttr)
		for _, opt := range options {
			ov, _ := opt["Value"].(string)
			ol, _ := opt["Label"].(string)
			if ol == "" {
				ol = ov
			}
			selected := ""
			if ov == value {
				selected = " selected"
			}
			fmt.Fprintf(&b, `<option value="%s"%s>%s</option>`,
				html.EscapeString(ov), selected, html.EscapeString(ol))
		}
		b.WriteString(`</select>`)
		middleHTML = b.String()
	case "switch":
		onClass := ""
		aria := "false"
		if value == "true" {
			onClass = " on"
			aria = "true"
		}
		middleHTML = fmt.Sprintf(`<button class="switch%s" name="%s"%s type="button" aria-pressed="%s"></button>`,
			onClass, html.EscapeString(name), identAttr, aria)
	default:
		middleHTML = fmt.Sprintf(`<!-- unknown field type %q -->`, html.EscapeString(typ))
	}

	// A unit (or a RowEnd annotation such as humanizeBytes output, which wins
	// when both are set) sits beside the control in .row-end. The scope tag is
	// always a direct row child, so every tag lands in the same grid column.
	scopeHTML := fmt.Sprintf(`<span class="scope %s">%s</span>`, html.EscapeString(scope), strings.ToUpper(scope))
	if rowEnd == "" && typ == "number" {
		rowEnd = unit
	}
	if rowEnd != "" {
		middleHTML += fmt.Sprintf(`<span class="row-end"><span class="field-unit">%s</span></span>`, html.EscapeString(rowEnd))
	}

	errHTML := ""
	if errMsg != "" {
		errHTML = fmt.Sprintf(`<div class="field-err">%s</div>`, html.EscapeString(errMsg))
	}

	return template.HTML(fmt.Sprintf(`<div class="%s">%s%s%s%s</div>`,
		rowClass, labelHTML, middleHTML, errHTML, scopeHTML))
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

// enumOptions turns an adapter field's allowed values into select options.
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

// enumLabels names the wire values that are not self-explanatory.
var enumLabels = map[string]string{
	"monitor":     "Play on MiSTer",
	"visual_only": "Visualizer only",
	"96":          "96 kbps",
	"160":         "160 kbps",
	"320":         "320 kbps",
}

// fieldControlID derives a stable, document-unique element id for a
// settings control from its owner (adapter name or "bridge") and field
// key. Anything outside [A-Za-z0-9_-] collapses to "-".
func fieldControlID(owner, name string) string {
	clean := func(s string) string {
		return strings.Map(func(r rune) rune {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
				return r
			}
			return '-'
		}, s)
	}
	return "fld-" + clean(owner) + "-" + clean(name)
}

// parseTemplates parses the embedded chassis templates with the helper
// FuncMap pre-registered. Called once at server startup from New.
func parseTemplates() (*template.Template, error) {
	tmpl, err := template.New("chassis").Funcs(templateFuncs).ParseFS(chassisTemplatesFS, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("chassis: parse templates: %w", err)
	}
	return tmpl, nil
}

// preprocessCSS substitutes {{.Version}} placeholders inside the
// embedded chassis.css and returns the result. Uses text/template
// because CSS is not HTML and must not receive context-aware escaping.
func preprocessCSS(src []byte, version string) ([]byte, error) {
	tmpl, err := textTemplate.New("chassis.css").Parse(string(src))
	if err != nil {
		return nil, fmt.Errorf("chassis: parse CSS template: %w", err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, map[string]string{"Version": version}); err != nil {
		return nil, fmt.Errorf("chassis: execute CSS template: %w", err)
	}
	return buf.Bytes(), nil
}
