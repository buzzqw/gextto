package ical

import (
	"strings"
	"testing"
)

func TestEscape(t *testing.T) {
	cases := map[string]string{
		"plain":               "plain",
		`back\slash`:          `back\\slash`,
		"semi;colon":          `semi\;colon`,
		"comma,here":          `comma\,here`,
		"line\nbreak":         `line\nbreak`,
		"line\r\nbreak":       `line\nbreak`,
		"old\rmac":            `old\nmac`,
		`escaped already\nok`: `escaped already\\nok`,
	}
	for in, want := range cases {
		if got := Escape(in); got != want {
			t.Errorf("Escape(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFold(t *testing.T) {
	if got := Fold("short"); got != "short" {
		t.Fatalf("short line = %q", got)
	}
	exact := strings.Repeat("a", 75)
	if got := Fold(exact); got != exact {
		t.Fatalf("75 octets must not fold: %q", got)
	}
	long := strings.Repeat("a", 76)
	got := Fold(long)
	want := strings.Repeat("a", 75) + "\r\n a"
	if got != want {
		t.Fatalf("76 octets = %q, want %q", got, want)
	}
	// No folded physical line exceeds 75 octets, continuations included.
	veryLong := strings.Repeat("bàè", 60) // multibyte runes near the cut
	for _, physical := range strings.Split(Fold(veryLong), "\r\n") {
		if len(physical) > 75 {
			t.Fatalf("physical line of %d octets: %q", len(physical), physical)
		}
	}
	// Unfolding (removing CRLF+space) restores the original line.
	unfolded := strings.ReplaceAll(Fold(veryLong), "\r\n ", "")
	if unfolded != veryLong {
		t.Fatalf("unfolded = %q, want the original", unfolded)
	}
}
