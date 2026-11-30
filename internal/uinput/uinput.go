package uinput

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	uinputMaxNameSize = 80
	uinputIoctlBase   = uintptr('U')

	iocNone  = 0
	iocWrite = 1
)

func ioc(dir, typ, nr, size uintptr) uintptr {
	return (dir << 30) | (size << 16) | (typ << 8) | nr
}

func io(typ, nr uintptr) uintptr {
	return ioc(iocNone, typ, nr, 0)
}

func iow(typ, nr, size uintptr) uintptr {
	return ioc(iocWrite, typ, nr, size)
}

var (
	uiDevCreate  = io(uinputIoctlBase, 1)
	uiDevDestroy = io(uinputIoctlBase, 2)
	uiDevSetup   = iow(uinputIoctlBase, 3, unsafe.Sizeof(UinputSetup{}))
	uiAbsSetup   = iow(uinputIoctlBase, 4, unsafe.Sizeof(UinputAbsSetup{}))
	uiSetEvBit   = iow(uinputIoctlBase, 100, 4)
	uiSetKeyBit  = iow(uinputIoctlBase, 101, 4)
	uiSetRelBit  = iow(uinputIoctlBase, 102, 4)
	uiSetAbsBit  = iow(uinputIoctlBase, 103, 4)
)

// InputID mirrors struct input_id from <linux/input.h>.
type InputID struct {
	BusType uint16
	Vendor  uint16
	Product uint16
	Version uint16
}

// UinputSetup mirrors struct uinput_setup from <linux/uinput.h>.
type UinputSetup struct {
	ID           InputID
	Name         [uinputMaxNameSize]byte
	FFEffectsMax uint32
}

// InputAbsInfo mirrors struct input_absinfo from <linux/input.h>.
type InputAbsInfo struct {
	Value      int32
	Minimum    int32
	Maximum    int32
	Fuzz       int32
	Flat       int32
	Resolution int32
}

// UinputAbsSetup mirrors struct uinput_abs_setup from <linux/uinput.h>.
type UinputAbsSetup struct {
	Code    uint16
	_       uint16
	AbsInfo InputAbsInfo
}

// InputEvent mirrors struct input_event from <linux/input.h> on 64-bit Linux.
type InputEvent struct {
	Time  syscall.Timeval
	Type  uint16
	Code  uint16
	Value int32
}

// Device represents a virtual keyboard + mouse backed by /dev/uinput.
type Device struct {
	file   *os.File
	DryRun bool
	Events []InputEvent
}

// OpenVirtualDevice opens /dev/uinput and registers a virtual keyboard/mouse device.
// When dryRun is true, no kernel device is opened and events are recorded in Events.
func OpenVirtualDevice(name string, dryRun bool) (*Device, error) {
	if dryRun {
		return &Device{DryRun: true}, nil
	}
	if name == "" {
		name = "ai-control-virtual-input"
	}

	f, err := os.OpenFile("/dev/uinput", os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("uinput: open /dev/uinput: %w", err)
	}

	d := &Device{file: f}
	if err := d.configure(name); err != nil {
		_ = f.Close()
		return nil, err
	}
	// Give compositor (Hyprland/libinput) a brief moment to register the new input device.
	time.Sleep(80 * time.Millisecond)
	return d, nil
}

func (d *Device) ioctl(req uintptr, arg uintptr) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, d.file.Fd(), req, arg)
	if errno != 0 {
		return errno
	}
	return nil
}

func (d *Device) configure(name string) error {
	for _, ev := range []uint16{EvSyn, EvKey, EvRel, EvAbs} {
		if err := d.ioctl(uiSetEvBit, uintptr(ev)); err != nil {
			return fmt.Errorf("uinput: UI_SET_EVBIT(%d): %w", ev, err)
		}
	}
	for code := uint16(1); code <= 248; code++ {
		if err := d.ioctl(uiSetKeyBit, uintptr(code)); err != nil {
			return fmt.Errorf("uinput: UI_SET_KEYBIT(%d): %w", code, err)
		}
	}
	for _, btn := range []uint16{BtnLeft, BtnRight, BtnMiddle} {
		if err := d.ioctl(uiSetKeyBit, uintptr(btn)); err != nil {
			return fmt.Errorf("uinput: UI_SET_KEYBIT(btn %d): %w", btn, err)
		}
	}
	for _, rel := range []uint16{RelX, RelY, RelWheel} {
		if err := d.ioctl(uiSetRelBit, uintptr(rel)); err != nil {
			return fmt.Errorf("uinput: UI_SET_RELBIT(%d): %w", rel, err)
		}
	}
	for _, abs := range []uint16{AbsX, AbsY} {
		if err := d.ioctl(uiSetAbsBit, uintptr(abs)); err != nil {
			return fmt.Errorf("uinput: UI_SET_ABSBIT(%d): %w", abs, err)
		}
		absSetup := UinputAbsSetup{
			Code: abs,
			AbsInfo: InputAbsInfo{
				Minimum: 0,
				Maximum: 32767,
			},
		}
		if err := d.ioctl(uiAbsSetup, uintptr(unsafe.Pointer(&absSetup))); err != nil {
			return fmt.Errorf("uinput: UI_ABS_SETUP(%d): %w", abs, err)
		}
	}

	var setup UinputSetup
	setup.ID = InputID{
		BusType: BusUSB,
		Vendor:  0x1234,
		Product: 0x5678,
		Version: 1,
	}
	copy(setup.Name[:uinputMaxNameSize-1], name)

	if err := d.ioctl(uiDevSetup, uintptr(unsafe.Pointer(&setup))); err != nil {
		return fmt.Errorf("uinput: UI_DEV_SETUP: %w", err)
	}
	if err := d.ioctl(uiDevCreate, 0); err != nil {
		return fmt.Errorf("uinput: UI_DEV_CREATE: %w", err)
	}
	return nil
}

// Close destroys and closes the virtual device.
func (d *Device) Close() error {
	if d.DryRun || d.file == nil {
		return nil
	}
	_ = d.ioctl(uiDevDestroy, 0)
	err := d.file.Close()
	d.file = nil
	return err
}

func (d *Device) emit(typ, code uint16, value int32) error {
	ev := InputEvent{
		Type:  typ,
		Code:  code,
		Value: value,
	}
	if d.DryRun {
		d.Events = append(d.Events, ev)
		return nil
	}
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&ev)), unsafe.Sizeof(ev))
	_, err := d.file.Write(buf)
	return err
}

func (d *Device) sync() error {
	return d.emit(EvSyn, SynReport, 0)
}

// TypeText types an ASCII string via virtual keyboard events.
func (d *Device) TypeText(text string) error {
	for _, r := range text {
		km, ok := charToKey[r]
		if !ok {
			return fmt.Errorf("uinput: unsupported character %q", r)
		}
		if km.Shift {
			if err := d.emit(EvKey, KeyLeftShift, 1); err != nil {
				return err
			}
		}
		if err := d.emit(EvKey, km.Code, 1); err != nil {
			return err
		}
		if err := d.sync(); err != nil {
			return err
		}
		if err := d.emit(EvKey, km.Code, 0); err != nil {
			return err
		}
		if km.Shift {
			if err := d.emit(EvKey, KeyLeftShift, 0); err != nil {
				return err
			}
		}
		if err := d.sync(); err != nil {
			return err
		}
	}
	return nil
}

// KeyCombo presses and releases a key combination such as "ctrl+c" or "super+enter".
func (d *Device) KeyCombo(combo string) error {
	parts := strings.Split(combo, "+")
	if len(parts) == 0 || strings.TrimSpace(combo) == "" {
		return fmt.Errorf("uinput: empty key combo")
	}
	codes := make([]uint16, 0, len(parts))
	for _, p := range parts {
		c, err := ResolveKey(p)
		if err != nil {
			return err
		}
		codes = append(codes, c)
	}
	for _, c := range codes {
		if err := d.emit(EvKey, c, 1); err != nil {
			return err
		}
	}
	if err := d.sync(); err != nil {
		return err
	}
	for i := len(codes) - 1; i >= 0; i-- {
		if err := d.emit(EvKey, codes[i], 0); err != nil {
			return err
		}
	}
	return d.sync()
}

// MoveRel moves the mouse cursor relatively by (dx, dy).
func (d *Device) MoveRel(dx, dy int32) error {
	if dx != 0 {
		if err := d.emit(EvRel, RelX, dx); err != nil {
			return err
		}
	}
	if dy != 0 {
		if err := d.emit(EvRel, RelY, dy); err != nil {
			return err
		}
	}
	return d.sync()
}

// MoveAbs moves the mouse cursor to pixel coordinates (x, y) scaled to 0..32767
// using screen dimensions (screenW, screenH). If screenW or screenH <= 0, x/y are used directly.
func (d *Device) MoveAbs(x, y, screenW, screenH int32) error {
	ax := scaleAbs(x, screenW)
	ay := scaleAbs(y, screenH)
	if err := d.emit(EvAbs, AbsX, ax); err != nil {
		return err
	}
	if err := d.emit(EvAbs, AbsY, ay); err != nil {
		return err
	}
	return d.sync()
}

// ClickAt moves the cursor to (x, y) on a (screenW x screenH) display and clicks button.
func (d *Device) ClickAt(x, y, screenW, screenH int32, button string) error {
	if err := d.MoveAbs(x, y, screenW, screenH); err != nil {
		return err
	}
	if !d.DryRun {
		time.Sleep(15 * time.Millisecond)
	}
	return d.Click(button)
}

func scaleAbs(v, max int32) int32 {
	if max <= 0 {
		if v < 0 {
			return 0
		}
		if v > 32767 {
			return 32767
		}
		return v
	}
	if v < 0 {
		v = 0
	}
	if v > max {
		v = max
	}
	return int32((int64(v) * 32767) / int64(max))
}

// Click presses and releases a mouse button ("left", "right", or "middle").
func (d *Device) Click(button string) error {
	var btn uint16
	switch strings.ToLower(strings.TrimSpace(button)) {
	case "", "left":
		btn = BtnLeft
	case "right":
		btn = BtnRight
	case "middle":
		btn = BtnMiddle
	default:
		return fmt.Errorf("uinput: unknown button %q", button)
	}
	if err := d.emit(EvKey, btn, 1); err != nil {
		return err
	}
	if err := d.sync(); err != nil {
		return err
	}
	if err := d.emit(EvKey, btn, 0); err != nil {
		return err
	}
	return d.sync()
}

// Scroll emits a relative wheel scroll event (positive = up, negative = down).
func (d *Device) Scroll(delta int32) error {
	if err := d.emit(EvRel, RelWheel, delta); err != nil {
		return err
	}
	return d.sync()
}

// SequenceStep represents a single step in a batched input sequence.
type SequenceStep struct {
	Action  string `json:"action"` // type, key, move, move_abs, click, click_at, scroll, sleep_ms
	Text    string `json:"text,omitempty"`
	Combo   string `json:"combo,omitempty"`
	DX      int32  `json:"dx,omitempty"`
	DY      int32  `json:"dy,omitempty"`
	X       int32  `json:"x,omitempty"`
	Y       int32  `json:"y,omitempty"`
	ScreenW int32  `json:"screen_w,omitempty"`
	ScreenH int32  `json:"screen_h,omitempty"`
	Button  string `json:"button,omitempty"`
	Delta   int32  `json:"delta,omitempty"`
	SleepMs int    `json:"sleep_ms,omitempty"`
}

// ExecuteSequence runs a sequence of input actions on a single virtual device.
func (d *Device) ExecuteSequence(steps []SequenceStep) error {
	for i, s := range steps {
		switch strings.ToLower(strings.TrimSpace(s.Action)) {
		case "type":
			if err := d.TypeText(s.Text); err != nil {
				return fmt.Errorf("step %d (type): %w", i, err)
			}
		case "key":
			if err := d.KeyCombo(s.Combo); err != nil {
				return fmt.Errorf("step %d (key): %w", i, err)
			}
		case "move":
			if err := d.MoveRel(s.DX, s.DY); err != nil {
				return fmt.Errorf("step %d (move): %w", i, err)
			}
		case "move_abs":
			if err := d.MoveAbs(s.X, s.Y, s.ScreenW, s.ScreenH); err != nil {
				return fmt.Errorf("step %d (move_abs): %w", i, err)
			}
		case "click":
			if err := d.Click(s.Button); err != nil {
				return fmt.Errorf("step %d (click): %w", i, err)
			}
		case "click_at":
			if err := d.ClickAt(s.X, s.Y, s.ScreenW, s.ScreenH, s.Button); err != nil {
				return fmt.Errorf("step %d (click_at): %w", i, err)
			}
		case "scroll":
			if err := d.Scroll(s.Delta); err != nil {
				return fmt.Errorf("step %d (scroll): %w", i, err)
			}
		case "sleep_ms":
			if !d.DryRun && s.SleepMs > 0 {
				time.Sleep(time.Duration(s.SleepMs) * time.Millisecond)
			}
		default:
			return fmt.Errorf("step %d: unknown action %q", i, s.Action)
		}
	}
	return nil
}
