package verifier

import (
	"crypto/sha1"
	"errors"
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/internal/filesection"
	"github.com/buzzqw/gextto/internal/gxcore/internal/merkle"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piece"
)

// countingFile counts how many times a piece's bytes are read, so a skipped
// piece can be proven not to be re-read.
type countingFile struct {
	data  []byte
	reads int
}

func (f *countingFile) ReadAt(p []byte, off int64) (int, error) {
	f.reads++
	return copy(p, f.data[off:]), nil
}

func (f *countingFile) WriteAt(p []byte, off int64) (int, error) { return len(p), nil }

func makePiece(index uint32, data []byte) (piece.Piece, *countingFile) {
	sum := sha1.Sum(data)
	f := &countingFile{data: data}
	p := piece.Piece{
		Index:  index,
		Length: uint32(len(data)),
		Hash:   sum[:],
		Data:   filesection.Piece{{File: f, Offset: 0, Length: int64(len(data))}},
	}
	return p, f
}

func runVerifier(t *testing.T, pieces []piece.Piece, skip func(uint32) bool) (*Verifier, int) {
	t.Helper()
	v := New()
	v.Skip = skip
	progressC := make(chan Progress, len(pieces)+1)
	resultC := make(chan *Verifier, 1)
	v.Run(pieces, progressC, resultC)
	close(progressC)
	n := 0
	for range progressC {
		n++
	}
	return <-resultC, n
}

// TestSkipsAlreadyVerifiedPieces: a piece marked by Skip is set without being
// read or hashed, the others are verified normally, and every piece still
// reports progress.
func TestSkipsAlreadyVerifiedPieces(t *testing.T) {
	pa, fa := makePiece(0, []byte("piece-a-16-bytes"))
	pb, fb := makePiece(1, []byte("piece-b-16-bytes"))

	v, progress := runVerifier(t, []piece.Piece{pa, pb}, func(i uint32) bool { return i == 0 })

	if v.Bitfield == nil || !v.Bitfield.Test(0) || !v.Bitfield.Test(1) {
		t.Fatalf("bitfield does not hold both pieces: %v", v.Bitfield)
	}
	if fa.reads != 0 {
		t.Errorf("skipped piece was read %d times, want 0", fa.reads)
	}
	if fb.reads != 1 {
		t.Errorf("verified piece read %d times, want 1", fb.reads)
	}
	if progress != 2 {
		t.Errorf("progress reports = %d, want 2", progress)
	}
}

// TestVerifiesWithoutSkip is the control: without Skip every piece is read.
func TestVerifiesWithoutSkip(t *testing.T) {
	pa, fa := makePiece(0, []byte("0123456789abcdef"))
	v, _ := runVerifier(t, []piece.Piece{pa}, nil)
	if !v.Bitfield.Test(0) {
		t.Fatal("piece not verified")
	}
	if fa.reads != 1 {
		t.Errorf("reads = %d, want 1", fa.reads)
	}
}

// TestPrepareAndOnly: Prepare runs first in the verifier goroutine and may set
// Skip/Only; with Only, a piece outside the set is neither read nor marked,
// which is what lets an empty, just-created storage skip hashing its holes.
func TestPrepareAndOnly(t *testing.T) {
	pa, fa := makePiece(0, []byte("piece-a-16-bytes"))
	pb, fb := makePiece(1, []byte("piece-b-16-bytes"))

	v := New()
	prepared := false
	v.Prepare = func(stop <-chan struct{}) {
		prepared = true
		v.Skip = func(i uint32) bool { return i == 0 }
		v.Only = func(i uint32) bool { return i == 0 }
	}
	resultC := make(chan *Verifier, 1)
	v.Run([]piece.Piece{pa, pb}, make(chan Progress, 4), resultC)
	<-resultC
	if !prepared {
		t.Fatal("Prepare did not run")
	}
	if !v.Bitfield.Test(0) || v.Bitfield.Test(1) {
		t.Fatalf("bitfield = %v/%v, want only piece 0", v.Bitfield.Test(0), v.Bitfield.Test(1))
	}
	if fa.reads != 0 || fb.reads != 0 {
		t.Fatalf("reads = %d/%d, want none", fa.reads, fb.reads)
	}
}

// TestCloseDuringPrepare: closing the verifier while Prepare runs stops it
// before any piece is read, and Close does not wait for the whole check.
func TestCloseDuringPrepare(t *testing.T) {
	pa, fa := makePiece(0, []byte("piece-a-16-bytes"))
	v := New()
	entered := make(chan struct{})
	v.Prepare = func(stop <-chan struct{}) {
		close(entered)
		<-stop
	}
	go v.Run([]piece.Piece{pa}, make(chan Progress, 1), make(chan *Verifier))
	<-entered
	v.Close()
	if fa.reads != 0 {
		t.Fatalf("piece read %d time(s) after close", fa.reads)
	}
}

// makeV2Piece builds a BEP 52 piece whose merkle root matches data.
func makeV2Piece(index uint32, data []byte) (piece.Piece, *countingFile) {
	leaves := merkle.LeafHashes(data)
	root := merkle.Root(leaves)
	f := &countingFile{data: data}
	p := piece.Piece{
		Index:    index,
		Length:   uint32(len(data)),
		Hash:     root[:],
		V2:       true,
		V2Leaves: len(leaves),
		Data:     filesection.Piece{{File: f, Offset: 0, Length: int64(len(data))}},
	}
	return p, f
}

// TestVerifierChecksV2PiecesWithTheMerkleTree: the whole-torrent check reads v2
// pieces too, and it must accept them on their merkle root alone. Checking a v2
// piece with SHA-1 (the layout it does not have) would reject every v2 file.
func TestVerifierChecksV2PiecesWithTheMerkleTree(t *testing.T) {
	good := make([]byte, 2*piece.BlockSize)
	for i := range good {
		good[i] = byte(i)
	}
	corrupt := append([]byte(nil), good...)
	corrupt[len(corrupt)-1] ^= 0xff

	pa, _ := makeV2Piece(0, good)
	// The piece is hashed over the good bytes; the bytes on disk are corrupt,
	// which is what the verifier has to catch.
	pb, _ := makeV2Piece(1, good)
	pb.Data = filesection.Piece{{File: &countingFile{data: corrupt}, Offset: 0, Length: int64(len(corrupt))}}

	v, _ := runVerifier(t, []piece.Piece{pa, pb}, nil)
	if v.Error != nil {
		t.Fatalf("verifier error: %v", v.Error)
	}
	if !v.Bitfield.Test(0) {
		t.Error("the valid v2 piece was not marked done")
	}
	if v.Bitfield.Test(1) {
		t.Error("a corrupt v2 piece was marked done")
	}
}

// TestCheckPieceDispatchesOnTheLayout pins the branch itself: a v2 piece whose
// bytes match its merkle root passes even though its SHA-1 is unrelated, and a
// v1 piece is never asked for a merkle root.
func TestCheckPieceDispatchesOnTheLayout(t *testing.T) {
	data := make([]byte, piece.BlockSize)
	for i := range data {
		data[i] = byte(i)
	}
	v2, _ := makeV2Piece(0, data)
	v1, _ := makePiece(0, data)

	v := &Verifier{}
	if !v.checkPiece(&v2, data, sha1.New()) {
		t.Fatal("a v2 piece did not verify against its merkle root")
	}
	if !v.checkPiece(&v1, data, sha1.New()) {
		t.Fatal("a v1 piece did not verify against its SHA-1")
	}

	broken := append([]byte(nil), data...)
	broken[0] ^= 0xff
	if v.checkPiece(&v2, broken, sha1.New()) {
		t.Fatal("a corrupt v2 piece verified")
	}
	if v.checkPiece(&v1, broken, sha1.New()) {
		t.Fatal("a corrupt v1 piece verified")
	}
}

// failingFile reads like a broken disk.
type failingFile struct{ countingFile }

var errBrokenDisk = errors.New("broken disk")

func (f *failingFile) ReadAt([]byte, int64) (int, error) { return 0, errBrokenDisk }

// TestPipelineReportsPiecesInOrder: reading and hashing run apart, yet progress
// stays in piece order and a damaged piece is the only bit left unset.
func TestPipelineReportsPiecesInOrder(t *testing.T) {
	var pieces []piece.Piece
	for i := range uint32(40) {
		data := make([]byte, 1024+int(i)) // varying lengths, as v2 tails do
		data[0] = byte(i)
		p, _ := makePiece(i, data)
		pieces = append(pieces, p)
	}
	pieces[17].Hash = make([]byte, 20)

	v := New()
	progressC := make(chan Progress, len(pieces)+1)
	resultC := make(chan *Verifier, 1)
	v.Run(pieces, progressC, resultC)
	close(progressC)
	next := uint32(1)
	for step := range progressC {
		if step.Checked != next {
			t.Fatalf("progress %d, want %d", step.Checked, next)
		}
		next++
	}
	if next != 41 {
		t.Fatalf("%d progress steps, want 40", next-1)
	}
	got := <-resultC
	if got.Error != nil {
		t.Fatal(got.Error)
	}
	for i := range uint32(40) {
		if got.Bitfield.Test(i) == (i == 17) {
			t.Fatalf("piece %d: bit %v", i, got.Bitfield.Test(i))
		}
	}
}

// TestPipelineStopsOnReadError: a read failure ends the check and reaches the
// caller, with no goroutine left behind waiting for a buffer.
func TestPipelineStopsOnReadError(t *testing.T) {
	good, _ := makePiece(0, []byte("good piece"))
	bad, _ := makePiece(1, []byte("bad piece!"))
	bad.Data = filesection.Piece{{File: &failingFile{}, Offset: 0, Length: int64(bad.Length)}}
	after, f := makePiece(2, []byte("never read"))

	got, steps := runVerifier(t, []piece.Piece{good, bad, after}, nil)
	if !errors.Is(got.Error, errBrokenDisk) {
		t.Fatalf("error %v", got.Error)
	}
	if f.reads != 0 {
		t.Fatal("a piece past the failure was read")
	}
	if steps != 1 {
		t.Fatalf("%d progress steps, want 1", steps)
	}
}

// TestAllSkippedAllocatesNoReadBuffers: a resume check marks every piece from
// Skip without reading a byte, so it must not reserve the two widest-piece
// buffers at all.
func TestAllSkippedAllocatesNoReadBuffers(t *testing.T) {
	pa, fa := makePiece(0, []byte("piece-a-16-bytes"))
	pb, fb := makePiece(1, []byte("piece-b-32-bytes..............."))

	v, progress := runVerifier(t, []piece.Piece{pa, pb}, func(uint32) bool { return true })

	if v.readBufWidth != 0 {
		t.Fatalf("read buffer width = %d, want none", v.readBufWidth)
	}
	if !v.Bitfield.Test(0) || !v.Bitfield.Test(1) {
		t.Fatalf("skipped pieces were not marked: %v", v.Bitfield)
	}
	if fa.reads != 0 || fb.reads != 0 {
		t.Fatalf("reads = %d/%d, want none", fa.reads, fb.reads)
	}
	if progress != 2 {
		t.Fatalf("progress reports = %d, want 2", progress)
	}
}

// TestOnlyExcludingEverythingAllocatesNoReadBuffers: a merge-only check whose
// Only accepts nothing reads nothing and must not allocate buffers either.
func TestOnlyExcludingEverythingAllocatesNoReadBuffers(t *testing.T) {
	pa, fa := makePiece(0, []byte("piece-a-16-bytes"))
	pb, fb := makePiece(1, []byte("piece-b-16-bytes"))

	v := New()
	v.Only = func(uint32) bool { return false }
	resultC := make(chan *Verifier, 1)
	v.Run([]piece.Piece{pa, pb}, make(chan Progress, 4), resultC)
	got := <-resultC

	if got.readBufWidth != 0 {
		t.Fatalf("read buffer width = %d, want none", got.readBufWidth)
	}
	if fa.reads != 0 || fb.reads != 0 {
		t.Fatalf("reads = %d/%d, want none", fa.reads, fb.reads)
	}
	if got.Bitfield.Test(0) || got.Bitfield.Test(1) {
		t.Fatal("pieces outside Only were marked")
	}
}

// TestMixedSkipSizesBuffersToTheWidestReadablePiece: the buffers follow the
// pieces that will really be read, so a wide skipped piece does not inflate
// them. Results and reads stay exactly as with a full-width buffer.
func TestMixedSkipSizesBuffersToTheWidestReadablePiece(t *testing.T) {
	small, fSmall := makePiece(0, []byte("small piece"))
	wide, fWide := makePiece(1, make([]byte, 8192)) // skipped: must not size the pool
	medium, fMedium := makePiece(2, make([]byte, 300))

	v, progress := runVerifier(t, []piece.Piece{small, wide, medium}, func(i uint32) bool { return i == 1 })

	if v.readBufWidth != 300 {
		t.Fatalf("read buffer width = %d, want 300 (the widest piece actually read)", v.readBufWidth)
	}
	if fWide.reads != 0 {
		t.Fatalf("skipped wide piece was read %d time(s)", fWide.reads)
	}
	if fSmall.reads != 1 || fMedium.reads != 1 {
		t.Fatalf("read pieces reads = %d/%d, want 1/1", fSmall.reads, fMedium.reads)
	}
	if !v.Bitfield.Test(0) || !v.Bitfield.Test(1) || !v.Bitfield.Test(2) {
		t.Fatalf("verification result changed: %v", v.Bitfield)
	}
	if progress != 3 {
		t.Fatalf("progress reports = %d, want 3", progress)
	}
}

// TestLazyBuffersDoNotChangeVerificationResults: the same pieces verify to the
// same bits with lazy buffers as with a full check, corrupt ones included.
func TestLazyBuffersDoNotChangeVerificationResults(t *testing.T) {
	good, _ := makePiece(0, []byte("good piece of 16"))
	skipped, _ := makePiece(1, make([]byte, 2048))
	bad, _ := makePiece(2, []byte("bad piece of 15!"))
	bad.Hash = make([]byte, 20)

	v, _ := runVerifier(t, []piece.Piece{good, skipped, bad}, func(i uint32) bool { return i == 1 })
	if v.Error != nil {
		t.Fatalf("verifier error: %v", v.Error)
	}
	if !v.Bitfield.Test(0) || !v.Bitfield.Test(1) {
		t.Fatal("a good or skipped piece was not marked done")
	}
	if v.Bitfield.Test(2) {
		t.Fatal("a corrupt piece was marked done")
	}
	if v.readBufWidth != len("bad piece of 15!") {
		t.Fatalf("read buffer width = %d, want %d", v.readBufWidth, len("bad piece of 15!"))
	}
}

// TestReadsWithoutPreallocatedBuffers: width 0 means no read was expected,
// but a piece that still needs one must get a buffer instead of deadlocking on
// an empty pool.
func TestReadsWithoutPreallocatedBuffers(t *testing.T) {
	p, f := makePiece(0, []byte("late piece"))
	v := New()
	readC := make(chan readPiece, 1)
	freeC := make(chan []byte, 2)
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		err = v.readPieces([]piece.Piece{p}, readC, freeC, 0, make(chan struct{}))
		close(readC)
	}()
	r := <-readC
	if r.skip || string(r.buf) != "late piece" {
		t.Fatalf("piece not read: skip=%v buf=%q", r.skip, r.buf)
	}
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if f.reads != 1 {
		t.Fatalf("reads = %d, want 1", f.reads)
	}
}

// BenchmarkVerifierPipeline is one check over pieces already in memory: the cost
// of the reader, the hasher and the hand-off between them.
func BenchmarkVerifierPipeline(b *testing.B) {
	data := make([]byte, 1<<20)
	var pieces []piece.Piece
	for i := range uint32(32) {
		p, _ := makePiece(i, data)
		pieces = append(pieces, p)
	}
	b.SetBytes(int64(len(pieces) * len(data)))
	for b.Loop() {
		v := New()
		progressC := make(chan Progress, len(pieces)+1)
		resultC := make(chan *Verifier, 1)
		v.Run(pieces, progressC, resultC)
		if got := <-resultC; got.Error != nil {
			b.Fatal(got.Error)
		}
	}
}
