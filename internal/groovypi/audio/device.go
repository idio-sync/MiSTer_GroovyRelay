package audio

import (
	"fmt"
	"strconv"
	"strings"
)

// defaultDevice is the card id the Pi's driver gives the headphone jack.
const defaultDevice = "headphones"

type soundCard struct {
	number int
	id     string
}

// parseCards reads /proc/asound/cards, where each card has a line such as
//
//	0 [Headphones     ]: bcm2835_headpho - bcm2835 Headphones
//
// followed by a longer description, which is skipped.
func parseCards(text string) []soundCard {
	var cards []soundCard
	for line := range strings.Lines(text) {
		num, rest, ok := strings.Cut(line, "[")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(num))
		if err != nil {
			continue
		}
		id, _, ok := strings.Cut(rest, "]:")
		if !ok {
			continue
		}
		cards = append(cards, soundCard{number: n, id: strings.TrimSpace(id)})
	}
	return cards
}

// resolveDevice turns a configured device into card and PCM device numbers.
// It accepts a card id, or "hw:CARD,DEV" where CARD is a number or an id and
// ",DEV" is optional. Empty means the headphone jack.
func resolveDevice(device, cardsText string) (card, dev int, err error) {
	name := strings.TrimSpace(device)
	if name == "" {
		name = defaultDevice
	}
	if spec, isHW := strings.CutPrefix(name, "hw:"); isHW {
		cardPart, devPart, hasDev := strings.Cut(spec, ",")
		if hasDev {
			dev, err = strconv.Atoi(devPart)
			if err != nil || dev < 0 {
				return 0, 0, fmt.Errorf("audio device %q: %q is not a device number", device, devPart)
			}
		}
		if n, err := strconv.Atoi(cardPart); err == nil && n >= 0 {
			return n, dev, nil
		}
		name = cardPart
	}
	cards := parseCards(cardsText)
	ids := make([]string, 0, len(cards))
	for _, c := range cards {
		if strings.EqualFold(c.id, name) {
			return c.number, dev, nil
		}
		ids = append(ids, c.id)
	}
	if len(ids) == 0 {
		return 0, 0, fmt.Errorf("audio device %q not found: the system has no sound cards", device)
	}
	return 0, 0, fmt.Errorf("audio device %q not found; sound cards present: %s",
		device, strings.Join(ids, ", "))
}

func pcmPath(card, dev int) string {
	return fmt.Sprintf("/dev/snd/pcmC%dD%dp", card, dev)
}
