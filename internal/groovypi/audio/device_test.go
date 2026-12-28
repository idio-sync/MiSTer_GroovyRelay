package audio

import (
	"strings"
	"testing"
)

const piCards = ` 0 [vc4hdmi0       ]: vc4-hdmi - vc4-hdmi-0
                      vc4-hdmi-0
 1 [Headphones     ]: bcm2835_headpho - bcm2835 Headphones
                      bcm2835 Headphones
 2 [Device         ]: USB-Audio - USB [Audio] Device
                      Acme USB [Audio] Device at usb-0000:01:00.0-1.3, full speed
`

func TestResolveDevice(t *testing.T) {
	for _, c := range []struct {
		device    string
		card, dev int
		errHas    string
	}{
		{device: "", card: 1},
		{device: "headphones", card: 1},
		{device: " Headphones ", card: 1},
		{device: "Device", card: 2},
		{device: "hw:0,3", card: 0, dev: 3},
		{device: "hw:7", card: 7},
		{device: "hw:Device,1", card: 2, dev: 1},
		{device: "nope", errHas: "vc4hdmi0, Headphones, Device"},
		{device: "hw:1,x", errHas: "not a device number"},
		{device: "hw:1,-1", errHas: "not a device number"},
		{device: "hw:", errHas: "not found"},
		{device: "hw:-1", errHas: "not found"},
	} {
		card, dev, err := resolveDevice(c.device, piCards)
		if c.errHas != "" {
			if err == nil || !strings.Contains(err.Error(), c.errHas) {
				t.Errorf("resolveDevice(%q) error = %v, want one containing %q", c.device, err, c.errHas)
			}
			continue
		}
		if err != nil || card != c.card || dev != c.dev {
			t.Errorf("resolveDevice(%q) = %d, %d, %v; want %d, %d", c.device, card, dev, err, c.card, c.dev)
		}
	}
	for _, text := range []string{"", "--- no soundcards ---\n"} {
		if _, _, err := resolveDevice("", text); err == nil || !strings.Contains(err.Error(), "no sound cards") {
			t.Errorf("with cards %q: error = %v", text, err)
		}
	}
	if got := pcmPath(1, 0); got != "/dev/snd/pcmC1D0p" {
		t.Errorf("pcmPath = %q", got)
	}
}
