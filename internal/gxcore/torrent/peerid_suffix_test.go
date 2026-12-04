package torrent

import (
	"strings"
	"testing"
)

// TestPeerIDSuffixFollowsTheClient: the tail after the prefix has the shape
// the named client sends; rain and anacrolix keep their random bytes.
func TestPeerIDSuffixFollowsTheClient(t *testing.T) {
	build := func(prefix string) []byte {
		id := make([]byte, 20)
		n := copy(id, prefix)
		if err := fillPeerIDSuffix(id, n); err != nil {
			t.Fatal(err)
		}
		return id
	}
	only := func(b []byte, set string) bool {
		for _, c := range b {
			if strings.IndexByte(set, c) < 0 {
				return false
			}
		}
		return true
	}
	for range 200 {
		if id := build("-GX1.1.405-"); !only(id[11:], gxPeerIDChars) || string(id[:11]) != "-GX1.1.405-" {
			t.Fatalf("gx-core peer id %q", id)
		}
		if id := build("-qB5230-"); !only(id[8:], libtorrentPeerIDChars) {
			t.Fatalf("qBittorrent peer id %q", id)
		}
		id := build("-TR4130-")
		if !only(id[8:], transmissionPeerIDChars) {
			t.Fatalf("Transmission peer id %q", id)
		}
		total := 0
		for _, c := range id[8:] {
			total += strings.IndexByte(transmissionPeerIDChars, c)
		}
		if total%36 != 0 {
			t.Fatalf("Transmission peer id %q fails its check character", id)
		}
	}
	// Random bytes stay random: over 200 ids some byte falls outside the
	// printable sets.
	binary := false
	for range 200 {
		if id := build("-RN2.4.4-"); !only(id[9:], libtorrentPeerIDChars) {
			binary = true
		}
	}
	if !binary {
		t.Fatal("the rain identity lost its random-byte tail")
	}
}
