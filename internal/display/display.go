// Package display prepares text that comes from outside — a torrent's file
// names, a peer's client name — for the screen.
//
// BitTorrent names are untrusted input. A file called "video.mkv.exe" can be
// made to look like "video.mkv" with a right-to-left override, and a zero-width
// space can hide a second extension or push the useful part of a row out of
// view. The tables in both interfaces use this package so what a person reads
// is what the file is: characters with no visible form are written out as
// [U+XXXX] and runs of spaces are folded.
package display

import (
	"fmt"
	"strings"
	"unicode"
)

// Text makes untrusted text safe and readable on one line. Tabs, newlines and
// every kind of space become a single space, runs of spaces collapse, and a
// character that would not be visible (control, bidi override, zero width,
// line or paragraph separator) is written out as [U+XXXX]. Printable text,
// accents included, is left alone.
func Text(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	pendingSpace := false
	for _, r := range s {
		if r == '\t' || r == '\n' || r == '\r' || unicode.Is(unicode.Zs, r) {
			pendingSpace = true
			continue
		}
		if unicode.IsPrint(r) && !unicode.Is(unicode.Cf, r) {
			if pendingSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
		} else {
			if pendingSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			fmt.Fprintf(&b, "[U+%04X]", r)
		}
		pendingSpace = false
	}
	return strings.TrimSpace(b.String())
}

// Middle shortens s to at most max characters, keeping both ends: the tail is
// what says what a file is (".mkv", ".exe"), and an end-truncated path hides
// exactly that. A string that already fits is returned as it is.
func Middle(s string, max int) string {
	if max <= 1 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	head := (max - 1) / 2
	tail := max - 1 - head
	return string(runes[:head]) + "…" + string(runes[len(runes)-tail:])
}
