package main

import (
	"bytes"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/render"
)

func TestParseArgs(t *testing.T) {
	o, err := parseArgs(nil, io.Discard)
	if err != nil || o != (options{config: defaultConfigPath}) {
		t.Errorf("no arguments: %+v, %v", o, err)
	}
	o, err = parseArgs(strings.Fields("-config x.toml -port 4000 -pattern=240p -log-level debug -version"), io.Discard)
	if err != nil || o != (options{config: "x.toml", port: 4000, pattern: &render.Preset240p, logLevel: slog.LevelDebug, version: true}) {
		t.Errorf("all arguments: %+v, %v", o, err)
	}
	for _, bad := range []string{"-port 70000", "-port -1", "-pattern=576i", "-pattern", "-log-level loud", "-nosuch", "extra"} {
		var out bytes.Buffer
		if _, err := parseArgs(strings.Fields(bad), &out); err == nil || out.Len() == 0 {
			t.Errorf("%q: err %v, said %q", bad, err, out.String())
		}
	}
}

// The appliance's units must use arguments this program understands.
func TestParseArgs_SystemdUnits(t *testing.T) {
	units, err := filepath.Glob("../../appliance/groovypi/rootfs/common/etc/systemd/system/*.service")
	if err != nil || len(units) == 0 {
		t.Fatalf("no units found: %v", err)
	}
	patterns := 0
	for _, unit := range units {
		text, err := os.ReadFile(unit)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for line := range strings.Lines(string(text)) {
			cmd, ok := strings.CutPrefix(strings.TrimSpace(line), "ExecStart=/usr/local/bin/groovypi-receiver")
			if !ok {
				continue
			}
			found = true
			o, err := parseArgs(strings.Fields(cmd), io.Discard)
			if err != nil {
				t.Errorf("%s: %v", unit, err)
			}
			if o.config != defaultConfigPath {
				t.Errorf("%s reads %s", unit, o.config)
			}
			if o.pattern != nil {
				patterns++
			}
		}
		if !found {
			t.Errorf("%s does not start the receiver", unit)
		}
	}
	if patterns != 1 {
		t.Errorf("%d units show the pattern, want 1", patterns)
	}
}

func TestRun(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"-version"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), version) {
		t.Errorf("-version: %d, %q", code, out.String())
	}
	if code := run([]string{"-h"}, &out, &errOut); code != 0 {
		t.Errorf("-h: %d", code)
	}
	if code := run([]string{"-pattern=x"}, &out, &errOut); code != 2 {
		t.Errorf("bad argument: %d", code)
	}
	if runtime.GOOS == "linux" {
		return // would open this machine's display
	}
	errOut.Reset()
	if code := run(nil, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "Raspberry Pi") {
		t.Errorf("%d, %q", code, errOut.String())
	}
}

// stuckWriter takes nothing until released.
type stuckWriter struct {
	release chan struct{}
	buf     bytes.Buffer
}

func (w *stuckWriter) Write(p []byte) (int, error) {
	<-w.release
	return w.buf.Write(p)
}

func TestAsyncWriter(t *testing.T) {
	w := &stuckWriter{release: make(chan struct{})}
	a := newAsyncWriter(w)
	line := []byte("line\n")
	start := time.Now()
	const n = logQueue * 2
	for range n {
		if got, err := a.Write(line); got != len(line) || err != nil {
			t.Fatal(got, err)
		}
	}
	line[0] = 'X' // the caller may reuse its buffer
	if took := time.Since(start); took > time.Second {
		t.Errorf("writing blocked for %v", took)
	}
	close(w.release)
	a.close(5 * time.Second)
	_, _ = a.Write(line) // harmless after close
	text := w.buf.String()
	if got := strings.Count(text, "line\n"); got < logQueue || got > logQueue+1 {
		t.Errorf("%d lines came through", got)
	}
	if !strings.Contains(text, "log lines dropped") || strings.Contains(text, "X") {
		t.Errorf("unexpected output ending %q", text[len(text)-60:])
	}
}

func TestAsyncWriter_CloseGivesUp(t *testing.T) {
	w := &stuckWriter{release: make(chan struct{})}
	a := newAsyncWriter(w)
	_, _ = a.Write([]byte("line\n"))
	start := time.Now()
	a.close(20 * time.Millisecond)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("close took %v", took)
	}
	close(w.release)
}
