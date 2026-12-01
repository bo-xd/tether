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
	BtnSide   uint16 = 0x113
	BtnExtra  uint16 = 0x114
)

// Bus type.
const (
	BusUSB uint16 = 0x03
)

// Key codes from <linux/input-event-codes.h>.
const (
	KeyEsc            uint16 = 1
	Key1              uint16 = 2
	Key2              uint16 = 3
	Key3              uint16 = 4
	Key4              uint16 = 5
	Key5              uint16 = 6
	Key6              uint16 = 7
	Key7              uint16 = 8
	Key8              uint16 = 9
	Key9              uint16 = 10
	Key0              uint16 = 11
	KeyMinus          uint16 = 12
	KeyEqual          uint16 = 13
	KeyBackspace      uint16 = 14
	KeyTab            uint16 = 15
	KeyQ              uint16 = 16
	KeyW              uint16 = 17
	KeyE              uint16 = 18
	KeyR              uint16 = 19
	KeyT              uint16 = 20
	KeyY              uint16 = 21
	KeyU              uint16 = 22
	KeyI              uint16 = 23
	KeyO              uint16 = 24
	KeyP              uint16 = 25
	KeyLeftBrace      uint16 = 26
	KeyRightBrace     uint16 = 27
	KeyEnter          uint16 = 28
	KeyLeftCtrl       uint16 = 29
	KeyA              uint16 = 30
	KeyS              uint16 = 31
	KeyD              uint16 = 32
	KeyF              uint16 = 33
	KeyG              uint16 = 34
	KeyH              uint16 = 35
	KeyJ              uint16 = 36
	KeyK              uint16 = 37
	KeyL              uint16 = 38
	KeySemicolon      uint16 = 39
	KeyApostrophe     uint16 = 40
	KeyGrave          uint16 = 41
	KeyLeftShift      uint16 = 42
	KeyBackslash      uint16 = 43
	KeyZ              uint16 = 44
	KeyX              uint16 = 45
	KeyC              uint16 = 46
	KeyV              uint16 = 47
	KeyB              uint16 = 48
	KeyN              uint16 = 49
	KeyM              uint16 = 50
	KeyComma          uint16 = 51
	KeyDot            uint16 = 52
	KeySlash          uint16 = 53
	KeyRightShift     uint16 = 54
	KeyKPAsterisk     uint16 = 55
	KeyLeftAlt        uint16 = 56
	KeySpace          uint16 = 57
	KeyCapsLock       uint16 = 58
	KeyF1             uint16 = 59
	KeyF2             uint16 = 60
	KeyF3             uint16 = 61
	KeyF4             uint16 = 62
	KeyF5             uint16 = 63
	KeyF6             uint16 = 64
	KeyF7             uint16 = 65
	KeyF8             uint16 = 66
	KeyF9             uint16 = 67
	KeyF10            uint16 = 68
	KeyNumLock        uint16 = 69
	KeyScrollLock     uint16 = 70
	KeyF11            uint16 = 87
	KeyF12            uint16 = 88
	KeyKPEnter        uint16 = 96
	KeyRightCtrl      uint16 = 97
	KeySysRq          uint16 = 99
	KeyRightAlt       uint16 = 100
	KeyHome           uint16 = 102
	KeyUp             uint16 = 103
	KeyPageUp         uint16 = 104
	KeyLeft           uint16 = 105
	KeyRight          uint16 = 106
	KeyEnd            uint16 = 107
	KeyDown           uint16 = 108
	KeyPageDown       uint16 = 109
	KeyInsert         uint16 = 110
	KeyDelete         uint16 = 111
	KeyMute           uint16 = 113
	KeyVolumeDown     uint16 = 114
	KeyVolumeUp       uint16 = 115
	KeyPause          uint16 = 119
	KeyLeftMeta       uint16 = 125
	KeyRightMeta      uint16 = 126
	KeyMenu           uint16 = 139
	KeyNextSong       uint16 = 163
	KeyPlayPause      uint16 = 164
	KeyPreviousSong   uint16 = 165
	KeyStopCD         uint16 = 166
	KeyF13            uint16 = 183
	KeyF14            uint16 = 184
	KeyF15            uint16 = 185
	KeyF16            uint16 = 186
	KeyF17            uint16 = 187
	KeyF18            uint16 = 188
	KeyF19            uint16 = 189
	KeyF20            uint16 = 190
	KeyF21            uint16 = 191
	KeyF22            uint16 = 192
	KeyF23            uint16 = 193
	KeyF24            uint16 = 194
	KeyPrint          uint16 = 210
	KeyBrightnessDown uint16 = 224
	KeyBrightnessUp   uint16 = 225
	KeyMicMute        uint16 = 248
)

type keyMapping struct {
	Code  uint16
	Shift bool
}

var namedKeys = map[string]uint16{
	"esc":             KeyEsc,
	"escape":          KeyEsc,
	"enter":           KeyEnter,
	"return":          KeyEnter,
	"kpenter":         KeyKPEnter,
	"tab":             KeyTab,
	"backspace":       KeyBackspace,
	"bs":              KeyBackspace,
	"space":           KeySpace,
	"delete":          KeyDelete,
	"del":             KeyDelete,
	"insert":          KeyInsert,
	"ins":             KeyInsert,
	"home":            KeyHome,
	"end":             KeyEnd,
	"pageup":          KeyPageUp,
	"page_up":         KeyPageUp,
	"pgup":            KeyPageUp,
	"prior":           KeyPageUp,
	"pagedown":        KeyPageDown,
	"page_down":       KeyPageDown,
	"pgdn":            KeyPageDown,
	"next":            KeyPageDown,
	"up":              KeyUp,
	"arrowup":         KeyUp,
	"down":            KeyDown,
	"arrowdown":       KeyDown,
	"left":            KeyLeft,
	"arrowleft":       KeyLeft,
	"right":           KeyRight,
	"arrowright":      KeyRight,
	"ctrl":            KeyLeftCtrl,
	"control":         KeyLeftCtrl,
	"lctrl":           KeyLeftCtrl,
	"ctrl_l":          KeyLeftCtrl,
	"rctrl":           KeyRightCtrl,
	"ctrl_r":          KeyRightCtrl,
	"alt":             KeyLeftAlt,
	"lalt":            KeyLeftAlt,
	"alt_l":           KeyLeftAlt,
	"ralt":            KeyRightAlt,
	"alt_r":           KeyRightAlt,
	"altgr":           KeyRightAlt,
	"shift":           KeyLeftShift,
	"lshift":          KeyLeftShift,
	"shift_l":         KeyLeftShift,
	"rshift":          KeyRightShift,
	"shift_r":         KeyRightShift,
	"super":           KeyLeftMeta,
	"meta":            KeyLeftMeta,
	"win":             KeyLeftMeta,
	"cmd":             KeyLeftMeta,
	"command":         KeyLeftMeta,
	"lsuper":          KeyLeftMeta,
	"lmeta":           KeyLeftMeta,
	"super_l":         KeyLeftMeta,
	"rsuper":          KeyRightMeta,
	"rmeta":           KeyRightMeta,
	"super_r":         KeyRightMeta,
	"capslock":        KeyCapsLock,
	"caps_lock":       KeyCapsLock,
	"numlock":         KeyNumLock,
	"num_lock":        KeyNumLock,
	"scrolllock":      KeyScrollLock,
	"scroll_lock":     KeyScrollLock,
	"print":           KeyPrint,
	"printscreen":     KeyPrint,
	"prtsc":           KeyPrint,
	"sysrq":           KeySysRq,
	"pause":           KeyPause,
	"break":           KeyPause,
	"menu":            KeyMenu,
	"contextmenu":     KeyMenu,
	"mute":            KeyMute,
	"audiomute":       KeyMute,
	"micmute":         KeyMicMute,
	"volumedown":      KeyVolumeDown,
	"audiovolumedown": KeyVolumeDown,
	"volumeup":        KeyVolumeUp,
	"audiovolumeup":   KeyVolumeUp,
	"playpause":       KeyPlayPause,
	"medianext":       KeyNextSong,
	"mediaprev":       KeyPreviousSong,
	"mediastop":       KeyStopCD,
	"brightnessdown":  KeyBrightnessDown,
	"brightnessup":    KeyBrightnessUp,
	"minus":           KeyMinus,
	"equal":           KeyEqual,
	"equals":          KeyEqual,
	"plus":            KeyEqual,
	"slash":           KeySlash,
	"backslash":       KeyBackslash,
	"comma":           KeyComma,
	"period":          KeyDot,
	"dot":             KeyDot,
	"semicolon":       KeySemicolon,
	"apostrophe":      KeyApostrophe,
	"quote":           KeyApostrophe,
	"grave":           KeyGrave,
	"backtick":        KeyGrave,
	"leftbracket":     KeyLeftBrace,
	"bracketleft":     KeyLeftBrace,
	"rightbracket":    KeyRightBrace,
	"bracketright":    KeyRightBrace,
	"f1":              KeyF1,
	"f2":              KeyF2,
	"f3":              KeyF3,
	"f4":              KeyF4,
	"f5":              KeyF5,
	"f6":              KeyF6,
	"f7":              KeyF7,
	"f8":              KeyF8,
	"f9":              KeyF9,
	"f10":             KeyF10,
	"f11":             KeyF11,
	"f12":             KeyF12,
	"f13":             KeyF13,
	"f14":             KeyF14,
	"f15":             KeyF15,
	"f16":             KeyF16,
	"f17":             KeyF17,
	"f18":             KeyF18,
	"f19":             KeyF19,
	"f20":             KeyF20,
	"f21":             KeyF21,
	"f22":             KeyF22,
	"f23":             KeyF23,
	"f24":             KeyF24,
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
	'\r': {KeyEnter, false},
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
