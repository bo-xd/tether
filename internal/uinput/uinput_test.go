package uinput

import (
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
