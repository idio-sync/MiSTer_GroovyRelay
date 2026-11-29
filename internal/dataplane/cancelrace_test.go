package dataplane

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/fakemister"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/ffmpeg"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovy"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovynet"
)

// Cancelling a plane's context also kills its ffmpeg (exec.CommandContext),
// so a pause, seek or stop in the first moments of a cast reaches the
// prebuffer or tick loop with ctx.Done, the process exit and the video EOF
// all ready at once. Run must report the cancellation: the manager keeps
// the session on context.Canceled but ends it on any other result, which
// is how an early DLNA Pause used to drop the whole session.
func TestPlane_CancelThatKillsSourceReportsCancellation(t *testing.T) {
	for _, tc := range []struct{ name, prebuffer string }{
		{"prebuffer", ""},
		{"tick loop", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.prebuffer != "" {
				t.Setenv("GROOVY_PREBUFFER_FIELDS", tc.prebuffer)
			}
			listener, err := fakemister.NewListener("127.0.0.1:0")
			requireUDPSockets(t, err)
			t.Cleanup(func() { _ = listener.Close() })
			listener.EnableACKs(false)
			cmds := make(chan fakemister.Command, 64)
			fields := make(chan fakemister.FieldEvent, 64)
			audios := make(chan fakemister.AudioEvent, 8)
			go listener.RunWithFields(cmds, fields, audios, func() uint32 { return 240 * 120 * 3 })
			go func() {
				for range cmds {
				}
			}()
			go func() {
				for range fields {
				}
			}()
			addr := listener.Addr().(*net.UDPAddr)
			sender, err := groovynet.NewSender("127.0.0.1", addr.Port, 0)
			requireUDPSockets(t, err)
			t.Cleanup(func() { _ = sender.Close() })

			origSpawn := spawnProcess
			t.Cleanup(func() { spawnProcess = origSpawn })
			// select picks randomly among ready cases, so repeat enough
			// times that a wrong pick would show.
			for i := 0; i < 20; i++ {
				proc := newStubProcess()
				proc.Stop() // already killed: Done closed, video at EOF
				spawnProcess = func(context.Context, ffmpeg.PipelineSpec) (processHandle, error) { return proc, nil }
				plane := NewPlane(PlaneConfig{
					Sender:              sender,
					SpawnSpec:           ffmpeg.PipelineSpec{SourceProbe: &ffmpeg.ProbeResult{}, SuppressAudioOutput: true},
					Modeline:            groovy.NTSC480i60,
					FieldWidth:          240,
					FieldHeight:         120,
					BytesPerPixel:       3,
					RGBMode:             groovy.RGBMode888,
					SuppressAudioOutput: true,
				})
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				done := make(chan error, 1)
				go func() { done <- plane.Run(ctx) }()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("iteration %d: Run() = %v, want context.Canceled", i, err)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("iteration %d: Run did not return", i)
				}
			}
		})
	}
}
