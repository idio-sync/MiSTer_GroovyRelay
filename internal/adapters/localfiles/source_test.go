package localfiles

import (
	"testing"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/adapters"
)

// The chassis folds this adapter into its INPUT lamp.
func TestAdapterReportsSourceAvailability(t *testing.T) {
	t.Parallel()
	a := &Adapter{}
	var v adapters.SourceAvailabilityViewer = a
	if v.SourceID() != a.Name() {
		t.Errorf("SourceID = %q, want %q", v.SourceID(), a.Name())
	}
	if v.Configured() != a.IsEnabled() {
		t.Errorf("Configured = %v, want IsEnabled %v", v.Configured(), a.IsEnabled())
	}
}
