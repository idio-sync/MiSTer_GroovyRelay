package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadConfig(t *testing.T) {
	def := DefaultConfig()
	with := func(change func(*Config)) Config {
		c := def
		change(&c)
		return c
	}
	for _, tc := range []struct {
		name, text string
		want       Config
		problems   []string // a part of each
	}{
		{"empty", "", def, nil},
		{"all set", "port = 4000\nswap_fields = true\naudio_device = \"hw:1\"\naudio_delay_ms = 40\nhostname = \"x\"\nssh = true\n",
			Config{Port: 4000, SwapFields: true, AudioDevice: "hw:1", AudioDelay: 40 * time.Millisecond}, nil},
		{"windows file", "\ufeffport = 4000 # mine\r\nswap_fields = true\r\n",
			with(func(c *Config) { c.Port, c.SwapFields = 4000, true }), nil},
		{"unknown key", "port = 4000\ncolour = \"red\"\n",
			with(func(c *Config) { c.Port = 4000 }), []string{"colour"}},
		{"section", "[video]\nport = 4000\n", def, []string{"video"}},
		{"out of range", "port = 70000\naudio_delay_ms = -5\nswap_fields = true",
			with(func(c *Config) { c.SwapFields = true }), []string{"audio_delay_ms = -5", "port = 70000"}},
		{"too much delay", "audio_delay_ms = 501", def, []string{"0 to 500"}},
		{"wrong types", "port = \"32100\"\nswap_fields = 1\naudio_device = 3\naudio_delay_ms = 1.5",
			def, []string{"audio_delay_ms", "audio_device", "port", "swap_fields"}},
		{"empty device", "audio_device = \" \"", def, []string{"audio_device"}},
		{"forgotten quotes", "# comment\nport = 4000\naudio_device = usb\nswap_fields = true\n",
			with(func(c *Config) { c.Port, c.SwapFields = 4000, true }), []string{"line 3"}},
		{"set twice", "port = 4000\nport = 5000\n",
			with(func(c *Config) { c.Port = 4000 }), []string{"line 2 sets port again"}},
		{"UTF-16", "\xff\xfep\x00o\x00r\x00t\x00", def, []string{"UTF-8"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "groovypi.toml")
			if err := os.WriteFile(path, []byte(tc.text), 0o600); err != nil {
				t.Fatal(err)
			}
			got, problems := LoadConfig(path)
			if got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
			if len(problems) != len(tc.problems) {
				t.Fatalf("problems %q, want %d", problems, len(tc.problems))
			}
			for i, part := range tc.problems {
				if !strings.Contains(problems[i], part) {
					t.Errorf("problem %q does not mention %q", problems[i], part)
				}
			}
		})
	}
}

func TestLoadConfig_Unreadable(t *testing.T) {
	dir := t.TempDir()
	for _, path := range []string{filepath.Join(dir, "missing.toml"), dir} {
		got, problems := LoadConfig(path)
		if got != DefaultConfig() || len(problems) != 1 {
			t.Errorf("%s: %+v, %q", path, got, problems)
		}
	}
}

// The file on the card promises that the values in it are the defaults.
func TestLoadConfig_ShippedFile(t *testing.T) {
	got, problems := LoadConfig("../../../appliance/groovypi/boot/groovypi.toml")
	if got != DefaultConfig() || len(problems) != 0 {
		t.Errorf("%+v, %q", got, problems)
	}
}
