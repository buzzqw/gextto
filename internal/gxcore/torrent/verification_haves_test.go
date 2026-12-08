package torrent

import (
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
)

// After a check, the peers hear only of the pieces they did not know: a merge
// check on a large torrent sent a HAVE for every piece again, past the bound of
// the peer writer, and closed every connection.
func TestNewlyVerifiedHavesAnnounceOnlyNewPieces(t *testing.T) {
	const pieces = 40000
	previous := bitfield.New(pieces)
	current := bitfield.New(pieces)
	for i := uint32(0); i < pieces; i++ {
		current.Set(i)
		if i != 7 && i != 39999 {
			previous.Set(i)
		}
	}
	haves := newlyVerifiedHaves(previous, current)
	if len(haves) != 2 || haves[0].Index != 7 || haves[1].Index != 39999 {
		t.Fatalf("haves = %+v, want only pieces 7 and 39999", haves)
	}
	// With no previous bitfield (a first check) every verified piece counts.
	if got := newlyVerifiedHaves(nil, current); len(got) != pieces {
		t.Fatalf("first check announced %d pieces, want %d", len(got), pieces)
	}
}
