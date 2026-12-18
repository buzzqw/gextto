package cachedpiece

import (
	"bytes"
	"crypto/rand"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/filesection"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piece"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piececache"
)

// countedFile counts the reads that reach storage.
type countedFile struct {
	data  []byte
	reads atomic.Int32
}

func (f *countedFile) ReadAt(p []byte, off int64) (int, error) {
	f.reads.Add(1)
	return copy(p, f.data[off:]), nil
}

func (f *countedFile) WriteAt(p []byte, _ int64) (int, error) { return len(p), nil }

func newPiece(t *testing.T, size int) (*piece.Piece, *countedFile, *piececache.Cache) {
	t.Helper()
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	f := &countedFile{data: data}
	cache := piececache.New(1<<20, time.Minute, 1)
	t.Cleanup(cache.Close)
	return &piece.Piece{
		Length: uint32(size),
		Data:   filesection.Piece{{File: f, Offset: 0, Length: int64(size)}},
	}, f, cache
}

func waitReads(t *testing.T, f *countedFile, want int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for f.reads.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("%d reads, want %d", f.reads.Load(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestPrefetchLoadsTheNextBlockOnce: starting a block loads the next one in the
// background, and serving that block later does not read the disk again.
func TestPrefetchLoadsTheNextBlockOnce(t *testing.T) {
	const block = 4096
	pi, f, cache := newPiece(t, 3*block)
	c := New(pi, cache, block, [20]byte{1}, true)

	got := make([]byte, block)
	if _, err := c.ReadAt(got, 0); err != nil || !bytes.Equal(got, f.data[:block]) {
		t.Fatalf("block 0: %v", err)
	}
	waitReads(t, f, 2)
	if _, err := c.ReadAt(got, block); err != nil || !bytes.Equal(got, f.data[block:2*block]) {
		t.Fatalf("block 1: %v", err)
	}
	waitReads(t, f, 3)
	if _, err := c.ReadAt(got, 2*block); err != nil || !bytes.Equal(got, f.data[2*block:]) {
		t.Fatalf("block 2: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if n := f.reads.Load(); n != 3 {
		t.Fatalf("%d disk reads for 3 blocks", n)
	}
}

// TestPrefetchStopsAtThePieceEnd: no load past the last block, and a read inside
// a block does not start one.
func TestPrefetchStopsAtThePieceEnd(t *testing.T) {
	const block = 4096
	pi, f, cache := newPiece(t, block)
	c := New(pi, cache, block, [20]byte{1}, true)
	got := make([]byte, 16)
	if _, err := c.ReadAt(got, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadAt(got, 100); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if n := f.reads.Load(); n != 1 {
		t.Fatalf("%d disk reads for a one-block piece", n)
	}
}

// TestPrefetchOff: a mapped file reads only what the request needs.
func TestPrefetchOff(t *testing.T) {
	const block = 4096
	pi, f, cache := newPiece(t, 2*block)
	c := New(pi, cache, block, [20]byte{1}, false)
	if _, err := c.ReadAt(make([]byte, 16), 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if n := f.reads.Load(); n != 1 {
		t.Fatalf("%d disk reads with prefetch off", n)
	}
}

// cacheKeySink keeps the key result alive so the compiler cannot elide it.
var cacheKeySink string

// TestCacheKeyAllocations: the key is built in a stack array; only the string
// map key remains, not a separate []byte copy per served block.
func TestCacheKeyAllocations(t *testing.T) {
	c := &CachedPiece{peerID: make([]byte, 20), pi: &piece.Piece{Index: 7}}
	allocs := testing.AllocsPerRun(200, func() {
		cacheKeySink = c.cacheKey(3)
	})
	if allocs > 1 {
		t.Fatalf("cacheKey allocates %.2f times, want at most 1", allocs)
	}
}

// goneFile fails every read, like a file removed from the disk.
type goneFile struct{}

func (goneFile) ReadAt([]byte, int64) (int, error)      { return 0, os.ErrNotExist }
func (goneFile) WriteAt(p []byte, _ int64) (int, error) { return len(p), nil }

// TestReadFailureIsReported: a block that cannot be read reaches the error to
// the writer and calls the read-failure hook once per failed read; a good read
// never calls it.
func TestReadFailureIsReported(t *testing.T) {
	cache := piececache.New(1<<20, time.Minute, 1)
	t.Cleanup(cache.Close)
	var failures atomic.Int32
	gone := &piece.Piece{Length: 4096, Data: filesection.Piece{{File: goneFile{}, Length: 4096}}}
	c := New(gone, cache, 4096, [20]byte{2}, false).OnReadFailure(func() { failures.Add(1) })
	if _, err := c.ReadAt(make([]byte, 4096), 0); err == nil {
		t.Fatal("a read of a removed file succeeded")
	}
	if failures.Load() != 1 {
		t.Fatalf("hook called %d times, want 1", failures.Load())
	}

	pi, _, okCache := newPiece(t, 4096)
	ok := New(pi, okCache, 4096, [20]byte{3}, false).OnReadFailure(func() { failures.Add(1) })
	if _, err := ok.ReadAt(make([]byte, 4096), 0); err != nil {
		t.Fatal(err)
	}
	if failures.Load() != 1 {
		t.Fatal("a good read called the failure hook")
	}
	// Without a hook a failure is only returned.
	if _, err := New(gone, cache, 4096, [20]byte{4}, false).ReadAt(make([]byte, 4096), 0); err == nil {
		t.Fatal("a read of a removed file succeeded without a hook")
	}
}
