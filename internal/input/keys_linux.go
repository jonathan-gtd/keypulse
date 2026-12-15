//go:build linux

package input

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// linuxKey describes a Linux key code in Windows terms, so that key names,
// categories and hands are the same in the data whichever system counted
// them: vk is the Windows virtual-key id used by keys.go, scan and e0 the PC
// scan code that handFor expects.
type linuxKey struct {
	vk   int
	scan uint16
	e0   bool
}

// Linux key codes 1 to 88 are the PC set 1 scan codes of the main block. This
// table gives the virtual key each one produces with a US layout.
var usVK = map[uint16]int{
	1: 0x1B, 2: '1', 3: '2', 4: '3', 5: '4', 6: '5', 7: '6', 8: '7', 9: '8', 10: '9', 11: '0',
	12: 0xBD, 13: 0xBB, 14: 0x08, 15: 0x09,
	16: 'Q', 17: 'W', 18: 'E', 19: 'R', 20: 'T', 21: 'Y', 22: 'U', 23: 'I', 24: 'O', 25: 'P',
	26: 0xDB, 27: 0xDD, 28: 0x0D, 29: 0xA2,
	30: 'A', 31: 'S', 32: 'D', 33: 'F', 34: 'G', 35: 'H', 36: 'J', 37: 'K', 38: 'L',
	39: 0xBA, 40: 0xDE, 41: 0xC0, 42: 0xA0, 43: 0xDC,
	44: 'Z', 45: 'X', 46: 'C', 47: 'V', 48: 'B', 49: 'N', 50: 'M',
	51: 0xBC, 52: 0xBE, 53: 0xBF, 54: 0xA1, 55: 0x6A, 56: 0xA4, 57: 0x20, 58: 0x14,
	59: 0x70, 60: 0x71, 61: 0x72, 62: 0x73, 63: 0x74, 64: 0x75, 65: 0x76, 66: 0x77, 67: 0x78, 68: 0x79,
	69: 0x90, 70: 0x91,
	71: 0x67, 72: 0x68, 73: 0x69, 74: 0x6D, 75: 0x64, 76: 0x65, 77: 0x66, 78: 0x6B,
	79: 0x61, 80: 0x62, 81: 0x63, 82: 0x60, 83: 0x6E,
	86: 0xE2, 87: 0x7A, 88: 0x7B,
}

// frVK lists the keys whose virtual key differs on the French AZERTY layout
// (Windows kbdfr): the letters follow what the key types, like on Windows.
var frVK = map[uint16]int{
	12: 0xDB, 13: 0xBB,
	16: 'A', 17: 'Z', 26: 0xDD, 27: 0xBA,
	30: 'Q', 39: 'M', 40: 0xC0, 41: 0xDE, 43: 0xDC,
	44: 'W', 50: 0xBC, 51: 0xBE, 52: 0xBF, 53: 0xDF,
}

// extendedKeys are the keys Windows reports with an E0 prefix, and the
// scan code that goes with it.
var extendedKeys = map[uint16]linuxKey{
	96:  {numpadEnter, 0x1C, true}, // KEY_KPENTER
	97:  {0xA3, 0x1D, true},        // KEY_RIGHTCTRL
	98:  {0x6F, 0x35, true},        // KEY_KPSLASH
	99:  {0x2C, 0x37, true},        // KEY_SYSRQ
	100: {0xA5, 0x38, true},        // KEY_RIGHTALT
	102: {0x24, 0x47, true},        // KEY_HOME
	103: {0x26, 0x48, true},        // KEY_UP
	104: {0x21, 0x49, true},        // KEY_PAGEUP
	105: {0x25, 0x4B, true},        // KEY_LEFT
	106: {0x27, 0x4D, true},        // KEY_RIGHT
	107: {0x23, 0x4F, true},        // KEY_END
	108: {0x28, 0x50, true},        // KEY_DOWN
	109: {0x22, 0x51, true},        // KEY_PAGEDOWN
	110: {0x2D, 0x52, true},        // KEY_INSERT
	111: {0x2E, 0x53, true},        // KEY_DELETE
	113: {0xAD, 0x20, true},        // KEY_MUTE
	114: {0xAE, 0x2E, true},        // KEY_VOLUMEDOWN
	115: {0xAF, 0x30, true},        // KEY_VOLUMEUP
	119: {0x13, 0x45, false},       // KEY_PAUSE
	125: {0x5B, 0x5B, true},        // KEY_LEFTMETA
	126: {0x5C, 0x5C, true},        // KEY_RIGHTMETA
	127: {0x5D, 0x5D, true},        // KEY_COMPOSE
	163: {0xB0, 0x19, true},        // KEY_NEXTSONG
	164: {0xB3, 0x22, true},        // KEY_PLAYPAUSE
	165: {0xB1, 0x10, true},        // KEY_PREVIOUSSONG
	166: {0xB2, 0x24, true},        // KEY_STOPCD
}

// keyTable maps every Linux key code keypulse knows for one layout.
func keyTable(layout string) map[uint16]linuxKey {
	t := make(map[uint16]linuxKey, len(usVK)+len(extendedKeys))
	for code, vk := range usVK {
		t[code] = linuxKey{vk: vk, scan: code}
	}
	if layout == "fr" {
		for code, vk := range frVK {
			t[code] = linuxKey{vk: vk, scan: code}
		}
	}
	for code, k := range extendedKeys {
		t[code] = k
	}
	return t
}

// detectLayout returns the first layout of the KDE keyboard settings, then
// of the system keyboard configuration, "us" when neither says.
func detectLayout() string {
	if dir, err := os.UserConfigDir(); err == nil {
		if l := iniValue(filepath.Join(dir, "kxkbrc"), "LayoutList="); l != "" {
			return firstLayout(l)
		}
	}
	if l := iniValue("/etc/X11/xorg.conf.d/00-keyboard.conf", `Option "XkbLayout"`); l != "" {
		return firstLayout(strings.Trim(strings.TrimSpace(l), `"`))
	}
	if l := iniValue("/etc/vconsole.conf", "KEYMAP="); l != "" {
		return firstLayout(strings.Trim(l, `"`))
	}
	return "us"
}

func firstLayout(list string) string {
	l, _, _ := strings.Cut(list, ",")
	l, _, _ = strings.Cut(l, "-") // vconsole: fr-latin9
	return strings.ToLower(strings.TrimSpace(l))
}

// iniValue returns what follows prefix on the first line that starts with it.
func iniValue(path, prefix string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if v, ok := strings.CutPrefix(line, prefix); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
