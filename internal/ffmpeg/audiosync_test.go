package ffmpeg

import (
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The audio output is headerless PCM that the data plane pairs with video by
// position, so audio that starts late or drops out must be written as
// silence. Without that the gap closes up and everything after it plays early.
func TestBuildCommand_KeepsAudioAlignedAcrossGapsWithFFmpeg(t *testing.T) {
	ffmpegPath := findFFBinary("ffmpeg")
	if ffmpegPath == "" {
		t.Skip("ffmpeg not found")
	}
	const (
		rate   = 48000
		length = 3.0 // seconds of video
	)
	cases := []struct {
		name      string
		makeAudio []string // lavfi audio input + output options
		wantTone  []float64
		wantQuiet []float64
	}{
		{
			name:      "audio starts 1 s after video",
			makeAudio: []string{"-itsoffset", "1", "-f", "lavfi", "-i", "sine=f=1000:r=48000:d=2"},
			wantQuiet: []float64{0.2, 0.8},
			wantTone:  []float64{1.3, 2.7},
		},
		{
			name: "1 s dropout",
			// Shift the second half 1 s later. Not aselect: in ffmpeg 8.0.1
			// (Ubuntu 26.04) it keeps every frame, so there is no gap to fill.
			makeAudio: []string{"-f", "lavfi", "-i", "sine=f=1000:r=48000:d=2",
				"-af", "asetpts='PTS+gte(T,1)/TB'"},
			wantTone:  []float64{0.5, 2.3, 2.7},
			wantQuiet: []float64{1.3, 1.7},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			src := filepath.Join(dir, "src.mkv")
			args := []string{"-hide_banner", "-v", "error",
				"-f", "lavfi", "-i", "color=c=gray:s=64x48:r=30000/1001:d=3"}
			args = append(args, tc.makeAudio...)
			args = append(args, "-c:v", "mpeg4", "-c:a", "pcm_s16le", src)
			if out, err := exec.CommandContext(ctx, ffmpegPath, args...).CombinedOutput(); err != nil {
				t.Fatalf("make source: %v\n%s", err, out)
			}

			pcmPath := filepath.Join(dir, "audio.pcm")
			cmd := BuildCommand(ctx, PipelineSpec{
				FFmpegPath:  ffmpegPath,
				InputURL:    src,
				SourceProbe: &ProbeResult{Width: 64, Height: 48, FrameRate: 29.97, AudioRate: rate},
				OutputWidth: 64, OutputHeight: 48,
				AspectMode:      "letterbox",
				AudioSampleRate: rate, AudioChannels: 2,
				VideoPipePath: filepath.Join(dir, "video.raw"),
				AudioPipePath: pcmPath,
			})
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("pipeline: %v\n%s", err, out)
			}
			pcm, err := os.ReadFile(pcmPath)
			if err != nil {
				t.Fatal(err)
			}
			if got := float64(len(pcm)) / (rate * 4); got < length-0.1 || got > length+0.1 {
				t.Errorf("audio is %.2f s long, want %.2f s to match the video", got, length)
			}
			// peak is the loudest left-channel sample in the 50 ms after at.
			peak := func(at float64) int {
				loudest := 0
				for i := int(at * rate); i < int((at+0.05)*rate) && i*4+2 <= len(pcm); i++ {
					loudest = max(loudest, abs(int(int16(binary.LittleEndian.Uint16(pcm[i*4:])))))
				}
				return loudest
			}
			for _, at := range tc.wantTone {
				if peak(at) < 500 {
					t.Errorf("no tone at %.1f s", at)
				}
			}
			for _, at := range tc.wantQuiet {
				if peak(at) > 50 {
					t.Errorf("tone at %.1f s, want silence", at)
				}
			}
		})
	}
}

func TestBuildCommand_VisualizerFillsAudioGaps(t *testing.T) {
	cmd := BuildCommand(context.Background(), PipelineSpec{
		InputURL:    "http://radio/stream",
		OutputWidth: 720, OutputHeight: 480,
		AudioSampleRate: 48000, AudioChannels: 2,
		VideoPipePath: "pipe:3", AudioPipePath: "pipe:4",
		Visualizer: VisualizerSpec{Enabled: true, Mode: VisualizerModeRetroAnalyzer, RequiredFiltersAvailable: true},
	})
	joined := strings.Join(cmd.Args, " ")
	if !strings.Contains(joined, "-map 0:a:0 -af aresample=async=1:first_pts=0 ") {
		t.Errorf("visualizer audio output does not fill gaps: %s", joined)
	}
}

// A 4:3 720x480 DVD frame already has the raster's exact shape, so the
// aspect chain must pass its pixels through. Fitting it into a 640-wide
// square-pixel canvas first threw away horizontal detail.
func TestBuildFilterChain_DVDFramePassesThroughUnscaledWithFFmpeg(t *testing.T) {
	ffmpegPath := findFFBinary("ffmpeg")
	if ffmpegPath == "" {
		t.Skip("ffmpeg not found")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	render := func(vf string) []byte {
		out, err := exec.CommandContext(ctx, ffmpegPath,
			"-hide_banner", "-v", "error",
			"-f", "lavfi", "-i", "testsrc2=s=720x480:r=30000/1001,setsar=8/9,format=yuv420p",
			"-vf", vf, "-frames:v", "1", "-pix_fmt", "bgr24", "-f", "rawvideo", "-",
		).Output()
		if err != nil {
			t.Fatalf("ffmpeg failed: %v\nchain=%s", err, vf)
		}
		return out
	}
	got := render(buildFilterChain(PipelineSpec{
		SourceProbe: &ProbeResult{Width: 720, Height: 480, FrameRate: 29.97},
		OutputWidth: 720, OutputHeight: 480, AspectMode: "letterbox",
	}))
	if string(got) != string(render("format=bgr24")) {
		t.Error("the filter chain resampled a frame that already fits the raster")
	}
}
