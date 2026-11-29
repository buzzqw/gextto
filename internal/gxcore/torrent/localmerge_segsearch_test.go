package torrent

import (
	"bytes"
	"io"
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
	"github.com/buzzqw/gextto/internal/gxcore/internal/filesection"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piece"
)

// segMemFile is an in-memory io.ReaderAt/WriterAt used to build synthetic
// local data snapshots for the v1 section-search tests.
type segMemFile []byte

func (m segMemFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off > int64(len(m)) {
		return 0, io.EOF
	}
	n := copy(p, m[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (m segMemFile) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off > int64(len(m)) {
		return 0, io.ErrShortWrite
	}
	n := copy(m[off:], p)
	if n < len(p) {
		return n, io.ErrShortWrite
	}
	return n, nil
}

// naiveCopyV1 is the full-scan implementation copyV1PieceFromSource replaces,
// kept as a reference so the search version can be checked for equivalence.
func naiveCopyV1(dst []byte, dp *piece.Piece, segs map[string][]srcSeg, snap *localDataSnapshot, have []byte, srcLen, dstLen map[string]int64) (ok, partial bool, spans []span) {
	var total, covered int64
	var pos int64
	for si := range dp.Data {
		sec := &dp.Data[si]
		if sec.Padding {
			pos += sec.Length
			continue
		}
		total += sec.Length
		if srcLen[sec.Name] != dstLen[sec.Name] || dstLen[sec.Name] == 0 {
			pos += sec.Length
			continue
		}
		lo0, hi0 := sec.Offset, sec.Offset+sec.Length
		for _, sg := range segs[sec.Name] {
			lo := max(lo0, sg.fileOff)
			hi := min(hi0, sg.fileOff+sg.length)
			if lo >= hi || !bitSet(have, int(sg.piece)) {
				continue
			}
			sp := &snap.pieces[sg.piece]
			if len(sp.Data) == 0 || sp.Length == 0 {
				continue
			}
			dstStart := pos + (lo - lo0)
			if _, err := sp.Data.ReadAt(dst[dstStart:dstStart+(hi-lo)], sg.pieceOff+(lo-sg.fileOff)); err != nil {
				continue
			}
			spans = append(spans, span{lo: dstStart, hi: dstStart + (hi - lo)})
			covered += hi - lo
		}
		pos += sec.Length
	}
	if total == 0 || covered == 0 {
		return false, false, nil
	}
	return covered == total, covered < total, spans
}

func sameSpans(a, b []span) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestCopyV1PieceFromSourceOutOfOrder exercises the sorted-section search on a
// snapshot whose pieces were published out of file order, with several source
// sections overlapping one destination section. The optimized copy must give
// exactly the same bytes and spans as the naive full scan.
func TestCopyV1PieceFromSourceOutOfOrder(t *testing.T) {
	const (
		fileLen   = 1000
		pieceLen  = 100
		numPieces = fileLen / pieceLen
		name      = "data.bin"
	)
	src := make([]byte, fileLen)
	for i := range src {
		src[i] = byte(i)
	}
	storage := segMemFile(src)

	// Publish the pieces in reverse file order: piece 0 holds the last file
	// section, piece numPieces-1 holds the first. sourceV1Segments appends in
	// piece order, so its raw segments are out of file order until sorted.
	snap := &localDataSnapshot{length: fileLen, pieceLength: pieceLen}
	snap.pieces = make([]piece.Piece, numPieces)
	bf := bitfield.New(numPieces)
	for i := 0; i < numPieces; i++ {
		fileOff := int64(numPieces-1-i) * pieceLen
		snap.pieces[i] = piece.Piece{
			Index:  uint32(i),
			Length: pieceLen,
			Data: filesection.Piece{{
				File:   storage,
				Offset: fileOff,
				Length: pieceLen,
				Name:   name,
			}},
		}
		bf.Set(uint32(i)) // every source piece is verified
	}
	segs := sourceV1Segments(snap)
	have := bf.Bytes()

	// sourceV1Segments must have sorted the sections by fileOff.
	gotSegs := segs[name]
	if len(gotSegs) != numPieces {
		t.Fatalf("segments = %d, want %d", len(gotSegs), numPieces)
	}
	for i := 1; i < len(gotSegs); i++ {
		if gotSegs[i-1].fileOff >= gotSegs[i].fileOff {
			t.Fatalf("segments not sorted by fileOff at %d: %d >= %d", i, gotSegs[i-1].fileOff, gotSegs[i].fileOff)
		}
	}

	// One destination section overlapping several source pieces, strictly
	// inside the file so some segments fall before lo0 and some after hi0.
	const dstOff, dstLen = 250, 500
	dp := &piece.Piece{
		Data: filesection.Piece{{Offset: dstOff, Length: dstLen, Name: name}},
	}
	lens := map[string]int64{name: fileLen}
	buf := make([]byte, dstLen)

	ok, partial, spans := copyV1PieceFromSource(buf, dp, segs, snap, have, lens, lens)
	naiveOK, naivePartial, naiveSpans := naiveCopyV1(make([]byte, dstLen), dp, segs, snap, have, lens, lens)
	if ok != naiveOK || partial != naivePartial || !sameSpans(spans, naiveSpans) {
		t.Fatalf("optimized = (%v, %v, %v), naive = (%v, %v, %v)", ok, partial, spans, naiveOK, naivePartial, naiveSpans)
	}
	if !ok || partial {
		t.Fatalf("a fully covered section must be ok and not partial: ok=%v partial=%v", ok, partial)
	}
	if !bytes.Equal(buf, src[dstOff:dstOff+dstLen]) {
		t.Fatal("assembled bytes differ from the source file range")
	}
}

// BenchmarkCopyV1PieceFromSource measures the section search on a snapshot of
// 20k source pieces where one destination piece overlaps only ten of them: the
// search touches ten sections instead of scanning all 20k.
func BenchmarkCopyV1PieceFromSource(b *testing.B) {
	const (
		fileLen   = 2_000_000
		pieceLen  = 100
		numPieces = fileLen / pieceLen
		name      = "data.bin"
		dstOff    = 990_000
		dstLen    = 1000
	)
	src := make([]byte, fileLen)
	for i := range src {
		src[i] = byte(i)
	}
	storage := segMemFile(src)

	snap := &localDataSnapshot{length: fileLen, pieceLength: pieceLen}
	snap.pieces = make([]piece.Piece, numPieces)
	bf := bitfield.New(numPieces)
	for i := 0; i < numPieces; i++ {
		snap.pieces[i] = piece.Piece{
			Index:  uint32(i),
			Length: pieceLen,
			Data: filesection.Piece{{
				File:   storage,
				Offset: int64(i) * pieceLen,
				Length: pieceLen,
				Name:   name,
			}},
		}
		bf.Set(uint32(i))
	}
	segs := sourceV1Segments(snap)
	have := bf.Bytes()

	dp := &piece.Piece{
		Data: filesection.Piece{{Offset: dstOff, Length: dstLen, Name: name}},
	}
	lens := map[string]int64{name: fileLen}
	buf := make([]byte, dstLen)

	b.Run("optimized", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			copyV1PieceFromSource(buf, dp, segs, snap, have, lens, lens)
		}
	})
	b.Run("naive", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			naiveCopyV1(buf, dp, segs, snap, have, lens, lens)
		}
	})
}
