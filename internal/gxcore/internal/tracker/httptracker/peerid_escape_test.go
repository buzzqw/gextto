package httptracker

import "testing"

// TestPeerIDEscape: the peer id goes out like common clients write it, the
// client prefix readable and every other byte percent-encoded.
func TestPeerIDEscape(t *testing.T) {
	id := func(s string) (b [20]byte) {
		if len(s) != 20 {
			t.Fatalf("peer id %q has length %d", s, len(s))
		}
		copy(b[:], s)
		return
	}
	cases := []struct{ in, want string }{
		{"-qB5230-\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\xff", "-qB5230-%00%01%02%03%04%05%06%07%08%09%0a%ff"},
		{"abc-._~XYZ0123456789", "abc-._~XYZ0123456789"},
		{"/:@[`{\x7f\x80\xff +%&09azAZ~", "%2f%3a%40%5b%60%7b%7f%80%ff%20%2b%25%2609azAZ~"},
	}
	for _, c := range cases {
		if got := peerIDEscape(id(c.in)); got != c.want {
			t.Errorf("peerIDEscape(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// The info hash keeps one %XX per byte.
	if got := percentEscape(id("-GX1.2.3-abcdefghijk")); got[:9] != "%2d%47%58" {
		t.Errorf("percentEscape changed: %q", got)
	}
}
