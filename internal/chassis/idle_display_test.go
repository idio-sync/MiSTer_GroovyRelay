package chassis

import (
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/adapters"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/core"
)

// The idle display may only state what the bridge actually knows: the filled
// memories and the catalog size. It used to print a fixed "MISTER LINK OK ·
// 4MS · 12 PRESETS · 90 CHANNELS" whatever was configured.
func TestIdleSecondary_CountsWhatIsConfigured(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		presets, channels int
		want              string
	}{
		{0, 0, "PASTE URL TO CAST"},
		{0, 84, "84 CHANNELS · PASTE URL OR PICK CHANNEL"},
		{3, 84, "3 PRESETS · 84 CHANNELS · PASTE URL OR PICK PRESET"},
		{1, 1, "1 PRESET · 1 CHANNEL · PASTE URL OR PICK PRESET"},
		{2, 0, "2 PRESETS · PASTE URL OR PICK PRESET"},
	} {
		if got := idleSecondary(tc.presets, tc.channels); got != tc.want {
			t.Errorf("idleSecondary(%d, %d) = %q, want %q", tc.presets, tc.channels, got, tc.want)
		}
	}
}

func TestIdleSnapshot_DisplayMatchesPresetBankAndCatalog(t *testing.T) {
	t.Parallel()
	cfg := nonZeroConfig()
	cfg.PresetViewer = bundledFakeViewer() // 3 filled slots
	cfg.StreamsCatalogViewer = fakeCatalogViewer{providers: []adapters.CatalogProvider{{
		ID: "mtv-rewind",
		Groups: []adapters.CatalogGroup{{ID: "g", Channels: []adapters.CatalogChannel{
			{ID: "1stday"}, {ID: "80s"}, {ID: "90s"}, {ID: "00s"},
		}}},
	}}}
	got := idleSnapshot(cfg, time.Now())
	if want := "3 PRESETS · 4 CHANNELS · PASTE URL OR PICK PRESET"; got.VFD.Secondary != want {
		t.Fatalf("idle Secondary = %q, want %q", got.VFD.Secondary, want)
	}
}

func TestSnapshot_ShowsWhyTheLastCastFailedThenReturnsToStandby(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 5, 21, 22, 47, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                         string
		state                        core.State
		failure                      core.SessionFailure
		after                        time.Duration
		primary, secondary, tertiary string
	}{
		{"unreachable", core.StateIdle, core.SessionFailure{Reason: core.FailureMisterUnreachable, Title: "Alien", At: at}, time.Second,
			"CAST FAILED", "MISTER NOT RESPONDING", "Alien"},
		{"unplayable", core.StateIdle, core.SessionFailure{Reason: core.FailureSourceUnplayable, Title: "Alien", At: at}, time.Second,
			"CAST FAILED", "SOURCE COULD NOT BE PLAYED", "Alien"},
		{"other", core.StateIdle, core.SessionFailure{Reason: core.FailurePlayback, At: at}, time.Second,
			"CAST FAILED", "PLAYBACK ERROR", ""},
		{"expired", core.StateIdle, core.SessionFailure{Reason: core.FailurePlayback, At: at}, castFailureHold,
			"STANDBY", "PASTE URL TO CAST", ""},
		{"none", core.StateIdle, core.SessionFailure{}, 0,
			"STANDBY", "PASTE URL TO CAST", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sv := &fakeSessionViewer{view: core.StatusHomeView{State: tc.state, LastFailure: tc.failure}}
			got := snapshotFromSession(nonZeroConfig(), sv, nil, nil, nil, nil, at.Add(tc.after))
			if got.State != StateIdle {
				t.Errorf("State = %q, want idle", got.State)
			}
			if got.VFD.Primary != tc.primary || got.VFD.Secondary != tc.secondary || got.VFD.Tertiary != tc.tertiary {
				t.Errorf("VFD = %q / %q / %q, want %q / %q / %q", got.VFD.Primary, got.VFD.Secondary, got.VFD.Tertiary,
					tc.primary, tc.secondary, tc.tertiary)
			}
		})
	}
}
