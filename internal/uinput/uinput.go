package uinput

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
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
	file          *os.File
	DryRun        bool
	Fast          bool
	Events        []InputEvent
	Pasted        []rune
	copyClipboard func(string) error
	hasCursor     bool
	cursorX       int32
	cursorY       int32
	Speed         float64
	AbortCheck    func() error
	OnMove        func(x, y int32)
	OnClick       func(x, y int32)
}

func (d *Device) checkAbort() error {
	if d.AbortCheck != nil {
		return d.AbortCheck()
	}
	return nil
}

func (d *Device) scaledSleep(ms int) {
	if d.DryRun || ms <= 0 {
		return
	}
	spd := d.Speed
	if spd <= 0 || math.IsNaN(spd) || math.IsInf(spd, 0) {
		spd = 1.0
	} else if spd < 0.1 {
		spd = 0.1
	} else if spd > 20.0 {
		spd = 20.0
	}
	scaled := int(math.Round(float64(ms) / spd))
	if scaled < 1 {
		scaled = 1
	}
	time.Sleep(time.Duration(scaled) * time.Millisecond)
}

func clampAddInt32(a, b int32) int32 {
	sum := int64(a) + int64(b)
	if sum > math.MaxInt32 {
		return math.MaxInt32
	}
	if sum < math.MinInt32 {
		return math.MinInt32
	}
	return int32(sum)
}

// SetCursorPos seeds the device's known starting cursor position in compositor coordinates.
func (d *Device) SetCursorPos(x, y int32) {
	d.cursorX = x
	d.cursorY = y
	d.hasCursor = true
}

// OpenVirtualDevice opens /dev/uinput and registers a virtual keyboard/mouse device.
// When dryRun is true, no kernel device is opened and events are recorded in Events.
func OpenVirtualDevice(name string, dryRun bool) (*Device, error) {
	if dryRun {
		return &Device{DryRun: true}, nil
	}
	if name == "" {
		name = "tether-virtual-input"
	}

	f, err := os.OpenFile("/dev/uinput", os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return nil, fmt.Errorf("uinput: open /dev/uinput: %w (hint: grant access via udev rule or input/uinput group)", err)
		}
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENODEV) {
			return nil, fmt.Errorf("uinput: open /dev/uinput: %w (hint: load kernel module with 'modprobe uinput')", err)
		}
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
	if d.file == nil {
		return errors.New("uinput: device is closed")
	}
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
	for _, btn := range []uint16{BtnLeft, BtnRight, BtnMiddle, BtnSide, BtnExtra} {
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
	// Let the compositor finish draining the final EV_SYN before destroying the device.
	time.Sleep(40 * time.Millisecond)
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
	if d.file == nil {
		return errors.New("uinput: device is closed")
	}
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&ev)), unsafe.Sizeof(ev))
	_, err := d.file.Write(buf)
	return err
}

func (d *Device) sync() error {
	return d.emit(EvSyn, SynReport, 0)
}

const defaultTypeDelayMs = 48

// TypeText types an ASCII string via virtual keyboard events with human-like pacing.
func (d *Device) TypeText(text string) error {
	if d.Fast {
		return d.TypeTextWithDelay(text, 0)
	}
	return d.TypeTextWithDelay(text, defaultTypeDelayMs)
}

func wlCopy(s string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "wl-copy", "--", s).Run()
}

func (d *Device) pasteRune(r rune) error {
	if d.DryRun {
		d.Pasted = append(d.Pasted, r)
	} else {
		copyFn := d.copyClipboard
		if copyFn == nil {
			copyFn = wlCopy
		}
		if err := copyFn(string(r)); err != nil {
			return fmt.Errorf("uinput: wl-copy for %q: %w", r, err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err := d.emitComboCodes([]uint16{KeyLeftCtrl, KeyV}); err != nil {
		return err
	}
	if !d.DryRun {
		// Allow target Wayland client to read clipboard pipe before next selection change.
		d.scaledSleep(25)
	}
	return nil
}

// TypeTextWithDelay types a string with a base inter-key delay in milliseconds.
// ASCII characters in charToKey are typed via evdev key events; unsupported runes
// fall back to clipboard paste via wl-copy + ctrl+v.
func (d *Device) TypeTextWithDelay(text string, delayMs int) error {
	if !d.DryRun && d.file == nil {
		return fmt.Errorf("uinput: device is closed")
	}
	if delayMs < 0 {
		delayMs = 0
	}
	var prev rune
	runes := []rune(text)
	for i, r := range runes {
		// Normalize CRLF ("\r\n") into a single Enter keystroke.
		if r == '\r' && i+1 < len(runes) && runes[i+1] == '\n' {
			continue
		}
		if err := d.checkAbort(); err != nil {
			return err
		}
		km, ok := charToKey[r]
		if !ok {
			if err := d.pasteRune(r); err != nil {
				return err
			}
			if !d.DryRun && delayMs > 0 && i < len(runes)-1 {
				d.scaledSleep(delayMs)
			}
			prev = r
			continue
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
		if !d.DryRun {
			if d.Fast {
				time.Sleep(time.Millisecond)
			} else {
				// Varied key hold duration (22-62 ms) for natural keystroke entropy.
				hold := 22 + rand.Intn(21) + rand.Intn(21)
				d.scaledSleep(hold)
			}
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
		if !d.DryRun && !d.Fast && delayMs > 0 && i < len(runes)-1 {
			// Skewed multi-tier human cadence (fast burst / normal / micro-hesitation)
			// to produce high keystroke timing entropy.
			roll := rand.Intn(100)
			var pause int
			switch {
			case roll < 50:
				pause = (delayMs*5)/10 + rand.Intn(delayMs/2+1)
			case roll < 85:
				pause = delayMs + rand.Intn(delayMs+1)
			default:
				pause = delayMs*2 + rand.Intn(delayMs+20)
			}
			if r == ' ' || r == '.' || r == ',' || km.Shift || r == prev {
				pause += 25 + rand.Intn(55)
			}
			d.scaledSleep(pause)
		}
		prev = r
	}
	return nil
}

func splitKeyCombo(combo string) ([]string, error) {
	s := strings.TrimSpace(combo)
	if s == "" {
		return nil, errors.New("uinput: empty key combo")
	}
	if s == "+" {
		return []string{"+"}, nil
	}
	var parts []string
	for len(s) > 0 {
		idx := strings.IndexByte(s, '+')
		if idx < 0 {
			parts = append(parts, s)
			break
		}
		if idx == 0 {
			return nil, fmt.Errorf("uinput: invalid key combo %q", combo)
		}
		tok := strings.TrimSpace(s[:idx])
		if tok == "" {
			return nil, fmt.Errorf("uinput: invalid key combo %q", combo)
		}
		parts = append(parts, tok)
		rest := strings.TrimSpace(s[idx+1:])
		if rest == "" {
			return nil, fmt.Errorf("uinput: invalid key combo %q", combo)
		}
		if rest == "+" {
			parts = append(parts, "+")
			break
		}
		s = rest
	}
	return parts, nil
}

// KeyCombo presses and releases a key combination such as "ctrl+c" or "super+enter".
func (d *Device) KeyCombo(combo string) error {
	if err := d.checkAbort(); err != nil {
		return err
	}
	parts, err := splitKeyCombo(combo)
	if err != nil {
		return err
	}
	codes := make([]uint16, 0, len(parts))
	for _, p := range parts {
		c, err := ResolveKey(p)
		if err != nil {
			return err
		}
		dup := false
		for _, existing := range codes {
			if existing == c {
				dup = true
				break
			}
		}
		if !dup {
			codes = append(codes, c)
		}
	}
	return d.emitComboCodes(codes)
}

func (d *Device) emitComboCodes(codes []uint16) error {
	for _, c := range codes {
		if err := d.emit(EvKey, c, 1); err != nil {
			return err
		}
	}
	if err := d.sync(); err != nil {
		return err
	}
	if !d.DryRun {
		d.scaledSleep(12)
	}
	for i := len(codes) - 1; i >= 0; i-- {
		if err := d.emit(EvKey, codes[i], 0); err != nil {
			return err
		}
	}
	return d.sync()
}

// MoveRel moves the mouse cursor relatively by (dx, dy).
// Moves with max(|dx|, |dy|) > 20 are smoothly interpolated using cubicEase
// while ensuring integer step deltas sum to the exact (dx, dy).
func (d *Device) MoveRel(dx, dy int32) error {
	if err := d.checkAbort(); err != nil {
		return err
	}
	absDX := int64(dx)
	if absDX < 0 {
		absDX = -absDX
	}
	absDY := int64(dy)
	if absDY < 0 {
		absDY = -absDY
	}
	maxAbs := absDX
	if absDY > maxAbs {
		maxAbs = absDY
	}

	if maxAbs <= 20 {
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
		if err := d.sync(); err != nil {
			return err
		}
		if d.hasCursor {
			d.cursorX = clampAddInt32(d.cursorX, dx)
			d.cursorY = clampAddInt32(d.cursorY, dy)
			if !d.DryRun && d.OnMove != nil {
				d.OnMove(d.cursorX, d.cursorY)
			}
		}
		return nil
	}

	dist := math.Hypot(float64(dx), float64(dy))
	steps := int(math.Round(dist / 12.0))
	if steps < 18 {
		steps = 18
	}
	if steps > 65 {
		steps = 65
	}

	var prevX, prevY int32
	for i := 1; i <= steps; i++ {
		t := cubicEase(float64(i) / float64(steps))
		var curX, curY int32
		if i == steps {
			curX, curY = dx, dy
		} else {
			curX = int32(math.Round(float64(dx) * t))
			curY = int32(math.Round(float64(dy) * t))
		}
		stepDX := curX - prevX
		stepDY := curY - prevY
		prevX, prevY = curX, curY

		if stepDX == 0 && stepDY == 0 {
			continue
		}
		if stepDX != 0 {
			if err := d.emit(EvRel, RelX, stepDX); err != nil {
				return err
			}
		}
		if stepDY != 0 {
			if err := d.emit(EvRel, RelY, stepDY); err != nil {
				return err
			}
		}
		if err := d.sync(); err != nil {
			return err
		}
		if d.hasCursor {
			d.cursorX = clampAddInt32(d.cursorX, stepDX)
			d.cursorY = clampAddInt32(d.cursorY, stepDY)
			if !d.DryRun && d.OnMove != nil {
				d.OnMove(d.cursorX, d.cursorY)
			}
		}
		if !d.DryRun && i < steps {
			if err := d.checkAbort(); err != nil {
				return err
			}
			d.scaledSleep(8 + rand.Intn(6)) // 8-13 ms
		}
	}
	return nil
}

// cubicEase evaluates F(delta) = a*delta^3 + b*delta^2 + c*delta on [0, 1],
// matching a concave-down ballistic deceleration curve: F(0)=0, F(1)=1, F'(1)=0.
func cubicEase(delta float64) float64 {
	if delta <= 0 {
		return 0
	}
	if delta >= 1 {
		return 1
	}
	const (
		a = 0.2
		b = -1.4
		c = 2.2
	)
	return ((a*delta+b)*delta + c) * delta
}

// MoveAbs moves the mouse cursor smoothly to pixel coordinates (x, y) scaled to 0..32767
// using the cubic polynomial trajectory F(delta) = a*delta^3 + b*delta^2 + c*delta.
// When Fast is true, it jumps directly in a single EV_ABS + EV_SYN frame.
// If screenW or screenH <= 0, x/y are used directly.
func (d *Device) MoveAbs(x, y, screenW, screenH int32) error {
	if err := d.checkAbort(); err != nil {
		return err
	}
	if d.Fast {
		ax := scaleAbs(x, screenW)
		ay := scaleAbs(y, screenH)
		if err := d.emit(EvAbs, AbsX, ax); err != nil {
			return err
		}
		if err := d.emit(EvAbs, AbsY, ay); err != nil {
			return err
		}
		if err := d.sync(); err != nil {
			return err
		}
		d.cursorX = x
		d.cursorY = y
		d.hasCursor = true
		if !d.DryRun && d.OnMove != nil {
			d.OnMove(x, y)
		}
		return nil
	}
	startX, startY := float64(d.cursorX), float64(d.cursorY)
	if !d.hasCursor {
		startX, startY = 0, 0
	}
	endX, endY := float64(x), float64(y)
	dx := endX - startX
	dy := endY - startY
	dist := math.Hypot(dx, dy)

	steps := int(math.Round(dist / 12.0))
	if steps < 18 {
		steps = 18
	}
	if steps > 65 {
		steps = 65
	}

	// Natural perpendicular arc (minimum 6px on moves > 15px so short vertical/horizontal moves aren't linear).
	var arcAmp float64
	if dist > 15 {
		arcAmp = math.Min(math.Max(dist*0.07, 6.0), 26.0)
	}
	var perpX, perpY float64
	if dist > 1 {
		perpX = -dy / dist
		perpY = dx / dist
		if !d.DryRun && rand.Intn(2) == 0 {
			arcAmp = -arcAmp
		}
	}

	for i := 1; i <= steps; i++ {
		delta := float64(i) / float64(steps)
		t := cubicEase(delta)
		var curX, curY float64
		if i == steps {
			curX, curY = endX, endY
		} else {
			arc := arcAmp * 4.0 * delta * (1.0 - delta)
			curX = startX + dx*t + perpX*arc
			curY = startY + dy*t + perpY*arc
			if !d.DryRun && i > 1 && i < steps-1 {
				curX += float64(rand.Intn(3) - 1)
				curY += float64(rand.Intn(3) - 1)
			}
		}
		ax := scaleAbs(int32(math.Round(curX)), screenW)
		ay := scaleAbs(int32(math.Round(curY)), screenH)
		if err := d.emit(EvAbs, AbsX, ax); err != nil {
			return err
		}
		if err := d.emit(EvAbs, AbsY, ay); err != nil {
			return err
		}
		if err := d.sync(); err != nil {
			return err
		}
		if !d.DryRun && d.OnMove != nil {
			d.OnMove(int32(math.Round(curX)), int32(math.Round(curY)))
		}
		if !d.DryRun && i < steps {
			if err := d.checkAbort(); err != nil {
				return err
			}
			d.scaledSleep(8 + rand.Intn(6))
		}
	}

	d.cursorX = x
	d.cursorY = y
	d.hasCursor = true
	return nil
}

// ClickAt moves the cursor to (x, y) on a (screenW x screenH) display and clicks button.
func (d *Device) ClickAt(x, y, screenW, screenH int32, button string) error {
	if err := d.MoveAbs(x, y, screenW, screenH); err != nil {
		return err
	}
	if !d.DryRun && !d.Fast {
		d.scaledSleep(35 + rand.Intn(31)) // 35-65 ms aim settle before click
	}
	if err := d.Click(button); err != nil {
		return err
	}
	if !d.DryRun && !d.Fast {
		// Give the compositor/app time to process focus before subsequent typing.
		d.scaledSleep(45)
	}
	return nil
}

func resolveButton(button string) (uint16, error) {
	switch strings.ToLower(strings.TrimSpace(button)) {
	case "", "left":
		return BtnLeft, nil
	case "right":
		return BtnRight, nil
	case "middle":
		return BtnMiddle, nil
	case "back", "side":
		return BtnSide, nil
	case "forward", "extra":
		return BtnExtra, nil
	default:
		return 0, fmt.Errorf("uinput: unknown button %q", button)
	}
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

// Click presses and releases a mouse button ("left", "right", "middle", "back", or "forward").
func (d *Device) Click(button string) error {
	if err := d.checkAbort(); err != nil {
		return err
	}
	btn, err := resolveButton(button)
	if err != nil {
		return err
	}
	return d.clickCode(btn)
}

func (d *Device) clickCode(btn uint16) error {
	if !d.DryRun && d.OnClick != nil && d.hasCursor {
		d.OnClick(d.cursorX, d.cursorY)
	}
	if err := d.emit(EvKey, btn, 1); err != nil {
		return err
	}
	if err := d.sync(); err != nil {
		return err
	}
	if !d.DryRun {
		if d.Fast {
			time.Sleep(time.Millisecond)
		} else {
			d.scaledSleep(20)
		}
	}
	if err := d.emit(EvKey, btn, 0); err != nil {
		return err
	}
	return d.sync()
}

// DoubleClick performs two rapid clicks of the given mouse button.
func (d *Device) DoubleClick(button string) error {
	if err := d.checkAbort(); err != nil {
		return err
	}
	btn, err := resolveButton(button)
	if err != nil {
		return err
	}
	if err := d.clickCode(btn); err != nil {
		return err
	}
	if !d.DryRun {
		if d.Fast {
			time.Sleep(10 * time.Millisecond)
		} else {
			d.scaledSleep(40)
		}
	}
	if err := d.checkAbort(); err != nil {
		return err
	}
	return d.clickCode(btn)
}

// Drag moves to (x1, y1), presses button, moves to (x2, y2), and releases button.
func (d *Device) Drag(x1, y1, x2, y2, screenW, screenH int32, button string) error {
	if err := d.checkAbort(); err != nil {
		return err
	}
	btn, err := resolveButton(button)
	if err != nil {
		return err
	}
	if err := d.MoveAbs(x1, y1, screenW, screenH); err != nil {
		return err
	}
	if !d.DryRun && !d.Fast {
		d.scaledSleep(20)
	}
	if err := d.emit(EvKey, btn, 1); err != nil {
		return err
	}
	if err := d.sync(); err != nil {
		return err
	}
	if !d.DryRun {
		if d.Fast {
			time.Sleep(2 * time.Millisecond)
		} else {
			d.scaledSleep(20)
		}
	}
	if err := d.MoveAbs(x2, y2, screenW, screenH); err != nil {
		return err
	}
	if !d.DryRun {
		if d.Fast {
			time.Sleep(2 * time.Millisecond)
		} else {
			d.scaledSleep(20)
		}
	}
	if err := d.emit(EvKey, btn, 0); err != nil {
		return err
	}
	return d.sync()
}

// Scroll emits a relative wheel scroll event (positive = up, negative = down).
func (d *Device) Scroll(delta int32) error {
	if err := d.checkAbort(); err != nil {
		return err
	}
	if err := d.emit(EvRel, RelWheel, delta); err != nil {
		return err
	}
	return d.sync()
}

// SequenceStep represents a single step in a batched input sequence.
type SequenceStep struct {
	Action       string  `json:"action"` // type, key, move, move_abs, click, click_at, scroll, sleep_ms
	Text         string  `json:"text,omitempty"`
	Combo        string  `json:"combo,omitempty"`
	DX           int32   `json:"dx,omitempty"`
	DY           int32   `json:"dy,omitempty"`
	X            int32   `json:"x,omitempty"`
	Y            int32   `json:"y,omitempty"`
	ScreenW      int32   `json:"screen_w,omitempty"`
	ScreenH      int32   `json:"screen_h,omitempty"`
	ActiveWindow bool    `json:"active_window,omitempty"`
	Button       string  `json:"button,omitempty"`
	Delta        int32   `json:"delta,omitempty"`
	SleepMs      int     `json:"sleep_ms,omitempty"`
	Speed        float64 `json:"speed,omitempty"`
}

// ExecuteSequence runs a sequence of input actions on a single virtual device.
func (d *Device) ExecuteSequence(steps []SequenceStep) error {
	return d.ExecuteSequenceWithGuard(steps, nil)
}

// ExecuteSequenceWithGuard runs a sequence of input actions, invoking checkStep
// before each non-sleep step and aborting immediately if it returns an error.
func (d *Device) ExecuteSequenceWithGuard(steps []SequenceStep, checkStep func(i int, s SequenceStep) error) error {
	for i, s := range steps {
		act := strings.ToLower(strings.TrimSpace(s.Action))
		if checkStep != nil && act != "sleep_ms" {
			if err := checkStep(i, s); err != nil {
				return fmt.Errorf("step %d (%s): %w", i, s.Action, err)
			}
		}
		prevSpeed := d.Speed
		if s.Speed > 0 {
			d.Speed = s.Speed
		}
		var stepErr error
		switch act {
		case "type":
			stepErr = d.TypeText(s.Text)
		case "key":
			stepErr = d.KeyCombo(s.Combo)
		case "move":
			stepErr = d.MoveRel(s.DX, s.DY)
		case "move_abs":
			stepErr = d.MoveAbs(s.X, s.Y, s.ScreenW, s.ScreenH)
		case "click":
			stepErr = d.Click(s.Button)
		case "click_at":
			stepErr = d.ClickAt(s.X, s.Y, s.ScreenW, s.ScreenH, s.Button)
		case "scroll":
			stepErr = d.Scroll(s.Delta)
		case "sleep_ms":
			if !d.DryRun && s.SleepMs > 0 {
				rem := s.SleepMs
				for rem > 0 {
					if err := d.checkAbort(); err != nil {
						stepErr = err
						break
					}
					chunk := 50
					if rem < chunk {
						chunk = rem
					}
					time.Sleep(time.Duration(chunk) * time.Millisecond)
					rem -= chunk
				}
			}
		default:
			stepErr = fmt.Errorf("unknown action %q", s.Action)
		}
		d.Speed = prevSpeed
		if stepErr != nil {
			return fmt.Errorf("step %d (%s): %w", i, s.Action, stepErr)
		}
	}
	return nil
}
