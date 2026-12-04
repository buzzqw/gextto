package piecedownloader

import (
	"time"

	"errors"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bufferpool"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piece"
)

var (
	// ErrBlockDuplicate rejects an already-received block.
	ErrBlockDuplicate = errors.New("received duplicate block")
	// ErrBlockNotRequested flags data that arrived without a request. The
	// bytes are still kept; the error only notifies the caller.
	ErrBlockNotRequested = errors.New("received not requested block")
	// ErrBlockInvalid rejects blocks outside the piece's block map.
	ErrBlockInvalid = errors.New("received block is invalid")
)

// PieceDownloader pulls every block of one piece from one peer into a
// buffer. Padding ranges never travel: they are absent from the block map.
//
// The buffer is taken when the first byte has to land in it, not when the
// piece opens. A peer keeps two pieces open so its request pipe never runs
// dry, and the blocks arrive in request order: the second piece receives
// nothing until the first is complete. Taking its buffer at the first block
// lets it reuse the one the first piece just handed to the writer, instead of
// holding a second piece of memory per peer for the whole download.
type PieceDownloader struct {
	Piece       *piece.Piece
	Peer        Peer
	AllowedFast bool
	// Buffer is the piece's bytes; empty until Data or a block needs it.
	Buffer bufferpool.Buffer

	alloc     func() bufferpool.Buffer
	hasBuffer bool

	blocks    map[uint32]uint32   // begin -> length
	remaining []uint32            // unrequested begins, in piece order
	pending   map[uint32]struct{} // in-flight begins
	done      map[uint32]struct{} // received begins

	// One block at a time is timed from request to arrival: probeBegin is
	// its offset (valid while probing), probeAt when it was requested.
	// Timing every block cost a clock read per request and per arrival on
	// the hottest path; a sample per round trip tells the same story.
	probing    bool
	probeBegin uint32
	probeAt    time.Time
	latency    time.Duration
}

// Peer abstracts the connection a piece is fetched from.
type Peer interface {
	RequestPiece(index, begin, length uint32)
	CancelPiece(index, begin, length uint32)
	EnabledFast() bool
}

// New plans the block map of pi (padding excluded) for pe. alloc provides the
// piece buffer, zeroed where padding is, the first time one is needed.
func New(pi *piece.Piece, pe Peer, allowedFast bool, alloc func() bufferpool.Buffer) *PieceDownloader {
	blocks := pi.CalculateBlocks()
	byBegin := make(map[uint32]uint32, len(blocks))
	order := make([]uint32, len(blocks))
	for i, blk := range blocks {
		byBegin[blk.Begin] = blk.Length
		order[i] = blk.Begin
	}
	return &PieceDownloader{
		Piece:       pi,
		Peer:        pe,
		AllowedFast: allowedFast,
		alloc:       alloc,
		blocks:      byBegin,
		remaining:   order,
		pending:     make(map[uint32]struct{}, len(blocks)),
		done:        make(map[uint32]struct{}, len(blocks)),
	}
}

// Data returns the piece buffer, taking it on the first call.
func (d *PieceDownloader) Data() []byte {
	if !d.hasBuffer {
		d.Buffer = d.alloc()
		d.hasBuffer = true
	}
	return d.Buffer.Data
}

// HasBuffer reports whether the piece holds a buffer yet.
func (d *PieceDownloader) HasBuffer() bool { return d.hasBuffer }

// TakeBuffer hands the piece buffer to the caller and forgets it, so the
// downloader can no longer write into memory somebody else is about to
// recycle. It is for a fetch that dies with its buffer (choke, cancel, peer
// loss, stop): a buffer handed to the write ring belongs to the writer, and is
// released there. Releasing a Buffer twice is safe (a zero Buffer releases
// nothing), so the caller can release whatever it gets.
func (d *PieceDownloader) TakeBuffer() bufferpool.Buffer {
	b := d.Buffer
	d.Buffer = bufferpool.Buffer{}
	d.hasBuffer = false
	return b
}

// Choked requeues the in-flight requests — unless allowed-fast applies or
// the peer speaks fast (it will cancel for us).
func (d *PieceDownloader) Choked() {
	if d.AllowedFast || d.Peer.EnabledFast() {
		return
	}
	for begin := range d.pending {
		delete(d.pending, begin)
		d.remaining = append(d.remaining, begin)
	}
	d.probing = false
}

// GotBlock stores one received block, validating map membership, size,
// duplication and solicitation in that order.
func (d *PieceDownloader) GotBlock(begin uint32, data []byte) error {
	length, ok := d.blocks[begin]
	if !ok || length != uint32(len(data)) {
		return ErrBlockInvalid
	}
	if _, ok := d.done[begin]; ok {
		return ErrBlockDuplicate
	}
	copy(d.Data()[begin:begin+uint32(len(data))], data)
	d.done[begin] = struct{}{}
	if _, ok := d.pending[begin]; !ok {
		return ErrBlockNotRequested
	}
	delete(d.pending, begin)
	if d.probing && begin == d.probeBegin {
		d.latency = time.Since(d.probeAt)
		d.probing = false
	}
	return nil
}

// Latency is the request-to-arrival time of the last timed block, or zero
// when the block GotBlock just stored was not the timed one. The caller reads
// it right after GotBlock; it is reset on read.
func (d *PieceDownloader) Latency() time.Duration {
	l := d.latency
	d.latency = 0
	return l
}

// Prefill marks the block at begin as already present, copying data into the
// piece buffer: it is never requested from the peer. It is for blocks a local
// source already holds (swarm merge at block granularity); the whole piece is
// still verified against its hash once complete. It must be called before the
// first RequestBlocks and reports whether the block was taken.
func (d *PieceDownloader) Prefill(begin uint32, data []byte) bool {
	if l, ok := d.blocks[begin]; !ok || l != uint32(len(data)) {
		return false
	}
	if _, ok := d.done[begin]; ok {
		return false
	}
	if _, ok := d.pending[begin]; ok {
		return false
	}
	copy(d.Data()[begin:begin+uint32(len(data))], data)
	d.done[begin] = struct{}{}
	for i, b := range d.remaining {
		if b == begin {
			d.remaining = append(d.remaining[:i], d.remaining[i+1:]...)
			break
		}
	}
	return true
}

// Rejected requeues one refused request, reporting whether it was ours.
func (d *PieceDownloader) Rejected(begin, length uint32) bool {
	if l, ok := d.blocks[begin]; !ok || l != length {
		return false
	}
	delete(d.pending, begin)
	d.remaining = append(d.remaining, begin)
	if d.probing && begin == d.probeBegin {
		d.probing = false
	}
	return true
}

// CancelPending withdraws every in-flight request. Call it when the
// remaining blocks move to another peer.
func (d *PieceDownloader) CancelPending() {
	for begin := range d.pending {
		length, ok := d.blocks[begin]
		if !ok {
			panic("cannot get block")
		}
		d.Peer.CancelPiece(d.Piece.Index, begin, length)
	}
}

// RequestBlocks issues up to queueLength new requests in piece order,
// skipping already-received blocks, and returns how many went out — so the
// caller can share one in-flight budget across a peer's pieces.
func (d *PieceDownloader) RequestBlocks(queueLength int) int {
	requested := 0
	for _, begin := range d.remaining {
		if len(d.pending) >= queueLength {
			break
		}
		length, ok := d.blocks[begin]
		if !ok {
			panic("cannot get block")
		}
		if _, ok := d.done[begin]; !ok {
			d.Peer.RequestPiece(d.Piece.Index, begin, length)
		}
		d.remaining = d.remaining[1:]
		d.pending[begin] = struct{}{}
		if !d.probing {
			d.probing, d.probeBegin, d.probeAt = true, begin, time.Now()
		}
		requested++
	}
	return requested
}

// Pending counts the in-flight requests.
func (d *PieceDownloader) Pending() int { return len(d.pending) }

// Remaining counts the never-requested blocks.
func (d *PieceDownloader) Remaining() int { return len(d.remaining) }

// Done reports a fully received piece.
func (d *PieceDownloader) Done() bool {
	return len(d.done) == len(d.blocks)
}
