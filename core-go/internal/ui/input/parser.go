package input

import "encoding/binary"

const (
	inputEventSize = 24

	evSYN = 0x00
	evKEY = 0x01
	evABS = 0x03

	synReport = 0x00

	keyRelease = 0
	keyPress   = 1
	keyRepeat  = 2

	absX           = 0x00
	absY           = 0x01
	absMTSlot      = 0x2f
	absMTPosX      = 0x35
	absMTPosY      = 0x36
	absMTTrackID   = 0x39
	btnTouch       = 0x14a
	btnLeft        = 0x110

	keyEsc        = 1
	key1          = 2
	key0          = 11
	keyMinus      = 12
	keyEqual      = 13
	keyBackspace  = 14
	keyTab        = 15
	keyLeftBrace  = 26
	keyRightBrace = 27
	keyEnter      = 28
	keyLeftCtrl   = 29
	keySemicolon  = 39
	keyApostrophe = 40
	keyGrave      = 41
	keyLeftShift  = 42
	keyBackslash  = 43
	keyComma      = 51
	keyDot        = 52
	keySlash      = 53
	keyRightShift = 54
	keyLeftAlt    = 56
	keySpace      = 57
	keyCapsLock   = 58
	keyF1         = 59
	keyF10        = 68
	keyF11        = 87
	keyF12        = 88
	keyKPEnter    = 96
	keyRightCtrl  = 97
	keyRightAlt   = 100
	keyHome       = 102
	keyUp         = 103
	keyPageUp     = 104
	keyLeft       = 105
	keyRight      = 106
	keyEnd        = 107
	keyDown       = 108
	keyPageDown   = 109
	keyDelete     = 111
	keyPower      = 116
	keyLeftMeta   = 125
	keyRightMeta  = 126
)

type rawInputEvent struct {
	Sec   uint64
	Usec  uint64
	Type  uint16
	Code  uint16
	Value int32
}

func decodeInputEvent(b []byte) (rawInputEvent, bool) {
	if len(b) < inputEventSize {
		return rawInputEvent{}, false
	}
	return rawInputEvent{
		Sec:   binary.LittleEndian.Uint64(b[0:8]),
		Usec:  binary.LittleEndian.Uint64(b[8:16]),
		Type:  binary.LittleEndian.Uint16(b[16:18]),
		Code:  binary.LittleEndian.Uint16(b[18:20]),
		Value: int32(binary.LittleEndian.Uint32(b[20:24])),
	}, true
}

type mtSlotState struct {
	trackID int32
	x       int
	y       int
}

// MTState tracks Linux Type-B multitouch state and produces clean press/move/release events.
type MTState struct {
	slot        int
	slots       [10]mtSlotState
	btnTouch    bool
	hasBtnTouch bool
	prevPressed bool
	lastRawX    int
	lastRawY    int
	lastEmitX   int
	lastEmitY   int
	hasEmit     bool
	dirty       bool
	mapFn       func(rawX, rawY int) (int, int)
}

func NewMTState(mapFn func(rawX, rawY int) (int, int)) *MTState {
	st := &MTState{mapFn: mapFn}
	for i := range st.slots {
		st.slots[i].trackID = -1
	}
	return st
}

// Feed consumes one raw input_event and emits a TouchEvent on SYN_REPORT when state changed.
func (s *MTState) Feed(ev rawInputEvent) (TouchEvent, bool) {
	switch ev.Type {
	case evABS:
		switch ev.Code {
		case absMTSlot:
			if ev.Value >= 0 && int(ev.Value) < len(s.slots) {
				s.slot = int(ev.Value)
			}
		case absMTTrackID:
			s.slots[s.slot].trackID = ev.Value
			s.dirty = true
		case absMTPosX:
			s.slots[s.slot].x = int(ev.Value)
			s.dirty = true
		case absMTPosY:
			s.slots[s.slot].y = int(ev.Value)
			s.dirty = true
		case absX:
			if ev.Value > 0 || s.slots[0].trackID < 0 {
				s.slots[0].x = int(ev.Value)
				s.dirty = true
			}
		case absY:
			if ev.Value > 0 || s.slots[0].trackID < 0 {
				s.slots[0].y = int(ev.Value)
				s.dirty = true
			}
		}
	case evKEY:
		if ev.Code == btnTouch || ev.Code == btnLeft {
			s.hasBtnTouch = true
			s.btnTouch = ev.Value != 0
			s.dirty = true
		}
	case evSYN:
		if ev.Code != synReport || !s.dirty {
			return TouchEvent{}, false
		}
		s.dirty = false

		pressed := false
		rawX, rawY := s.lastRawX, s.lastRawY
		for i := range s.slots {
			if s.slots[i].trackID >= 0 {
				pressed = true
				rawX = s.slots[i].x
				rawY = s.slots[i].y
				break
			}
		}
		if s.hasBtnTouch {
			if !s.btnTouch {
				pressed = false
			} else if !pressed {
				pressed = true
				rawX = s.slots[0].x
				rawY = s.slots[0].y
			}
		}

		if pressed {
			s.lastRawX = rawX
			s.lastRawY = rawY
		}
		justPressed := pressed && !s.prevPressed
		justReleased := !pressed && s.prevPressed
		if !pressed && !justReleased {
			return TouchEvent{}, false
		}
		s.prevPressed = pressed

		lx, ly := rawX, rawY
		if s.mapFn != nil {
			lx, ly = s.mapFn(rawX, rawY)
		}
		if !justPressed && !justReleased && pressed && s.hasEmit {
			dx := lx - s.lastEmitX
			if dx < 0 {
				dx = -dx
			}
			dy := ly - s.lastEmitY
			if dy < 0 {
				dy = -dy
			}
			if dx <= 2 && dy <= 2 {
				return TouchEvent{}, false
			}
		}
		if justReleased {
			s.hasEmit = false
		} else {
			s.lastEmitX = lx
			s.lastEmitY = ly
			s.hasEmit = true
		}
		return TouchEvent{
			X:            lx,
			Y:            ly,
			RawX:         rawX,
			RawY:         rawY,
			Pressed:      pressed,
			JustPressed:  justPressed,
			JustReleased: justReleased,
		}, true
	}
	return TouchEvent{}, false
}

var charMap = map[uint16][2]string{
	key1: {"1", "!"}, 3: {"2", "@"}, 4: {"3", "#"}, 5: {"4", "$"}, 6: {"5", "%"},
	7: {"6", "^"}, 8: {"7", "&"}, 9: {"8", "*"}, 10: {"9", "("}, key0: {"0", ")"},
	keyMinus: {"-", "_"}, keyEqual: {"=", "+"},
	16: {"q", "Q"}, 17: {"w", "W"}, 18: {"e", "E"}, 19: {"r", "R"}, 20: {"t", "T"},
	21: {"y", "Y"}, 22: {"u", "U"}, 23: {"i", "I"}, 24: {"o", "O"}, 25: {"p", "P"},
	keyLeftBrace: {"[", "{"}, keyRightBrace: {"]", "}"},
	30: {"a", "A"}, 31: {"s", "S"}, 32: {"d", "D"}, 33: {"f", "F"}, 34: {"g", "G"},
	35: {"h", "H"}, 36: {"j", "J"}, 37: {"k", "K"}, 38: {"l", "L"},
	keySemicolon: {";", ":"}, keyApostrophe: {"'", "\""}, keyGrave: {"`", "~"},
	keyBackslash: {"\\", "|"},
	44: {"z", "Z"}, 45: {"x", "X"}, 46: {"c", "C"}, 47: {"v", "V"}, 48: {"b", "B"},
	49: {"n", "N"}, 50: {"m", "M"},
	keyComma: {",", "<"}, keyDot: {".", ">"}, keySlash: {"/", "?"},
	keySpace: {" ", " "},
}

var specialKeyNames = map[uint16]string{
	keyEsc: "esc", keyBackspace: "backspace", keyTab: "tab", keyEnter: "enter",
	keyKPEnter: "enter", keyHome: "home", keyUp: "up", keyPageUp: "page_up",
	keyLeft: "left", keyRight: "right", keyEnd: "end", keyDown: "down",
	keyPageDown: "page_down", keyDelete: "delete",
	keyF1: "f1", 60: "f2", 61: "f3", 62: "f4", 63: "f5", 64: "f6", 65: "f7", 66: "f8",
	67: "f9", keyF10: "f10", keyF11: "f11", keyF12: "f12",
}

// KbdState maintains modifier keys and decodes physical keyboard events.
type KbdState struct {
	ctrl     bool
	alt      bool
	shift    bool
	meta     bool
	capsLock bool
}

func (k *KbdState) Feed(ev rawInputEvent) (KeyEvent, bool) {
	if ev.Type != evKEY {
		return KeyEvent{}, false
	}
	pressed := ev.Value == keyPress || ev.Value == keyRepeat
	repeat := ev.Value == keyRepeat
	switch ev.Code {
	case keyLeftCtrl, keyRightCtrl:
		k.ctrl = pressed
		return KeyEvent{}, false
	case keyLeftAlt, keyRightAlt:
		k.alt = pressed
		return KeyEvent{}, false
	case keyLeftShift, keyRightShift:
		k.shift = pressed
		return KeyEvent{}, false
	case keyLeftMeta, keyRightMeta:
		k.meta = pressed
		return KeyEvent{}, false
	case keyCapsLock:
		if ev.Value == keyPress {
			k.capsLock = !k.capsLock
		}
		return KeyEvent{}, false
	}
	if !pressed {
		return KeyEvent{}, false
	}
	out := KeyEvent{
		Code:    ev.Code,
		Ctrl:    k.ctrl,
		Alt:     k.alt,
		Shift:   k.shift,
		Meta:    k.meta,
		Pressed: true,
		Repeat:  repeat,
	}
	if sp, ok := specialKeyNames[ev.Code]; ok {
		out.Key = sp
		return out, true
	}
	if pair, ok := charMap[ev.Code]; ok {
		ch := pair[0]
		isLetter := len(ch) == 1 && ch[0] >= 'a' && ch[0] <= 'z'
		upper := k.shift
		if isLetter && k.capsLock {
			upper = !upper
		}
		if upper {
			ch = pair[1]
		}
		out.Text = ch
		out.Key = pair[0]
		return out, true
	}
	return KeyEvent{}, false
}
