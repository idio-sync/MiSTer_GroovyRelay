//go:build integration

package integration

import (
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/config"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/core"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
)

// TestScenario_PauseHold casts a clip with bridge.video.pause_hold_minutes
// set, pauses, and asserts the MiSTer keeps receiving fields but no audio
// and no CLOSE; resume then reaches the new INIT with no CLOSE in between,
// and Stop finally closes the video.
func TestScenario_PauseHold(t *testing.T) {
	sample := ensureSampleMP4(t, "10s.mp4", 10)
	// Same early-exit retry as TestScenario_Pause: a fast runner can finish
	// the transcode before the pause lands.
	const maxAttempts = 4
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attemptPauseHoldScenario(t, sample) {
			return
		}
	}
	t.Fatalf("data plane exited before pause could be exercised in %d attempts", maxAttempts)
}

func attemptPauseHoldScenario(t *testing.T, sample string) bool {
	t.Helper()
	h := newScenarioHarness(t, func(b *config.BridgeConfig) { b.Video.PauseHoldMinutes = 1 })

	if err := h.Manager.StartSession(defaultRequest(sample, "pause-hold-clip")); err != nil {
		t.Fatalf("start: %v", err)
	}
	time.Sleep(1 * time.Second)

	if err := h.Manager.Pause(); err != nil {
		if h.Manager.Status().State == core.StateIdle {
			t.Logf("pause: plane exited before ramp completed (%v); retrying", err)
			h.cleanup()
			return false
		}
		t.Fatalf("pause: %v", err)
	}
	if st := h.Manager.Status(); st.State != core.StatePaused {
		t.Fatalf("state after pause = %v, want paused", st.State)
	}
	time.Sleep(200 * time.Millisecond)
	before := h.Recorder.Snapshot()

	time.Sleep(500 * time.Millisecond)
	during := h.Recorder.Snapshot()
	if grew := during.Counts[groovy.CmdBlitFieldVSync] - before.Counts[groovy.CmdBlitFieldVSync]; grew < 15 {
		t.Errorf("held pause sent %d BLITs in 500 ms, want the still resent every field", grew)
	}
	if grew := during.AudioBytes - before.AudioBytes; grew > 0 {
		t.Errorf("held pause sent %d audio bytes, want silence", grew)
	}
	if n := during.Counts[groovy.CmdClose]; n != 0 {
		t.Errorf("CLOSE sent %d times by the held pause, want 0", n)
	}

	if err := h.Manager.Play(); err != nil {
		t.Fatalf("play: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if h.Recorder.Snapshot().AudioBytes > during.AudioBytes {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	resumed := h.Recorder.Snapshot()
	if resumed.AudioBytes <= during.AudioBytes {
		t.Error("no audio after resume; the resumed plane did not start")
	}
	if got := resumed.Counts[groovy.CmdInit]; got != 2 {
		t.Errorf("INITs after resume = %d, want 2 (cast + resume)", got)
	}
	if n := resumed.Counts[groovy.CmdClose]; n != 0 {
		t.Errorf("CLOSE sent %d times between pause and resume, want 0", n)
	}

	if err := h.Manager.Stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if n := h.Recorder.Snapshot().Counts[groovy.CmdClose]; n == 0 {
		t.Error("no CLOSE after stop, want the video closed")
	}
	return true
}
