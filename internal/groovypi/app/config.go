package app

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Config is what the receiver takes from groovypi.toml.
type Config struct {
	Port        int // UDP; 0 lets the system choose, for tests
	SwapFields  bool
	AudioDevice string
	AudioDelay  time.Duration
}

// maxAudioDelayMs is the most the audio player buffers on top of its own queue.
const maxAudioDelayMs = 500

// DefaultConfig is used for whatever groovypi.toml does not set. The file as
// shipped spells out the same values.
func DefaultConfig() Config {
	return Config{Port: 32100, AudioDevice: "headphones"}
}

// LoadConfig reads groovypi.toml. It always returns something usable: whatever
// is missing or makes no sense keeps its default, and problems says so, one
// line each, for the log. The person who made the mistake has no other way to
// find out, and a receiver that refuses to start shows them only a black screen.
func LoadConfig(path string) (cfg Config, problems []string) {
	cfg = DefaultConfig()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return cfg, []string{fmt.Sprintf("%s does not exist, using the defaults", path)}
		}
		return cfg, []string{fmt.Sprintf("the settings cannot be read, using the defaults: %v", err)}
	}
	values, problems := parseSettings(string(data))
	bad := func(key, want string, fallback any) {
		problems = append(problems, fmt.Sprintf("%s = %v is not valid (%s), using %v", key, values[key], want, fallback))
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		switch v := values[key]; key {
		case "port":
			if n, ok := v.(int64); ok && 1 <= n && n <= 65535 {
				cfg.Port = int(n)
			} else {
				bad(key, "a whole number from 1 to 65535", cfg.Port)
			}
		case "swap_fields":
			if b, ok := v.(bool); ok {
				cfg.SwapFields = b
			} else {
				bad(key, "true or false", cfg.SwapFields)
			}
		case "audio_device":
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				cfg.AudioDevice = strings.TrimSpace(s)
			} else {
				bad(key, "a name in quotation marks", cfg.AudioDevice)
			}
		case "audio_delay_ms":
			if n, ok := v.(int64); ok && 0 <= n && n <= maxAudioDelayMs {
				cfg.AudioDelay = time.Duration(n) * time.Millisecond
			} else {
				bad(key, fmt.Sprintf("a whole number from 0 to %d", maxAudioDelayMs), cfg.AudioDelay.Milliseconds())
			}
		case "hostname", "ssh":
			// Applied by the groovypi-setup script at boot.
		default:
			problems = append(problems, fmt.Sprintf("%s is not a known setting, ignoring it", key))
		}
	}
	return cfg, problems
}

// parseSettings reads the file as TOML. If it is not valid TOML it is read line
// by line instead, so that a forgotten quotation mark costs one setting rather
// than all of them.
func parseSettings(text string) (values map[string]any, problems []string) {
	text = strings.TrimPrefix(text, "\ufeff") // some Windows editors add it
	if strings.ContainsRune(text, 0) {
		return nil, []string{"the settings file is not plain text, using the defaults; save it with UTF-8 encoding"}
	}
	if _, err := toml.Decode(text, &values); err == nil {
		return values, nil
	}
	values = map[string]any{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			break // there are no sections; groovypi-setup stops here too
		}
		var one map[string]any
		if _, err := toml.Decode(line, &one); err != nil {
			problems = append(problems, fmt.Sprintf("line %d cannot be understood, ignoring it: %s", i+1, line))
			continue
		}
		for key, v := range one {
			if _, twice := values[key]; twice {
				problems = append(problems, fmt.Sprintf("line %d sets %s again, ignoring it", i+1, key))
				continue
			}
			values[key] = v
		}
	}
	return values, problems
}
