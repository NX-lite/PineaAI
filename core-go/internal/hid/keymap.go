package hid

import (
	"fmt"
	"math"
	"strings"
)

const (
	ModCtrl   byte = 0x01
	ModShift  byte = 0x02
	ModAlt    byte = 0x04
	ModMeta   byte = 0x08
	ModRCtrl  byte = 0x10
	ModRShift byte = 0x20
	ModRAlt   byte = 0x40
	ModRMeta  byte = 0x80
)

var modifierNames = map[string]byte{
	"ctrl":    ModCtrl,
	"control": ModCtrl,
	"lctrl":   ModCtrl,
	"shift":   ModShift,
	"lshift":  ModShift,
	"alt":     ModAlt,
	"option":  ModAlt,
	"lalt":    ModAlt,
	"meta":    ModMeta,
	"cmd":     ModMeta,
	"command": ModMeta,
	"win":     ModMeta,
	"super":   ModMeta,
	"gui":     ModMeta,
	"lmeta":   ModMeta,
	"rctrl":   ModRCtrl,
	"rshift":  ModRShift,
	"ralt":    ModRAlt,
	"rmeta":   ModRMeta,
}

var specialKeycodes = map[string]byte{
	"enter":       0x28,
	"return":      0x28,
	"esc":         0x29,
	"escape":      0x29,
	"backspace":   0x2A,
	"tab":         0x2B,
	"space":       0x2C,
	"minus":       0x2D,
	"equal":       0x2E,
	"leftbrace":   0x2F,
	"rightbrace":  0x30,
	"backslash":   0x31,
	"semicolon":   0x33,
	"apostrophe":  0x34,
	"grave":       0x35,
	"comma":       0x36,
	"dot":         0x37,
	"period":      0x37,
	"slash":       0x38,
	"capslock":    0x39,
	"f1":          0x3A,
	"f2":          0x3B,
	"f3":          0x3C,
	"f4":          0x3D,
	"f5":          0x3E,
	"f6":          0x3F,
	"f7":          0x40,
	"f8":          0x41,
	"f9":          0x42,
	"f10":         0x43,
	"f11":         0x44,
	"f12":         0x45,
	"printscreen": 0x46,
	"scrolllock":  0x47,
	"pause":       0x48,
	"insert":      0x49,
	"home":        0x4A,
	"pageup":      0x4B,
	"delete":      0x4C,
	"del":         0x4C,
	"end":         0x4D,
	"pagedown":    0x4E,
	"right":       0x4F,
	"left":        0x50,
	"down":        0x51,
	"up":          0x52,
}

type hidKey struct {
	mod   byte
	usage byte
}

var punctuationMap = map[rune]hidKey{
	' ':  {0, 0x2C},
	'\n': {0, 0x28},
	'\r': {0, 0x28},
	'\t': {0, 0x2B},
	'-':  {0, 0x2D},
	'_':  {ModShift, 0x2D},
	'=':  {0, 0x2E},
	'+':  {ModShift, 0x2E},
	'[':  {0, 0x2F},
	'{':  {ModShift, 0x2F},
	']':  {0, 0x30},
	'}':  {ModShift, 0x30},
	'\\': {0, 0x31},
	'|':  {ModShift, 0x31},
	';':  {0, 0x33},
	':':  {ModShift, 0x33},
	'\'': {0, 0x34},
	'"':  {ModShift, 0x34},
	'`':  {0, 0x35},
	'~':  {ModShift, 0x35},
	',':  {0, 0x36},
	'<':  {ModShift, 0x36},
	'.':  {0, 0x37},
	'>':  {ModShift, 0x37},
	'/':  {0, 0x38},
	'?':  {ModShift, 0x38},
	'!':  {ModShift, 0x1E},
	'@':  {ModShift, 0x1F},
	'#':  {ModShift, 0x20},
	'$':  {ModShift, 0x21},
	'%':  {ModShift, 0x22},
	'^':  {ModShift, 0x23},
	'&':  {ModShift, 0x24},
	'*':  {ModShift, 0x25},
	'(':  {ModShift, 0x26},
	')':  {ModShift, 0x27},
}

// CharToHID maps an ASCII character into (modifier, usageID).
func CharToHID(ch rune) (byte, byte, bool) {
	if ch >= 'a' && ch <= 'z' {
		return 0, 0x04 + byte(ch-'a'), true
	}
	if ch >= 'A' && ch <= 'Z' {
		return ModShift, 0x04 + byte(ch-'A'), true
	}
	if ch >= '1' && ch <= '9' {
		return 0, 0x1E + byte(ch-'1'), true
	}
	if ch == '0' {
		return 0, 0x27, true
	}
	if k, ok := punctuationMap[ch]; ok {
		return k.mod, k.usage, true
	}
	return 0, 0, false
}

// KeysToHID converts key names (e.g. ["ctrl", "c"]) into (modifier, usageIDs[:6]).
func KeysToHID(keys []string) (byte, []byte, error) {
	var mod byte
	usages := make([]byte, 0, 6)
	seen := make(map[byte]bool, 6)

	for _, raw := range keys {
		key := strings.ToLower(strings.TrimSpace(raw))
		if key == "" {
			continue
		}
		if m, ok := modifierNames[key]; ok {
			mod |= m
			continue
		}
		if code, ok := specialKeycodes[key]; ok {
			if !seen[code] && len(usages) < 6 {
				seen[code] = true
				usages = append(usages, code)
			}
			continue
		}
		runes := []rune(strings.ToLower(raw))
		if len(runes) == 1 {
			_, code, ok := CharToHID(runes[0])
			if ok {
				if !seen[code] && len(usages) < 6 {
					seen[code] = true
					usages = append(usages, code)
				}
				continue
			}
		}
		return 0, nil, fmt.Errorf("unknown HID key name: %s", raw)
	}
	return mod, usages, nil
}

// ButtonToMask maps left/right/middle button names to HID bitmasks.
func ButtonToMask(button string) (byte, error) {
	name := strings.ToLower(strings.TrimSpace(button))
	if name == "" {
		name = "left"
	}
	switch name {
	case "left":
		return 0x01, nil
	case "right":
		return 0x02, nil
	case "middle":
		return 0x04, nil
	default:
		return 0, fmt.Errorf("unsupported mouse button: %s", button)
	}
}

// NormToAbsU16 maps normalized [0, 1000] coordinate to HID absolute [1, 32767].
func NormToAbsU16(v float64) uint16 {
	c := clampFloat(v, 0, 1000)
	mapped := math.Round(1.0 + (c/1000.0)*32766.0)
	if mapped < 1 {
		return 1
	}
	if mapped > 32767 {
		return 32767
	}
	return uint16(mapped)
}

func clampFloat(v, lo, hi float64) float64 {
	if math.IsNaN(v) {
		return lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// BuildTouchpadReport builds a 6-byte absolute touchpad report.
func BuildTouchpadReport(xNorm, yNorm float64, buttons byte, wheel int) []byte {
	x := NormToAbsU16(xNorm)
	y := NormToAbsU16(yNorm)
	w := byte(int8(clampInt(wheel, -127, 127)))
	return []byte{
		buttons & 0x07,
		byte(x & 0xFF),
		byte(x >> 8),
		byte(y & 0xFF),
		byte(y >> 8),
		w,
	}
}

// BuildMouseReport builds a 4-byte relative mouse report.
func BuildMouseReport(dx, dy int, buttons byte, wheel int) []byte {
	return []byte{
		buttons & 0x07,
		byte(int8(clampInt(dx, -127, 127))),
		byte(int8(clampInt(dy, -127, 127))),
		byte(int8(clampInt(wheel, -127, 127))),
	}
}

// BuildKeyboardReport builds a 6-byte or 8-byte boot keyboard report.
func BuildKeyboardReport(modifier byte, usages []byte, reportLength int) []byte {
	full := make([]byte, 8)
	full[0] = modifier
	for i := 0; i < len(usages) && i < 6; i++ {
		full[2+i] = usages[i]
	}
	if reportLength > 0 && reportLength < len(full) {
		return full[:reportLength]
	}
	return full
}
