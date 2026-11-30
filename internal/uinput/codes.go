package uinput

import (
	"fmt"
	"strings"
)

// Event types from <linux/input-event-codes.h>.
const (
	EvSyn uint16 = 0x00
	EvKey uint16 = 0x01
	EvRel uint16 = 0x02
	EvAbs uint16 = 0x03
)

// Sync codes.
const (
	SynReport uint16 = 0
)

// Relative axes.
const (
	RelX     uint16 = 0x00
	RelY     uint16 = 0x01
	RelWheel uint16 = 0x08
)

// Absolute axes.
const (
	AbsX uint16 = 0x00
	AbsY uint16 = 0x01
)

// Mouse buttons.
const (
	BtnLeft   uint16 = 0x110
	BtnRight  uint16 = 0x111
	BtnMiddle uint16 = 0x112
)

// Bus type.
const (
	BusUSB uint16 = 0x03
)

// Key codes from <linux/input-event-codes.h>.
const (
	KeyEsc        uint16 = 1
	Key1          uint16 = 2
	Key2          uint16 = 3
	Key3          uint16 = 4
	Key4          uint16 = 5
	Key5          uint16 = 6
	Key6          uint16 = 7
	Key7          uint16 = 8
	Key8          uint16 = 9
	Key9          uint16 = 10
	Key0          uint16 = 11
	KeyMinus      uint16 = 12
	KeyEqual      uint16 = 13
	KeyBackspace  uint16 = 14
	KeyTab        uint16 = 15
	KeyQ          uint16 = 16
	KeyW          uint16 = 17
	KeyE          uint16 = 18
	KeyR          uint16 = 19
	KeyT          uint16 = 20
	KeyY          uint16 = 21
	KeyU          uint16 = 22
	KeyI          uint16 = 23
	KeyO          uint16 = 24
	KeyP          uint16 = 25
	KeyLeftBrace  uint16 = 26
	KeyRightBrace uint16 = 27
	KeyEnter      uint16 = 28
	KeyLeftCtrl   uint16 = 29
	KeyA          uint16 = 30
	KeyS          uint16 = 31
	KeyD          uint16 = 32
	KeyF          uint16 = 33
	KeyG          uint16 = 34
	KeyH          uint16 = 35
	KeyJ          uint16 = 36
	KeyK          uint16 = 37
	KeyL          uint16 = 38
	KeySemicolon  uint16 = 39
	KeyApostrophe uint16 = 40
	KeyGrave      uint16 = 41
	KeyLeftShift  uint16 = 42
	KeyBackslash  uint16 = 43
	KeyZ          uint16 = 44
	KeyX          uint16 = 45
	KeyC          uint16 = 46
	KeyV          uint16 = 47
	KeyB          uint16 = 48
	KeyN          uint16 = 49
	KeyM          uint16 = 50
	KeyComma      uint16 = 51
	KeyDot        uint16 = 52
	KeySlash      uint16 = 53
	KeyRightShift uint16 = 54
	KeyLeftAlt    uint16 = 56
	KeySpace      uint16 = 57
	KeyCapsLock   uint16 = 58
	KeyF1         uint16 = 59
	KeyF2         uint16 = 60
	KeyF3         uint16 = 61
	KeyF4         uint16 = 62
	KeyF5         uint16 = 63
	KeyF6         uint16 = 64
	KeyF7         uint16 = 65
	KeyF8         uint16 = 66
	KeyF9         uint16 = 67
	KeyF10        uint16 = 68
	KeyF11        uint16 = 87
	KeyF12        uint16 = 88
	KeyUp         uint16 = 103
	KeyLeft       uint16 = 105
	KeyRight      uint16 = 106
	KeyDown       uint16 = 108
	KeyDelete     uint16 = 111
	KeyLeftMeta   uint16 = 125
)

type keyMapping struct {
	Code  uint16
	Shift bool
}

var namedKeys = map[string]uint16{
	"esc":       KeyEsc,
	"escape":    KeyEsc,
	"enter":     KeyEnter,
	"return":    KeyEnter,
	"tab":       KeyTab,
	"backspace": KeyBackspace,
	"space":     KeySpace,
	"delete":    KeyDelete,
	"del":       KeyDelete,
	"up":        KeyUp,
	"down":      KeyDown,
	"left":      KeyLeft,
	"right":     KeyRight,
	"ctrl":      KeyLeftCtrl,
	"lctrl":     KeyLeftCtrl,
	"alt":       KeyLeftAlt,
	"lalt":      KeyLeftAlt,
	"shift":     KeyLeftShift,
	"lshift":    KeyLeftShift,
	"rshift":    KeyRightShift,
	"super":     KeyLeftMeta,
	"meta":      KeyLeftMeta,
	"win":       KeyLeftMeta,
	"capslock":  KeyCapsLock,
	"f1":        KeyF1,
	"f2":        KeyF2,
	"f3":        KeyF3,
	"f4":        KeyF4,
	"f5":        KeyF5,
	"f6":        KeyF6,
	"f7":        KeyF7,
	"f8":        KeyF8,
	"f9":        KeyF9,
	"f10":       KeyF10,
	"f11":       KeyF11,
	"f12":       KeyF12,
}

var charToKey = map[rune]keyMapping{
	'a': {KeyA, false}, 'b': {KeyB, false}, 'c': {KeyC, false}, 'd': {KeyD, false},
	'e': {KeyE, false}, 'f': {KeyF, false}, 'g': {KeyG, false}, 'h': {KeyH, false},
	'i': {KeyI, false}, 'j': {KeyJ, false}, 'k': {KeyK, false}, 'l': {KeyL, false},
	'm': {KeyM, false}, 'n': {KeyN, false}, 'o': {KeyO, false}, 'p': {KeyP, false},
	'q': {KeyQ, false}, 'r': {KeyR, false}, 's': {KeyS, false}, 't': {KeyT, false},
	'u': {KeyU, false}, 'v': {KeyV, false}, 'w': {KeyW, false}, 'x': {KeyX, false},
	'y': {KeyY, false}, 'z': {KeyZ, false},
	'A': {KeyA, true}, 'B': {KeyB, true}, 'C': {KeyC, true}, 'D': {KeyD, true},
	'E': {KeyE, true}, 'F': {KeyF, true}, 'G': {KeyG, true}, 'H': {KeyH, true},
	'I': {KeyI, true}, 'J': {KeyJ, true}, 'K': {KeyK, true}, 'L': {KeyL, true},
	'M': {KeyM, true}, 'N': {KeyN, true}, 'O': {KeyO, true}, 'P': {KeyP, true},
	'Q': {KeyQ, true}, 'R': {KeyR, true}, 'S': {KeyS, true}, 'T': {KeyT, true},
	'U': {KeyU, true}, 'V': {KeyV, true}, 'W': {KeyW, true}, 'X': {KeyX, true},
	'Y': {KeyY, true}, 'Z': {KeyZ, true},
	'1': {Key1, false}, '2': {Key2, false}, '3': {Key3, false}, '4': {Key4, false},
	'5': {Key5, false}, '6': {Key6, false}, '7': {Key7, false}, '8': {Key8, false},
	'9': {Key9, false}, '0': {Key0, false},
	'!': {Key1, true}, '@': {Key2, true}, '#': {Key3, true}, '$': {Key4, true},
	'%': {Key5, true}, '^': {Key6, true}, '&': {Key7, true}, '*': {Key8, true},
	'(': {Key9, true}, ')': {Key0, true},
	'-': {KeyMinus, false}, '_': {KeyMinus, true},
	'=': {KeyEqual, false}, '+': {KeyEqual, true},
	'[': {KeyLeftBrace, false}, '{': {KeyLeftBrace, true},
	']': {KeyRightBrace, false}, '}': {KeyRightBrace, true},
	'\\': {KeyBackslash, false}, '|': {KeyBackslash, true},
	';': {KeySemicolon, false}, ':': {KeySemicolon, true},
	'\'': {KeyApostrophe, false}, '"': {KeyApostrophe, true},
	'`': {KeyGrave, false}, '~': {KeyGrave, true},
	',': {KeyComma, false}, '<': {KeyComma, true},
	'.': {KeyDot, false}, '>': {KeyDot, true},
	'/': {KeySlash, false}, '?': {KeySlash, true},
	' ':  {KeySpace, false},
	'\n': {KeyEnter, false},
	'\t': {KeyTab, false},
}

// ResolveKey resolves a key name (e.g. "ctrl", "enter", "a") to a Linux evdev keycode.
func ResolveKey(name string) (uint16, error) {
	lower := strings.ToLower(strings.TrimSpace(name))
	if code, ok := namedKeys[lower]; ok {
		return code, nil
	}
	runes := []rune(lower)
	if len(runes) == 1 {
		if km, ok := charToKey[runes[0]]; ok {
			return km.Code, nil
		}
	}
	return 0, fmt.Errorf("uinput: unknown key %q", name)
}
