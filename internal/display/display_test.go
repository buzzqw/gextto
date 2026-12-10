package display

import "testing"

// TestTextWritesOutWhatCannotBeSeen locks the reason the package exists: a
// crafted name cannot hide its own extension.
func TestTextWritesOutWhatCannotBeSeen(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain", "Serie.2x05.Il.Titolo.mkv", "Serie.2x05.Il.Titolo.mkv"},
		{"accents survive", "Città.È.Là.mkv", "Città.È.Là.mkv"},
		{"right to left override", "video.\u202Emkv.exe", "video.[U+202E]mkv.exe"},
		{"zero width space", "video.\u200Bmkv.exe", "video.[U+200B]mkv.exe"},
		{"bidi isolate", "a\u2066b.exe", "a[U+2066]b.exe"},
		{"newline and tab", "a\nb\tc", "a b c"},
		{"runs of spaces", "a    b", "a b"},
		{"non breaking space", "a\u00A0\u00A0b", "a b"},
		{"control", "a\x07b", "a[U+0007]b"},
		{"empty", "", ""},
		{"only spaces", "   ", ""},
	}
	for _, c := range cases {
		if got := Text(c.in); got != c.want {
			t.Errorf("%s: Text(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

// TestTextIsIdempotent: the interface may run Text twice (a model field and a
// template helper); the second pass must not mark up the markers.
func TestTextIsIdempotent(t *testing.T) {
	once := Text("video.\u202Emkv.exe")
	if twice := Text(once); twice != once {
		t.Fatalf("Text(Text(x)) = %q, want %q", twice, once)
	}
}

// TestMiddleKeepsTheEnd: the tail is what tells a person what a file is.
func TestMiddleKeepsTheEnd(t *testing.T) {
	long := "Serie.2x05.Il.Titolo.Della.Puntata.ITA.DLMux.x264-GRUPPO.mkv"
	got := Middle(long, 40)
	if len([]rune(got)) != 40 {
		t.Fatalf("Middle length = %d, want 40 (%q)", len([]rune(got)), got)
	}
	if tail := []rune(got); string(tail[len(tail)-4:]) != ".mkv" {
		t.Fatalf("Middle lost the extension: %q", got)
	}
	if short := "b.mkv"; Middle(short, 40) != short {
		t.Fatalf("Middle changed a string that fits: %q", Middle(short, 40))
	}
	if Middle("", 10) != "" {
		t.Fatal("Middle of an empty string is not empty")
	}
}
