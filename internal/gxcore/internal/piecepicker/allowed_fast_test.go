package piecepicker

import (
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/internal/peer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piece"
)

// A peer cannot grow the received allowed-fast set past the cap by repeating
// or by granting every piece of the torrent.
func TestAllowedFastSetIsCapped(t *testing.T) {
	const n = 150
	pieces := make([]piece.Piece, n)
	for i := range pieces {
		pieces[i] = piece.Piece{Index: uint32(i), Length: testPieceLength}
	}
	pe := &peer.Peer{}
	pp := New(pieces, 2, nil, false, false)

	// Repeated grants of the same piece do not consume the cap.
	for i := 0; i < n; i++ {
		pp.HandleAllowedFast(pe, 0)
	}
	if got := pe.ReceivedAllowedFast.Len(); got != 1 {
		t.Fatalf("duplicate grants grew the set to %d, want 1", got)
	}

	for i := range pieces {
		pp.HandleAllowedFast(pe, uint32(i))
	}
	if got := pe.ReceivedAllowedFast.Len(); got != peer.MaxAllowedFastPieces {
		t.Fatalf("allowed-fast set = %d, want %d", got, peer.MaxAllowedFastPieces)
	}
	last := &pieces[len(pieces)-1]
	if pe.ReceivedAllowedFast.Has(last) {
		t.Fatal("a piece past the cap was recorded")
	}
}
