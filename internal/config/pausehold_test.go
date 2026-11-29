package config

import (
	"strings"
	"testing"
	"time"
)

func TestSectionedValidate_PauseHoldMinutesRange(t *testing.T) {
	for _, good := range []int{0, 1, MaxPauseHoldMinutes} {
		s := &Sectioned{Bridge: defaultBridge()}
		s.Bridge.MiSTer.Host = "10.0.0.2"
		s.Bridge.Video.PauseHoldMinutes = good
		if err := s.Validate(); err != nil {
			t.Errorf("PauseHoldMinutes=%d: Validate() = %v, want nil", good, err)
		}
	}
	for _, bad := range []int{-1, MaxPauseHoldMinutes + 1} {
		s := &Sectioned{Bridge: defaultBridge()}
		s.Bridge.MiSTer.Host = "10.0.0.2"
		s.Bridge.Video.PauseHoldMinutes = bad
		err := s.Validate()
		if err == nil || !strings.Contains(err.Error(), "bridge.video.pause_hold_minutes") {
			t.Errorf("PauseHoldMinutes=%d: Validate() = %v, want bridge.video.pause_hold_minutes error", bad, err)
		}
	}
}

func TestPauseHoldDuration(t *testing.T) {
	if d := defaultBridge().Video.PauseHoldDuration(); d != DefaultPauseHoldMinutes*time.Minute {
		t.Errorf("default PauseHoldDuration = %v, want %d minutes", d, DefaultPauseHoldMinutes)
	}
	// A config without the key gets the default; an explicit 0 turns it off.
	if v := loadVideo(t, "modeline = \"NTSC_480i\"\n"); v.PauseHoldMinutes != DefaultPauseHoldMinutes {
		t.Errorf("PauseHoldMinutes with the key absent = %d, want %d", v.PauseHoldMinutes, DefaultPauseHoldMinutes)
	}
	if v := loadVideo(t, "pause_hold_minutes = 0\n"); v.PauseHoldMinutes != 0 {
		t.Errorf("explicit pause_hold_minutes = 0 loaded as %d, want 0 (off)", v.PauseHoldMinutes)
	}
	if d := (VideoConfig{PauseHoldMinutes: 5}).PauseHoldDuration(); d != 5*time.Minute {
		t.Errorf("PauseHoldDuration(5) = %v, want 5m", d)
	}
	if v := loadVideo(t, "pause_hold_minutes = 15\n"); v.PauseHoldMinutes != 15 {
		t.Errorf("loaded PauseHoldMinutes = %d, want 15", v.PauseHoldMinutes)
	}
}
