//go:build linux

package input

import (
	"testing"

	"github.com/jonathan-gtd/keypulse/internal/stats"
)

func TestKeyTableLayouts(t *testing.T) {
	us, fr := keyTable("us"), keyTable("fr")
	for _, c := range []struct {
		code   uint16
		us, fr string
		hand   stats.Hand
	}{
		{16, "Q", "A", stats.HandLeft}, // KEY_Q, where AZERTY has A
		{30, "A", "Q", stats.HandLeft}, // KEY_A
		{39, "OEM_1", "M", stats.HandRight},
		{97, "RCTRL", "RCTRL", stats.HandRight},
		{96, "NUMPAD_ENTER", "NUMPAD_ENTER", stats.HandNone},
		{125, "LWIN", "LWIN", stats.HandLeft},
		{57, "SPACE", "SPACE", stats.HandNone},
	} {
		u, f := us[c.code], fr[c.code]
		if keyNames[u.vk] != c.us || keyNames[f.vk] != c.fr {
			t.Errorf("code %d: got %s / %s, want %s / %s", c.code, keyNames[u.vk], keyNames[f.vk], c.us, c.fr)
		}
		if h := handFor(f.scan, f.e0); h != c.hand {
			t.Errorf("code %d: hand %v, want %v", c.code, h, c.hand)
		}
	}
}

func TestFirstLayout(t *testing.T) {
	for in, want := range map[string]string{"fr": "fr", "us,fr": "us", "fr-latin9": "fr", " FR ": "fr"} {
		if got := firstLayout(in); got != want {
			t.Errorf("firstLayout(%q) = %q, want %q", in, got, want)
		}
	}
}
