package workflow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDockerLatestTagTracksMainBranch(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatalf("read ci workflow: %v", err)
	}

	workflow := string(data)
	want := "type=raw,value=latest,enable=${{ github.ref == 'refs/heads/main' }}"
	if !strings.Contains(workflow, want) {
		t.Fatalf("latest tag rule missing:\nwant workflow to contain %q", want)
	}

	legacyReleaseRule := "type=raw,value=latest,enable=${{ startsWith(github.ref, 'refs/tags/v') }}"
	if strings.Contains(workflow, legacyReleaseRule) {
		t.Fatalf("latest still tracks release tags via %q", legacyReleaseRule)
	}
}

// The image is Linux-only, so a failed test or a missing runner on Windows or
// macOS must not hold it back. `needs` on a matrix job waits for every leg, so
// Linux has to be a job of its own.
func TestDockerImageWaitsOnlyForLinuxTests(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatalf("read ci workflow: %v", err)
	}
	workflow := strings.ReplaceAll(string(data), "\r\n", "\n")
	for _, want := range []string{
		"\n  build-image:\n    runs-on: ${{ matrix.runner }}\n    needs: test-linux\n",
		"\n  test-linux:\n    name: test (ubuntu-latest)\n    runs-on: ubuntu-latest\n    steps: &test-steps\n",
		"os: [windows-latest, macos-latest]\n    runs-on: ${{ matrix.os }}\n    steps: *test-steps\n",
	} {
		if !strings.Contains(workflow, want) {
			t.Errorf("ci workflow does not contain %q", want)
		}
	}
}
