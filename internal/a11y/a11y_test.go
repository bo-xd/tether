package a11y

import (
	"strings"
	"testing"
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
