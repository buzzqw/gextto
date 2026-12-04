package torrent

import (
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piece"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piecedownloader"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piecepicker"
)

// TestDeselectedPieceDownloadsAreCancelled: a file deselected mid-download
// stops arriving at once. The fetch of a piece that only that file needed is
// withdrawn, the fetch of a piece still wanted keeps going.
func TestDeselectedPieceDownloadsAreCancelled(t *testing.T) {
	tr := &torrent{
		session:          &Session{},
		pieces:           []piece.Piece{{Index: 0, Length: 16 << 10}, {Index: 1, Length: 16 << 10}},
		pieceDownloaders: map[*peer.Peer]map[uint32]*piecedownloader.PieceDownloader{},
	}
	tr.piecePicker = piecepicker.New(tr.pieces, 4, nil, false, false)
	pe := &peer.Peer{Bitfield: bitfield.New(2)}
	tr.pieceDownloaders[pe] = map[uint32]*piecedownloader.PieceDownloader{}
	for i := uint32(0); i < 2; i++ {
		tr.piecePicker.HandleHave(pe, i)
	}
	for i := 0; i < 2; i++ {
		pi, _ := tr.piecePicker.PickFor(pe)
		if pi == nil {
			t.Fatal("the picker did not hand out both pieces")
		}
		tr.pieceDownloaders[pe][pi.Index] = &piecedownloader.PieceDownloader{Piece: pi, Peer: pe}
		pe.ConcurrentPieces++
	}
	pe.Downloading = true

	tr.pieces[0].Skip = true
	if refill := tr.cancelSkippedDownloads(); len(refill) != 1 || refill[0] != pe {
		t.Fatalf("peers to refill = %v, want the one that lost a fetch", refill)
	}
	if _, ok := tr.pieceDownloaders[pe][0]; ok {
		t.Fatal("the deselected piece is still being downloaded")
	}
	if _, ok := tr.pieceDownloaders[pe][1]; !ok {
		t.Fatal("the piece still wanted was cancelled too")
	}
	if n := len(tr.piecePicker.RequestedPeers(0)); n != 0 {
		t.Fatalf("picker still lists %d requester(s) of the deselected piece", n)
	}
	if pe.ConcurrentPieces != 1 || !pe.Downloading {
		t.Fatalf("peer state after the cancel: %d pieces, downloading=%v", pe.ConcurrentPieces, pe.Downloading)
	}
	if tr.cancelSkippedDownloads() != nil {
		t.Fatal("a second pass found something to cancel")
	}
}
