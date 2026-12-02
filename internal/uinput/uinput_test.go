package uinput

import (
	"fmt"
	"strings"
	"testing"
	"unsafe"
)

func TestKernelABIStructSizes(t *testing.T) {
	if got := unsafe.Sizeof(InputEvent{}); got != 24 {
		t.Fatalf("expected InputEvent size 24, got %d", got)
	}
	if got := unsafe.Sizeof(UinputSetup{}); got != 92 {
		t.Fatalf("expected UinputSetup size 92, got %d", got)
	}
	if got := unsafe.Sizeof(UinputAbsSetup{}); got != 28 {
		t.Fatalf("expected UinputAbsSetup size 28, got %d", got)
	}
}

func TestDryRunOperations(t *testing.T) {
	dev, err := OpenVirtualDevice("test", true)
	if err != nil {
		t.Fatalf("OpenVirtualDevice dry-run: %v", err)
	}
	defer dev.Close()

	if err := dev.TypeText("Hi!"); err != nil {
		t.Fatalf("TypeText: %v", err)
	}
	if len(dev.Events) == 0 {
		t.Fatal("expected recorded events for TypeText")
	}

	dev.Events = nil
	if err := dev.KeyCombo("ctrl+c"); err != nil {
		t.Fatalf("KeyCombo: %v", err)
	}
	// press ctrl, press c, syn, release c, release ctrl, syn = 6 events
	if len(dev.Events) != 6 {
		t.Fatalf("expected 6 events for ctrl+c, got %d", len(dev.Events))
	}

	dev.Events = nil
	if err := dev.MoveRel(10, -20); err != nil {
		t.Fatalf("MoveRel: %v", err)
	}
	if len(dev.Events) != 3 {
		t.Fatalf("expected 3 events for MoveRel, got %d", len(dev.Events))
	}

	dev.Events = nil
	if err := dev.Click("left"); err != nil {
		t.Fatalf("Click: %v", err)
	}
	if len(dev.Events) != 4 {
		t.Fatalf("expected 4 events for Click, got %d", len(dev.Events))
	}

	dev.Events = nil
	if err := dev.Scroll(2); err != nil {
		t.Fatalf("Scroll: %v", err)
	}
	if len(dev.Events) != 2 {
		t.Fatalf("expected 2 events for Scroll, got %d", len(dev.Events))
	}
}

func TestSequenceDryRun(t *testing.T) {
	dev, err := OpenVirtualDevice("test-seq", true)
	if err != nil {
		t.Fatalf("OpenVirtualDevice: %v", err)
	}
	defer dev.Close()

	steps := []SequenceStep{
		{Action: "move", DX: 10, DY: -5},
		{Action: "click", Button: "left"},
		{Action: "sleep_ms", SleepMs: 50},
		{Action: "type", Text: "a"},
		{Action: "key", Combo: "enter"},
		{Action: "scroll", Delta: -1},
	}
	if err := dev.ExecuteSequence(steps); err != nil {
		t.Fatalf("ExecuteSequence: %v", err)
	}
	// move(3) + click(4) + sleep(0) + type 'a'(4) + key 'enter'(4) + scroll(2) = 17
	if len(dev.Events) != 17 {
		t.Fatalf("expected 17 events, got %d", len(dev.Events))
	}
}

func TestCubicEase(t *testing.T) {
	if got := cubicEase(0); got != 0 {
		t.Fatalf("cubicEase(0) = %v, want 0", got)
	}
	if got := cubicEase(1); got != 1 {
		t.Fatalf("cubicEase(1) = %v, want 1", got)
	}
	prev := 0.0
	for i := 1; i <= 10; i++ {
		d := float64(i) / 10.0
		v := cubicEase(d)
		if v < prev || v > 1.0001 {
			t.Fatalf("cubicEase(%v) = %v not monotonic in [0,1] (prev=%v)", d, v, prev)
		}
		prev = v
	}
}

func TestMoveAbsAndClickAtDryRun(t *testing.T) {
	dev, err := OpenVirtualDevice("test-abs", true)
	if err != nil {
		t.Fatalf("OpenVirtualDevice: %v", err)
	}
	defer dev.Close()

	if err := dev.MoveAbs(1440, 900, 2880, 1800); err != nil {
		t.Fatalf("MoveAbs: %v", err)
	}
	// Smooth cubic trajectory emits >= 12 steps * 3 events = 36 events.
	if len(dev.Events) < 36 || len(dev.Events)%3 != 0 {
		t.Fatalf("expected >= 36 (multiple of 3) events, got %d", len(dev.Events))
	}
	lastX := dev.Events[len(dev.Events)-3]
	lastY := dev.Events[len(dev.Events)-2]
	// 1440/2880 * 32767 = 16383
	if lastX.Code != AbsX || lastX.Value != 16383 {
		t.Fatalf("unexpected final AbsX event: %+v", lastX)
	}
	if lastY.Code != AbsY || lastY.Value != 16383 {
		t.Fatalf("unexpected final AbsY event: %+v", lastY)
	}

	dev.Events = nil
	if err := dev.ExecuteSequence([]SequenceStep{
		{Action: "move_abs", X: 100, Y: 200, ScreenW: 1000, ScreenH: 1000},
		{Action: "click_at", X: 500, Y: 500, ScreenW: 1000, ScreenH: 1000, Button: "right"},
	}); err != nil {
		t.Fatalf("ExecuteSequence abs: %v", err)
	}
	// Each move_abs emits >= 36 events, plus 4 click events.
	if len(dev.Events) < 76 {
		t.Fatalf("expected >= 76 events, got %d", len(dev.Events))
	}
}

func TestExecuteSequenceWithGuardAbortsMidBatch(t *testing.T) {
	dev, err := OpenVirtualDevice("test-guard", true)
	if err != nil {
		t.Fatalf("OpenVirtualDevice: %v", err)
	}
	defer dev.Close()

	steps := []SequenceStep{
		{Action: "type", Text: "a"},
		{Action: "sleep_ms", SleepMs: 10},
		{Action: "type", Text: "b"},
		{Action: "type", Text: "c"},
	}
	err = dev.ExecuteSequenceWithGuard(steps, func(i int, s SequenceStep) error {
		if i == 2 {
			return fmt.Errorf("focus lost")
		}
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "step 2") {
		t.Fatalf("expected step 2 abort error, got %v", err)
	}
	// Only step 0 ('a' = 4 events) should have been recorded.
	if len(dev.Events) != 4 {
		t.Fatalf("expected 4 events before abort, got %d", len(dev.Events))
	}
}

func TestMoveRelSmoothExactSum(t *testing.T) {
	dev, err := OpenVirtualDevice("test-moverel", true)
	if err != nil {
		t.Fatalf("OpenVirtualDevice: %v", err)
	}
	defer dev.Close()

	// Small move (<= 20) stays single-step.
	if err := dev.MoveRel(20, -20); err != nil {
		t.Fatalf("MoveRel small: %v", err)
	}
	if len(dev.Events) != 3 {
		t.Fatalf("expected 3 events for small MoveRel(20, -20), got %d", len(dev.Events))
	}

	cases := []struct {
		dx, dy int32
	}{
		{21, 0},
		{0, -45},
		{300, -150},
		{-1234, 567},
	}
	for _, tc := range cases {
		dev.Events = nil
		if err := dev.MoveRel(tc.dx, tc.dy); err != nil {
			t.Fatalf("MoveRel(%d, %d): %v", tc.dx, tc.dy, err)
		}
		var sumX, sumY int32
		var synCount int
		for _, ev := range dev.Events {
			switch {
			case ev.Type == EvRel && ev.Code == RelX:
				sumX += ev.Value
			case ev.Type == EvRel && ev.Code == RelY:
				sumY += ev.Value
			case ev.Type == EvSyn && ev.Code == SynReport:
				synCount++
			}
		}
		if synCount < 2 {
			t.Fatalf("MoveRel(%d, %d): expected multi-step (>= 2 syn events), got %d", tc.dx, tc.dy, synCount)
		}
		if sumX != tc.dx || sumY != tc.dy {
			t.Fatalf("MoveRel(%d, %d): step sum = (%d, %d), want (%d, %d)", tc.dx, tc.dy, sumX, sumY, tc.dx, tc.dy)
		}
	}
}

func TestTypeTextNonASCIIFallback(t *testing.T) {
	dev, err := OpenVirtualDevice("test-unicode", true)
	if err != nil {
		t.Fatalf("OpenVirtualDevice: %v", err)
	}
	defer dev.Close()

	if err := dev.TypeTextWithDelay("café ☕", 0); err != nil {
		t.Fatalf("TypeTextWithDelay: %v", err)
	}

	if len(dev.Pasted) != 2 || dev.Pasted[0] != 'é' || dev.Pasted[1] != '☕' {
		t.Fatalf("expected Pasted = ['é', '☕'], got %q", dev.Pasted)
	}

	// Verify ASCII 'c', 'a', 'f', ' ' each produced press+release and each non-ASCII rune triggered ctrl+v.
	var ctrlPresses, vPresses int
	for _, ev := range dev.Events {
		if ev.Type == EvKey && ev.Value == 1 {
			if ev.Code == KeyLeftCtrl {
				ctrlPresses++
			}
			if ev.Code == KeyV {
				vPresses++
			}
		}
	}
	if ctrlPresses != 2 || vPresses != 2 {
		t.Fatalf("expected 2 ctrl+v combos for 2 non-ASCII runes, got ctrl=%d v=%d", ctrlPresses, vPresses)
	}
}

func TestClosedDeviceReturnsErrorInsteadOfPanic(t *testing.T) {
	dev := &Device{} // non-DryRun with nil file
	if err := dev.Close(); err != nil {
		t.Fatalf("Close on nil-file device: %v", err)
	}
	if err := dev.MoveRel(5, 5); err == nil {
		t.Fatal("expected error from MoveRel on closed device")
	}
	if err := dev.Click("left"); err == nil {
		t.Fatal("expected error from Click on closed device")
	}
	if err := dev.TypeText("a"); err == nil {
		t.Fatal("expected error from TypeText on closed device")
	}
}

func TestTypeTextAbortCheck(t *testing.T) {
	dev, err := OpenVirtualDevice("test-abort", true)
	if err != nil {
		t.Fatalf("OpenVirtualDevice: %v", err)
	}
	defer dev.Close()

	calls := 0
	dev.AbortCheck = func() error {
		calls++
		if calls > 2 {
			return fmt.Errorf("paused")
		}
		return nil
	}

	err = dev.TypeTextWithDelay("abcdef", 0)
	if err == nil || err.Error() != "paused" {
		t.Fatalf("expected paused error, got %v", err)
	}
	if calls != 3 {
		t.Fatalf("expected abort on 3rd character, got calls=%d", calls)
	}
}

func TestExtendedKeysCombosCRLFAndCursorTracking(t *testing.T) {
	// Every namedKey must fit within 1..248 enabled by configure().
	for name, code := range namedKeys {
		if code < 1 || code > 248 {
			t.Fatalf("namedKey %q has code %d outside configured 1..248 range", name, code)
		}
	}

	for _, pair := range []struct {
		key  string
		want uint16
	}{
		{"Home", KeyHome},
		{"End", KeyEnd},
		{"PageUp", KeyPageUp},
		{"pgdn", KeyPageDown},
		{"Insert", KeyInsert},
		{"ArrowDown", KeyDown},
		{"Control", KeyLeftCtrl},
		{"rctrl", KeyRightCtrl},
		{"altgr", KeyRightAlt},
		{"F13", KeyF13},
		{"PrintScreen", KeyPrint},
	} {
		got, err := ResolveKey(pair.key)
		if err != nil || got != pair.want {
			t.Fatalf("ResolveKey(%q) = %d, %v; want %d", pair.key, got, err, pair.want)
		}
	}

	dev, err := OpenVirtualDevice("test-edge", true)
	if err != nil {
		t.Fatalf("OpenVirtualDevice: %v", err)
	}
	defer dev.Close()

	// "ctrl++" zoom shortcut and standalone "+"
	if err := dev.KeyCombo("ctrl++"); err != nil {
		t.Fatalf("KeyCombo(ctrl++): %v", err)
	}
	if len(dev.Events) != 6 || dev.Events[1].Code != KeyEqual {
		t.Fatalf("unexpected events for ctrl++: %+v", dev.Events)
	}

	// Duplicate modifier deduplication ("ctrl+lctrl+c" -> 2 unique keys = 6 events)
	dev.Events = nil
	if err := dev.KeyCombo("ctrl+lctrl+c"); err != nil {
		t.Fatalf("KeyCombo(ctrl+lctrl+c): %v", err)
	}
	if len(dev.Events) != 6 {
		t.Fatalf("expected 6 events for deduplicated ctrl+lctrl+c, got %d", len(dev.Events))
	}

	// Malformed combos rejected
	for _, bad := range []string{"", "   ", "ctrl+", "+c", "ctrl+++c"} {
		if err := dev.KeyCombo(bad); err == nil {
			t.Fatalf("expected error for malformed combo %q", bad)
		}
	}

	// CRLF "\r\n" types a single Enter without falling back to wl-copy paste
	dev.Events = nil
	dev.Pasted = nil
	if err := dev.TypeTextWithDelay("a\r\nb", 0); err != nil {
		t.Fatalf("TypeTextWithDelay CRLF: %v", err)
	}
	if len(dev.Pasted) != 0 {
		t.Fatalf("expected 0 pasted runes for CRLF, got %q", dev.Pasted)
	}
	if len(dev.Events) != 12 { // 'a'(4) + Enter(4) + 'b'(4)
		t.Fatalf("expected 12 events for 'a\\r\\nb', got %d", len(dev.Events))
	}

	// MoveRel updates tracked cursor position when seeded via SetCursorPos
	dev.SetCursorPos(100, 100)
	if err := dev.MoveRel(250, -30); err != nil {
		t.Fatalf("MoveRel: %v", err)
	}
	if dev.cursorX != 350 || dev.cursorY != 70 {
		t.Fatalf("expected cursor=(350,70) after MoveRel, got (%d,%d)", dev.cursorX, dev.cursorY)
	}

	// Back/forward mouse buttons supported
	dev.Events = nil
	if err := dev.Click("back"); err != nil {
		t.Fatalf("Click(back): %v", err)
	}
	if len(dev.Events) != 4 || dev.Events[0].Code != BtnSide {
		t.Fatalf("unexpected events for Click(back): %+v", dev.Events)
	}

	// AbortCheck stops KeyCombo, Click, Scroll, MoveRel, MoveAbs immediately with 0 emitted events
	dev.Events = nil
	dev.AbortCheck = func() error { return fmt.Errorf("aborted") }
	for name, fn := range map[string]func() error{
		"KeyCombo": func() error { return dev.KeyCombo("ctrl+c") },
		"Click":    func() error { return dev.Click("left") },
		"Scroll":   func() error { return dev.Scroll(1) },
		"MoveRel":  func() error { return dev.MoveRel(5, 5) },
		"MoveAbs":  func() error { return dev.MoveAbs(100, 100, 1920, 1080) },
	} {
		if err := fn(); err == nil {
			t.Fatalf("%s: expected AbortCheck error", name)
		}
	}
	if len(dev.Events) != 0 {
		t.Fatalf("expected 0 emitted events when AbortCheck fails, got %d", len(dev.Events))
	}
}

func TestFastModeMoveAbsAndType(t *testing.T) {
	dev, err := OpenVirtualDevice("test-fast", true)
	if err != nil {
		t.Fatalf("OpenVirtualDevice: %v", err)
	}
	defer dev.Close()
	dev.Fast = true

	if err := dev.MoveAbs(500, 250, 1000, 1000); err != nil {
		t.Fatalf("Fast MoveAbs: %v", err)
	}
	if len(dev.Events) != 3 {
		t.Fatalf("expected exactly 3 events (1 EV_ABS+EV_SYN frame) in Fast MoveAbs, got %d", len(dev.Events))
	}
	if dev.Events[0].Type != EvAbs || dev.Events[0].Code != AbsX || dev.Events[1].Code != AbsY || dev.Events[2].Type != EvSyn {
		t.Fatalf("unexpected Fast MoveAbs events: %+v", dev.Events)
	}
	if dev.cursorX != 500 || dev.cursorY != 250 {
		t.Fatalf("expected cursor=(500,250), got (%d,%d)", dev.cursorX, dev.cursorY)
	}

	dev.Events = nil
	if err := dev.TypeText("ab"); err != nil {
		t.Fatalf("Fast TypeText: %v", err)
	}
	if len(dev.Events) != 8 {
		t.Fatalf("expected 8 events for Fast TypeText(\"ab\"), got %d", len(dev.Events))
	}
}

func TestDoubleClickAndDragDryRun(t *testing.T) {
	dev, err := OpenVirtualDevice("test-drag", true)
	if err != nil {
		t.Fatalf("OpenVirtualDevice: %v", err)
	}
	defer dev.Close()
	dev.Fast = true

	if err := dev.DoubleClick("left"); err != nil {
		t.Fatalf("DoubleClick: %v", err)
	}
	// 2 clicks * (press + syn + release + syn) = 8 events
	if len(dev.Events) != 8 {
		t.Fatalf("expected 8 events for DoubleClick, got %d", len(dev.Events))
	}
	for _, idx := range []int{0, 2, 4, 6} {
		if dev.Events[idx].Type != EvKey || dev.Events[idx].Code != BtnLeft {
			t.Fatalf("expected BtnLeft at event %d, got %+v", idx, dev.Events[idx])
		}
	}

	dev.Events = nil
	if err := dev.DoubleClick("bogus"); err == nil || len(dev.Events) != 0 {
		t.Fatalf("expected error and 0 events for unknown button, got err=%v events=%d", err, len(dev.Events))
	}

	if err := dev.Drag(100, 100, 400, 300, 1000, 1000, "left"); err != nil {
		t.Fatalf("Drag: %v", err)
	}
	// Fast MoveAbs(100,100)=3 + press+syn=2 + Fast MoveAbs(400,300)=3 + release+syn=2 => 10 events
	if len(dev.Events) != 10 {
		t.Fatalf("expected 10 events for Fast Drag, got %d", len(dev.Events))
	}
	if dev.Events[3].Type != EvKey || dev.Events[3].Code != BtnLeft || dev.Events[3].Value != 1 {
		t.Fatalf("expected BtnLeft press at index 3, got %+v", dev.Events[3])
	}
	if dev.Events[8].Type != EvKey || dev.Events[8].Code != BtnLeft || dev.Events[8].Value != 0 {
		t.Fatalf("expected BtnLeft release at index 8, got %+v", dev.Events[8])
	}
	if dev.cursorX != 400 || dev.cursorY != 300 {
		t.Fatalf("expected cursor=(400,300) after Drag, got (%d,%d)", dev.cursorX, dev.cursorY)
	}

	dev.Events = nil
	if err := dev.Drag(0, 0, 10, 10, 1000, 1000, "bogus"); err == nil || len(dev.Events) != 0 {
		t.Fatalf("expected error and 0 events for unknown Drag button, got err=%v events=%d", err, len(dev.Events))
	}

	dev.AbortCheck = func() error { return fmt.Errorf("aborted") }
	if err := dev.DoubleClick("left"); err == nil {
		t.Fatal("expected AbortCheck error from DoubleClick")
	}
	if err := dev.Drag(0, 0, 10, 10, 1000, 1000, "left"); err == nil {
		t.Fatal("expected AbortCheck error from Drag")
	}
}
