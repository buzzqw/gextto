package piecepicker

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/internal/filesection"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piece"
)

// Benchmarks for the engine, to measure the cost of the picker paths that
// re-scan on every call. Run with:
//
//	go test -run '^$' -bench 'BenchmarkPicker' -benchmem \
//	    github.com/buzzqw/gextto/internal/gxcore/internal/piecepicker
//
// The scans walk the piece table in index order; the benchmarks size it like a
// large torrent (27250 pieces) or a busy swarm (150 peers).

func benchPieces(n int) []piece.Piece {
	pieces := make([]piece.Piece, n)
	for i := range pieces {
		pieces[i] = piece.Piece{Index: uint32(i), Length: testPieceLength}
	}
	return pieces
}

// benchPackPieces lays n pieces over files of equal size, as in a season
// pack, so the file-edge pass has real edges to look at.
func benchPackPieces(n, files int) []piece.Piece {
	pieces := benchPieces(n)
	perFile := n / files
	for i := range pieces {
		file := min(i/perFile, files-1)
		start := file * perFile
		pieces[i].Data = filesection.Piece{{
			Name:   fmt.Sprintf("episode-%02d.mkv", file),
			Offset: int64(i-start) * testPieceLength,
			Length: testPieceLength,
		}}
	}
	return pieces
}

// benchRarest builds a rarest-first picker where the requesting peer has every
// piece and three extra peers give each piece an availability of 1..3.
func benchRarest(n int) (*PiecePicker, *peer.Peer) {
	pp := New(benchPieces(n), 8, nil, false, false)
	req := testPeer(n)
	for i := 0; i < n; i++ {
		pp.HandleHave(req, uint32(i))
	}
	for p := 0; p < 3; p++ {
		other := testPeer(n)
		for i := 0; i < n; i++ {
			if rand.Intn(2) == 0 {
				pp.HandleHave(other, uint32(i))
			}
		}
	}
	return pp, req
}

func BenchmarkPickerRarestSteady(b *testing.B) {
	pp, pe := benchRarest(27250)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if pp.pickRarest(pe) == nil {
			b.Fatal("no piece picked")
		}
	}
}

// BenchmarkPickerSequentialNearlyDone marks every piece but the last as done:
// the frontier cursor skips the finished prefix instead of walking it on every
// pick.
func BenchmarkPickerSequentialNearlyDone(b *testing.B) {
	const n = 27250
	pieces := benchPieces(n)
	for i := range pieces {
		pieces[i].Done = i < n-1
	}
	pp := New(pieces, 8, nil, true, false)
	pe := testPeer(n)
	pp.HandleHave(pe, n-1) // the peer only has the last piece
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if pp.pickSequential(pe) == nil {
			b.Fatal("no piece picked")
		}
	}
}

// BenchmarkPickerFileEdgeFullScan forces pickFileEdge to visit every piece
// (no pickable edge), which is the worst case of the edge pass.
func BenchmarkPickerFileEdgeFullScan(b *testing.B) {
	const n = 27250
	pp := New(benchPackPieces(n, 24), 8, nil, false, true)
	pe := testPeer(n)
	for i := 0; i < n; i++ {
		pp.HandleHave(pe, uint32(i))
	}
	// Every piece is requested, so nothing is pickable: full scan.
	for i := range pp.pieces {
		pp.pieces[i].Requested.Add(pe)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if pp.pickFileEdge(pe) != nil {
			b.Fatal("expected no pickable edge piece")
		}
	}
}

// benchSwarm builds a rarest-first picker over n pieces with peers holders, as
// on a saturated line (168 peers measured on 2026-10-17): each peer has about
// 90 % of the pieces, so every piece has well over a hundred holders.
func benchSwarm(n, peers int) (*PiecePicker, []*peer.Peer) {
	rng := rand.New(rand.NewSource(1))
	pp := New(benchPieces(n), 8, nil, false, false)
	all := make([]*peer.Peer, peers)
	for p := range all {
		all[p] = testPeer(n)
		for i := 0; i < n; i++ {
			if rng.Intn(10) != 0 {
				pp.HandleHave(all[p], uint32(i))
			}
		}
	}
	return pp, all
}

// BenchmarkPickerRarestManyPeers picks for a peer in a swarm of 150 and gives
// the piece back, so every pick walks the same holder sets.
func BenchmarkPickerRarestManyPeers(b *testing.B) {
	pp, all := benchSwarm(4000, 150)
	pe := all[0]
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pi, _ := pp.PickFor(pe)
		if pi == nil {
			b.Fatal("no piece picked")
		}
		pp.HandleCancelDownload(pe, pi.Index)
	}
}

// BenchmarkPickerBitfieldManyPeers is a new peer's bitfield arriving in a
// swarm of 150: one HandleHave per piece it has, then its disconnect. The
// batch is what noteBitfield uses, so the index is rebuilt once, not per bit.
func BenchmarkPickerBitfieldManyPeers(b *testing.B) {
	const n = 4000
	pp, _ := benchSwarm(n, 150)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pe := testPeer(n)
		pp.BeginBatch()
		for j := 0; j < n; j++ {
			if j%10 != 0 {
				pp.HandleHave(pe, uint32(j))
			}
		}
		pp.EndBatch()
		pp.HandleDisconnect(pe)
	}
}

// BenchmarkPickerDisconnect is one peer leaving a large torrent (27250 pieces)
// it half holds, in a swarm of 50: the cost every peer departure pays on the
// torrent loop. The peer's downloads are already closed, as closePeer does.
func BenchmarkPickerDisconnect(b *testing.B) {
	const n = 27250
	pp, _ := benchSwarm(n, 50)
	pe := testPeer(n)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		pe = testPeer(n)
		for j := 0; j < n; j += 2 {
			pp.HandleHave(pe, uint32(j))
		}
		b.StartTimer()
		pp.HandleDisconnect(pe)
	}
}
