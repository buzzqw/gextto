package cachedpiece

import (
	"encoding/binary"

	"github.com/buzzqw/gextto/internal/gxcore/internal/piece"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piececache"
)

// CachedPiece serves the blocks of one piece through the shared read cache,
// so repeated uploads of the same block hit memory instead of the disk.
type CachedPiece struct {
	pi       *piece.Piece
	cache    *piececache.Cache
	readSize int64
	peerID   []byte
	prefetch bool
	// onReadFailure, when set, is told that the disk could not be read.
	onReadFailure func()
}

// OnReadFailure sets a function called when a block cannot be read from the
// disk (a file removed while it is shared). It must not block: it runs on the
// peer's writer goroutine.
func (c *CachedPiece) OnReadFailure(f func()) *CachedPiece {
	c.onReadFailure = f
	return c
}

// New binds pi to the cache. Disk is read in readSize chunks; peerID scopes
// the cache keys. prefetch loads the next block in the background: leave it off on
// a mapped file, because the load outlives the request and reading a mapping after
// the torrent closed it is not safe the way a read of a closed file is.
func New(pi *piece.Piece, cache *piececache.Cache, readSize int64, peerID [20]byte, prefetch bool) *CachedPiece {
	return &CachedPiece{pi: pi, cache: cache, readSize: readSize, peerID: peerID[:], prefetch: prefetch}
}

// cacheKey identifies one cached block: peer + piece index + block number.
// The array lives on the stack, so one string allocation remains (the map key)
// instead of the slice + string pair this used to make for every block served.
func (c *CachedPiece) cacheKey(block uint32) string {
	var key [20 + 4 + 4]byte
	copy(key[:20], c.peerID)
	binary.BigEndian.PutUint32(key[20:24], c.pi.Index)
	binary.BigEndian.PutUint32(key[24:28], block)
	return string(key[:])
}

// ReadAt implements io.ReaderAt. Only the block containing off is loaded; the
// requested span is then copied out of it. Starting a block also loads the next
// one of the piece in the background, so the disk works while this block goes out
// on the socket: serving a peer alternates the two otherwise, and each waits for
// the other.
func (c *CachedPiece) ReadAt(p []byte, off int64) (n int, err error) {
	block := uint32(off / c.readSize)
	blockBegin := int64(block) * c.readSize

	buf, release, err := c.cache.GetPinned(c.cacheKey(block), c.loader(block))
	if err != nil {
		if c.onReadFailure != nil {
			c.onReadFailure()
		}
		return 0, err
	}
	// The block stays out of the buffer pool until the copy is done: another
	// request can evict the item meanwhile.
	n = copy(p, buf[off-blockBegin:])
	release()
	if c.prefetch && off == blockBegin {
		if next := blockBegin + c.readSize; next < int64(c.pi.Length) {
			c.cache.Prefetch(c.cacheKey(block+1), c.loader(block+1))
		}
	}
	return n, nil
}

// loader reads one block of the piece from storage.
func (c *CachedPiece) loader(block uint32) piececache.Loader {
	return func() ([]byte, error) {
		begin := int64(block) * c.readSize
		end := min(begin+c.readSize, int64(c.pi.Length))
		b := c.cache.TakeBuffer(int(end - begin))
		_, err := c.pi.Data.ReadAt(b, begin)
		return b, err
	}
}
