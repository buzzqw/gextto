package torrent

import (
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/internal/addrlist"
	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
	"github.com/buzzqw/gextto/internal/gxcore/internal/bufferpool"
	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piece"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piecedownloader"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piecewriter"
)

// pooledPieceLength is a 2 MiB piece: the size at which the old fixed cap of
// eight buffers retained 16 MiB per torrent.
const pooledPieceLength = 128 * piece.BlockSize

// fillPiecePool borrows n buffers from p and releases them all, leaving the
// pool holding exactly what a burst of pieces used to leave reachable.
func fillPiecePool(t *testing.T, p *bufferpool.Pool, pieceLength, n int) {
	t.Helper()
	bufs := make([]bufferpool.Buffer, n)
	for i := range bufs {
		bufs[i] = p.GetUncleared(pieceLength)
	}
	for _, b := range bufs {
		b.Release()
	}
	if got := p.Retained(); got != n {
		t.Fatalf("pool retained %d buffers, want the %d borrowed", got, n)
	}
}

// TestCompletionTrimsThePiecePool: a torrent that reaches completion keeps no
// recycled piece buffers. The piece downloaders are closed first, so their
// buffers are in the pool when the trim runs; a write still in flight trims
// again when the ring empties (endPieceWrite).
func TestCompletionTrimsThePiecePool(t *testing.T) {
	pool := bufferpool.NewForPieces(pooledPieceLength, piecePoolBudgetBytes)
	fillPiecePool(t, pool, pooledPieceLength, 4)

	tr := &torrent{
		session:   &Session{},
		completeC: make(chan struct{}),
		addrList:  addrlist.New(16, nil, 0, nil),
		bitfield:  bitfield.New(1),
		piecePool: pool,
	}
	tr.selectionMask, tr.selectionMaskSet = nil, true
	tr.bitfield.Set(0)

	if !tr.checkCompletion() {
		t.Fatal("every piece is present: the torrent should complete")
	}
	if got := pool.Retained(); got != 0 {
		t.Fatalf("pool retained %d buffers after completion, want 0", got)
	}
}

// TestEndPieceWriteTrimsThePoolOnceComplete: completion can land while a write
// is still in flight, so the buffer that write returns must not stay in the
// pool of a seeding torrent.
func TestEndPieceWriteTrimsThePoolOnceComplete(t *testing.T) {
	tr, _, pool := newWriteBudgetTorrent(t, testWritePieceLength, 1)
	tr.piecePool = pool
	tr.completed = true
	tr.pendingWrites = 1
	fillPiecePool(t, pool, testWritePieceLength, 1)

	tr.endPieceWrite()

	if got := pool.Retained(); got != 0 {
		t.Fatalf("pool retained %d buffers after the ring emptied, want 0", got)
	}
}

// TestStopTrimsThePiecePool: a stopped torrent keeps no piece buffers either.
// The workers are cancelled and drained before closeData, so the buffers the
// write ring returned are already in the pool when it is trimmed.
func TestStopTrimsThePiecePool(t *testing.T) {
	data := []byte("pooled piece payload")
	file := newLifecycleWriteFile()
	file.allowWrite()
	p := lifecyclePiece(file, data)
	tr := newStopLifecycleTorrent(t, file, p)
	tr.id = "stop-piece-pool"
	tr.infoPtr.Store(&metainfo.Info{Length: int64(len(data))})
	tr.bitfield = bitfield.New(1)
	pool := bufferpool.NewForPieces(len(data), piecePoolBudgetBytes)
	tr.piecePool = pool
	fillPiecePool(t, pool, len(data), 8)

	tr.stop(nil)

	if got := pool.Retained(); got != 0 {
		t.Fatalf("pool retained %d buffers after stop, want 0", got)
	}
}

// pooledDownloader opens a piece fetch whose alloc hands out pooled buffers,
// charges the session for it the way startPieceDownloaderFor does, and
// registers it on the peer.
func pooledDownloader(t *testing.T, tr *torrent, sess *Session, pool *bufferpool.Pool, pe *peer.Peer) *piecedownloader.PieceDownloader {
	t.Helper()
	pi := pipePiece(0, int(pooledPieceLength/piece.BlockSize))
	tr.infoPtr.Store(&metainfo.Info{PieceLength: pi.Length})
	tr.piecePool = pool
	pd := piecedownloader.New(pi, pe, false, tr.pieceBufferFor(pi))
	_ = pd.Data() // the first block landed: the fetch now owns a buffer
	if !pd.HasBuffer() {
		t.Fatal("the downloader did not take a buffer")
	}
	if ok := sess.ram.Request(tr.id, pe, tr.pieceRAMUnits(), nil, nil); !ok {
		t.Fatal("the RAM request was queued, the test budget is too small")
	}
	tr.pieceDownloaders[pe] = map[uint32]*piecedownloader.PieceDownloader{pi.Index: pd}
	pe.ConcurrentPieces++
	pe.Downloading = true
	return pd
}

// TestAbandonedDownloaderReturnsItsBufferToThePool: a fetch retired without a
// writer (choke, cancel, peer loss, stop) gives its piece buffer back to the
// pool, and the write-cache charge is refunded exactly once even if the close
// is repeated.
func TestAbandonedDownloaderReturnsItsBufferToThePool(t *testing.T) {
	pool := bufferpool.NewForPieces(pooledPieceLength, piecePoolBudgetBytes)
	tr, sess, _ := newWriteBudgetTorrent(t, pooledPieceLength, 1)
	pe := &peer.Peer{}
	pd := pooledDownloader(t, tr, sess, pool, pe)
	if got := pool.Retained(); got != 0 {
		t.Fatalf("pool retained %d buffers while the fetch holds one, want 0", got)
	}

	tr.closePieceDownloader(pd)

	if got := pool.Retained(); got != 1 {
		t.Fatalf("pool retained %d buffers after the abandoned piece, want 1", got)
	}
	if got := sess.ram.Stats().AllocatedSize; got != 0 {
		t.Fatalf("allocated after the downloader closed = %d, want 0", got)
	}
	if pd.HasBuffer() {
		t.Fatal("the retired downloader still points at recycled memory")
	}

	// A second retirement finds nothing registered: no second release, no
	// second refund.
	tr.closePieceDownloader(pd)
	if got := pool.Retained(); got != 1 {
		t.Fatalf("pool retained %d buffers after a repeated close, want 1", got)
	}
	if got := sess.ram.Stats().AllocatedSize; got != 0 {
		t.Fatalf("allocated after a repeated close = %d, want 0", got)
	}
}

// TestHandedOffBufferStaysOutOfThePool: the piece that goes to the write ring
// keeps its buffer out of the pool and its charge on the budget until the
// writer releases them, so retiring the downloader cannot recycle memory a
// write is still filling.
func TestHandedOffBufferStaysOutOfThePool(t *testing.T) {
	pool := bufferpool.NewForPieces(pooledPieceLength, piecePoolBudgetBytes)
	tr, sess, _ := newWriteBudgetTorrent(t, pooledPieceLength, 1)
	pe := &peer.Peer{}
	pd := pooledDownloader(t, tr, sess, pool, pe)

	tr.handOffPieceDownloader(pd)

	if got := pool.Retained(); got != 0 {
		t.Fatalf("pool retained %d buffers at handoff, want 0: the writer owns it", got)
	}
	if got := sess.ram.Stats().AllocatedSize; got != int64(pooledPieceLength) {
		t.Fatalf("allocated at handoff = %d, want the reservation to follow the buffer (%d)", got, pooledPieceLength)
	}

	pw := piecewriter.New(pd.Piece, peerPieceWrite{peer: pe, units: tr.pieceRAMUnits()}, pd.Buffer)
	tr.releaseWrittenPiece(pw)

	if got := pool.Retained(); got != 1 {
		t.Fatalf("pool retained %d buffers after the write, want 1", got)
	}
	if got := sess.ram.Stats().AllocatedSize; got != 0 {
		t.Fatalf("allocated after the write = %d, want 0", got)
	}
}
