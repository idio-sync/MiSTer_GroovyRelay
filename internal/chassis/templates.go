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
	"list":                func(args ...string) []string { return args },
	"fields":              strings.Fields,
	"options":             optionsHelper,
	"until":               func(n int) []struct{} { return make([]struct{}, n) },
	"volumeAngle":         volumeAngle,
	"lower":               strings.ToLower,
	"upper":               strings.ToUpper,
	"dict":                dictHelper,
	"itoa":                itoaHelper,
	"errOf":               errOfHelper,
	"field":               fieldHelper,
	"boolStr":             boolStr,
	"i64toa":              i64toa,
	"ftoa":                ftoa,
	"passwordPlaceholder": passwordPlaceholder,
	"adapterPane":         adapterPane,
	"dspKnobAngle": func(value, min, max any) int {
		v, lo, hi := dspToFloat(value), dspToFloat(min), dspToFloat(max)
		if hi == lo {
			return -135
		}
		return int(-135 + (v-lo)/(hi-lo)*270)
	},
	"fieldByKey":  fieldByKey,
	"adapterRow":  adapterRow,
	"moreRows":    moreRows,
	"icon":        iconHelper,
	"enableStops": enableStops,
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

// isProviderOverrideField reports whether a streams field key is a
// per-provider catalog-refresh override ("providers.<id>.catalog_refresh_hours").
// Those rows are rendered by the dedicated provider-override loop, not the
// generic field loop.
func isProviderOverrideField(key string) bool {
	return strings.HasPrefix(key, "providers.")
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

// fieldHelper renders one settings row: label and help on the left, control
// and its message on the right. The option bag (built by dict in templates)
// supports the keys: Name, Adapter, Type, Label, Help, Value, Placeholder,
// Scope, Running, Unit, BytesUnit, Options, Words, When, Error, and
// Min / Max / Step for numbers.
//
// All values are HTML-escaped. The row's message (when a change applies, a
// failed save, a waiting restart) is written by settings-drawer.js from
// data-scope, data-stops and data-running; the server renders only an error.
func fieldHelper(args map[string]any) template.HTML {
	esc := html.EscapeString
	get := func(key string) string {
		s, _ := args[key].(string)
		return s
	}
	name, typ, adapter := get("Name"), get("Type"), get("Adapter")
	value, placeholder, unit := get("Value"), get("Placeholder"), get("Unit")
	help, errMsg := get("Help"), get("Error")
	scope := get("Scope")
	stops := settingsStops(adapter, scope)
	if scope == "recast" && stops == "" {
		scope = "next" // nothing is stopped: it waits for the next cast
	}

	owner := adapter
	if owner == "" {
		owner = "bridge"
	}
	id := fieldControlID(owner, name)

	// Attributes every control carries. Bridge fields are addressed by
	// data-field, adapter fields by data-adapter plus their name; never both,
	// so a save always has one destination.
	var attrs strings.Builder
	attr := func(k, v string) { fmt.Fprintf(&attrs, ` %s="%s"`, k, esc(v)) }
	if adapter != "" {
		attr("data-adapter", adapter)
	} else {
		attr("data-field", name)
	}
	attr("id", id)
	attr("aria-labelledby", id+"-l")
	described := id + "-m"
	if help != "" {
		described = id + "-h " + described
	}
	attr("aria-describedby", described)
	if scope != "" && scope != "hot" {
		attr("data-scope", scope)
	}
	if stops != "" {
		attr("data-stops", stops)
	}
	if running, ok := args["Running"].(string); ok && scope == "reboot" {
		attr("data-running", running)
	}

	options, _ := args["Options"].([]map[string]any)
	option := func(opt map[string]any) (string, string) {
		v, _ := opt["Value"].(string)
		label, _ := opt["Label"].(string)
		if label == "" {
			label = v
		}
		return v, label
	}

	var control string
	labelFor := fmt.Sprintf(`<label class="field-label" for="%s"`, id)
	labelEnd := "label"
	rowClass := "field-row"
	switch typ {
	case "text", "path":
		control = fmt.Sprintf(`<input class="field-input" type="text" name="%s" value="%s" placeholder="%s" autocomplete="off" spellcheck="false"%s>`,
			esc(name), esc(value), esc(placeholder), attrs.String())
	case "number":
		// Byte counts edit in a human unit; settings-drawer.js multiplies the
		// number back to raw bytes by data-bytes-scale on save.
		if scale, ok := bytesUnitScale[get("BytesUnit")]; ok {
			value = scaleBytesForDisplay(value, scale)
			attr("data-bytes-scale", strconv.FormatInt(scale, 10))
			unit = get("BytesUnit")
		}
		for _, k := range []string{"Min", "Max"} {
			if v := get(k); v != "" {
				attr(strings.ToLower(k), v)
			}
		}
		step := get("Step")
		if step == "" && unit != "" && unit == get("BytesUnit") {
			step = "any"
		}
		if step != "" {
			attr("step", step)
		}
		control = fmt.Sprintf(`<input class="field-input num" type="number" name="%s" value="%s" placeholder="%s" autocomplete="off"%s>`,
			esc(name), esc(value), esc(placeholder), attrs.String())
	case "password":
		// The stored password is never sent to the page; the placeholder says
		// whether there is one.
		control = fmt.Sprintf(`<input class="field-input" type="password" name="%s" value="" placeholder="%s" autocomplete="new-password"%s>`,
			esc(name), esc(placeholder), attrs.String())
	case "select":
		var b strings.Builder
		fmt.Fprintf(&b, `<span class="field-select"><select class="field-input" name="%s" autocomplete="off"%s>`, esc(name), attrs.String())
		for _, opt := range options {
			v, label := option(opt)
			selected := ""
			if v == value {
				selected = " selected"
			}
			fmt.Fprintf(&b, `<option value="%s"%s>%s</option>`, esc(v), selected, esc(label))
		}
		control = b.String() + `</select>` + string(iconHelper("down")) + `</span>`
	case "keys":
		// Two or three short choices as a row of keys. The radio name is the
		// control id: two pages can hold a field with the same key.
		labelFor, labelEnd = `<span class="field-label"`, "span"
		var b strings.Builder
		fmt.Fprintf(&b, `<div class="seg" role="radiogroup" data-key="%s"%s>`, esc(name), attrs.String())
		for _, opt := range options {
			v, label := option(opt)
			checked := ""
			if v == value {
				checked = " checked"
			}
			fmt.Fprintf(&b, `<label><input type="radio" name="%s" value="%s" autocomplete="off"%s><span>%s</span></label>`,
				id, esc(v), checked, esc(label))
		}
		control = b.String() + `</div>`
	case "switch":
		rowClass += " is-switch"
		on := ""
		if value == "true" {
			on = " on"
		}
		control = fmt.Sprintf(`<button class="switch%s" name="%s" type="button" aria-pressed="%s"%s></button>`,
			on, esc(name), boolStr(value == "true"), attrs.String())
	default:
		control = fmt.Sprintf(`<!-- unknown field type %q -->`, esc(typ))
	}
	if unit != "" {
		control = fmt.Sprintf(`<span class="field-line">%s<span class="field-unit">%s</span></span>`, control, esc(unit))
	}

	row := ""
	if words := get("Words"); words != "" {
		row += fmt.Sprintf(` data-words="%s"`, esc(words))
	}
	if when := get("When"); when != "" {
		row += fmt.Sprintf(` data-when="%s"`, esc(when))
	}
	helpHTML := ""
	if help != "" {
		helpHTML = fmt.Sprintf(`<p class="help" id="%s-h">%s</p>`, id, esc(help))
	}
	errHTML := ""
	if errMsg != "" {
		rowClass += " has-err"
		errHTML = fmt.Sprintf(`<div class="field-err">%s</div>`, esc(errMsg))
	}
	return template.HTML(fmt.Sprintf(
		`<div class="%s" data-key="%s"%s><div class="field-text">%s id="%s-l">%s</%s>%s</div><div class="field-ctl">%s<div class="field-msg" id="%s-m">%s</div></div></div>`,
		rowClass, esc(name), row, labelFor, id, esc(get("Label")), labelEnd, helpHTML, control, id, errHTML))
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
