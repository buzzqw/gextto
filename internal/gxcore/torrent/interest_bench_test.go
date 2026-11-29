package torrent

import (
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peerprotocol"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piece"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piecedownloader"
)

// BenchmarkUpdateInterestNothingWanted is the worst case of the interest check
// that runs for every peer at every completed piece: a peer that holds only
// what we already have forces a scan of the whole bitfield (100k pieces).
func BenchmarkUpdateInterestNothingWanted(b *testing.B) {
	const n = 100_000
	tr := &torrent{pieces: make([]piece.Piece, n), bitfield: bitfield.New(n)}
	pe := &peer.Peer{Bitfield: bitfield.New(n)}
	for i := uint32(0); i < n; i += 2 {
		tr.bitfield.Set(i)
		pe.Bitfield.Set(i)
	}
	b.ReportAllocs()
	for b.Loop() {
		tr.updateInterestedState(pe)
	}
	if pe.ClientInterested {
		b.Fatal("interested in a peer with nothing we miss")
	}
}

// BenchmarkUpdateInterestWithCounter is the same check as above after the
// torrent loop has established the incremental counters: no bitfield scan.
func BenchmarkUpdateInterestWithCounter(b *testing.B) {
	const n = 100_000
	tr := &torrent{pieces: make([]piece.Piece, n), bitfield: bitfield.New(n)}
	pe := &peer.Peer{Bitfield: bitfield.New(n)}
	for i := uint32(0); i < n; i += 2 {
		tr.bitfield.Set(i)
		pe.Bitfield.Set(i)
	}
	tr.interestCountValid = true
	b.ReportAllocs()
	for b.Loop() {
		tr.updateInterestedState(pe)
	}
	if pe.ClientInterested {
		b.Fatal("interested in a peer with nothing we miss")
	}
}

// BenchmarkWantedCompleteCounter is the O(1) completion check used on the
// piece path, against the scan measured by the temporary analysis benchmark.
func BenchmarkWantedCompleteCounter(b *testing.B) {
	const n = 27250
	tr := &torrent{pieces: make([]piece.Piece, n), bitfield: bitfield.New(n)}
	for i := uint32(0); i < n-1; i++ {
		tr.bitfield.Set(i)
	}
	tr.wantedCountValid = true
	tr.wantedMissing = 1
	b.ReportAllocs()
	for b.Loop() {
		if tr.wantedComplete() {
			b.Fatal("reported complete with one piece missing")
		}
	}
}

// TestInterestCounterTracksHaveAndCompletion pins the incremental counter to
// the exact bitfield predicate across HAVE, verification and DontHave.
func TestInterestCounterTracksHaveAndCompletion(t *testing.T) {
	const n = 4
	tr := &torrent{
		pieces:           make([]piece.Piece, n),
		bitfield:         bitfield.New(n),
		pieceDownloaders: map[*peer.Peer]map[uint32]*piecedownloader.PieceDownloader{},
	}
	tr.setInfo(&metainfo.Info{NumPieces: n})
	tr.recomputeWantedMissing()
	tr.refreshInterest()
	if tr.wantedMissing != n {
		t.Fatalf("wanted missing = %d, want %d", tr.wantedMissing, n)
	}
	pe := loopbackPeer(t, 7)
	pe.Bitfield = bitfield.New(n)
	// The interest transitions are real protocol messages: run the pumps so
	// SendMessage does not block on a queue nobody drains.
	go pe.Run(make(chan peer.Message, 16), make(chan peer.PieceMessage, 16),
		make(chan *peer.Peer, 16), make(chan *peer.Peer, 16))
	t.Cleanup(func() { pe.Close() })
	tr.peers = map[*peer.Peer]struct{}{pe: {}}

	tr.noteHave(pe, peerprotocol.HaveMessage{Index: 0})
	tr.noteHave(pe, peerprotocol.HaveMessage{Index: 1})
	if pe.WantedMissing != 2 || !pe.ClientInterested {
		t.Fatalf("after two HAVEs: counter=%d interested=%v, want 2 true", pe.WantedMissing, pe.ClientInterested)
	}

	tr.bitfield.Set(0)
	tr.pieceVerifiedCounters(0)
	tr.updateInterestedState(pe)
	if pe.WantedMissing != 1 || !tr.peerHasWanted(pe) || !pe.ClientInterested {
		t.Fatalf("after piece 0: counter=%d exact=%v interested=%v, want 1 true true", pe.WantedMissing, tr.peerHasWanted(pe), pe.ClientInterested)
	}

	tr.bitfield.Set(1)
	tr.pieceVerifiedCounters(1)
	tr.updateInterestedState(pe)
	if pe.WantedMissing != 0 || tr.peerHasWanted(pe) || pe.ClientInterested {
		t.Fatalf("after piece 1: counter=%d exact=%v interested=%v, want 0 false false", pe.WantedMissing, tr.peerHasWanted(pe), pe.ClientInterested)
	}

	tr.noteHave(pe, peerprotocol.HaveMessage{Index: 2})
	tr.handleDontHave(pe, peerprotocol.DontHaveMessage{Index: 2})
	if pe.WantedMissing != 0 || tr.peerHasWanted(pe) {
		t.Fatalf("after DontHave: counter=%d exact=%v, want 0 false", pe.WantedMissing, tr.peerHasWanted(pe))
	}
}

// TestInterestIgnoresDeselectedPieces: a peer holding only pieces of
// deselected files is not interesting (we would hold one of its unchoke slots
// for nothing), and becomes so once it has a wanted piece.
func TestInterestIgnoresDeselectedPieces(t *testing.T) {
	const n = 200
	tr := &torrent{pieces: make([]piece.Piece, n), bitfield: bitfield.New(n), skipBits: bitfield.New(n)}
	pe := &peer.Peer{Bitfield: bitfield.New(n)}
	for i := uint32(100); i < n; i++ {
		tr.skipBits.Set(i)
		pe.Bitfield.Set(i)
	}
	if tr.peerHasWanted(pe) {
		t.Fatal("deselected pieces made the peer interesting")
	}
	pe.Bitfield.Set(7)
	if !tr.peerHasWanted(pe) {
		t.Fatal("a wanted piece was not seen")
	}
}

// TestPeerUsefulness: a fresh connection is kept during its grace period, a
// seed (full or partial) keeps only interested peers, and a downloader keeps
// peers that hold a wanted piece.
func TestPeerUsefulness(t *testing.T) {
	const n = 64
	old := time.Now().Add(-time.Hour)
	tr := &torrent{pieces: make([]piece.Piece, n), bitfield: bitfield.New(n)}
	pe := &peer.Peer{Bitfield: bitfield.New(n), ConnectedAt: old}
	if tr.peerUseful(pe) {
		t.Fatal("a peer with nothing we want is useful")
	}
	pe.ConnectedAt = time.Now()
	if !tr.peerUseful(pe) {
		t.Fatal("a fresh connection was judged before its grace period")
	}
	pe.ConnectedAt = old
	pe.Bitfield.Set(3)
	if !tr.peerUseful(pe) {
		t.Fatal("a peer with a wanted piece is useless")
	}
	tr.completed = true
	if tr.peerUseful(pe) {
		t.Fatal("a seed kept a peer that is not interested")
	}
	pe.PeerInterested = true
	if !tr.peerUseful(pe) {
		t.Fatal("a seed dropped an interested peer")
	}
}
