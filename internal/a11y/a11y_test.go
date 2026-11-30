package a11y

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestIsInterestingNode(t *testing.T) {
	if isInterestingNode("push button", "", 0, 20) {
		t.Fatal("expected zero-width element to be ignored")
	}
	if !isInterestingNode("push button", "", 100, 32) {
		t.Fatal("expected interactive push button with positive bounds to be included")
	}
	if !isInterestingNode("entry", "Email", 200, 36) {
		t.Fatal("expected entry with positive bounds to be included")
	}
	if isInterestingNode("panel", "container", 500, 500) {
		t.Fatal("expected generic panel container to be filtered")
	}
	if !isInterestingNode("heading", "Welcome", 400, 40) {
		t.Fatal("expected named heading to be included")
	}
}

func TestMatchesFilters(t *testing.T) {
	if !matchesFilters("push button", "Analyze me", Options{}) {
		t.Fatal("empty filters should match")
	}
	if !matchesFilters("push button", "Analyze me", Options{Role: "button", Text: "analyze"}) {
		t.Fatal("case-insensitive role/text substring should match")
	}
	if matchesFilters("entry", "Email", Options{Role: "button"}) {
		t.Fatal("mismatched role should not match")
	}
	if matchesFilters("push button", "Submit", Options{Text: "cancel"}) {
		t.Fatal("mismatched text should not match")
	}
}

func TestTruncateRunesUTF8Safe(t *testing.T) {
	s := strings.Repeat("a", 79) + "—end"
	got := truncateRunes(s, 80)
	if !utf8.ValidString(got) {
		t.Fatalf("truncateRunes produced invalid UTF-8: %q", got)
	}
	if len([]rune(got)) != 80 {
		t.Fatalf("expected 80 runes, got %d", len([]rune(got)))
	}
}

type mockCloser struct {
	closed atomic.Bool
	ch     chan struct{}
}

func (m *mockCloser) Close() error {
	if m.closed.CompareAndSwap(false, true) && m.ch != nil {
		close(m.ch)
	}
	return nil
}

func TestQueryTreeCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := QueryTree(ctx, Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestCloseOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	mc := &mockCloser{ch: make(chan struct{})}
	stop := closeOnCancel(ctx, mc)
	cancel()

	select {
	case <-mc.ch:
	case <-time.After(time.Second):
		t.Fatal("expected closer to be closed on ctx cancellation")
	}
	stop()

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	mc2 := &mockCloser{}
	stop2 := closeOnCancel(ctx2, mc2)
	stop2()
	stop2() // idempotent
	cancel2()
	time.Sleep(10 * time.Millisecond)
	if mc2.closed.Load() {
		t.Fatal("expected closer not to be closed after stop()")
	}

	// Nil context and nil closer should not panic.
	closeOnCancel(nil, nil)()
	closeOnCancel(context.Background(), nil)()
}
