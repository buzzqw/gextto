package bufferpool

import "testing"

// TestGetClearsAndGetUnclearedKeeps pins the contract: Get always hands out
// zeroed bytes, GetUncleared leaves the caller to overwrite them.
func TestGetClearsAndGetUnclearedKeeps(t *testing.T) {
	p := New(16)
	b := p.GetUncleared(16)
	if len(b.Data) != 16 {
		t.Fatalf("GetUncleared length %d, want 16", len(b.Data))
	}
	for i := range b.Data {
		b.Data[i] = 0xff
	}
	b.Release()
	for i := 0; i < 100; i++ {
		got := p.Get(8)
		for _, v := range got.Data {
			if v != 0 {
				t.Fatalf("Get returned a dirty byte %#x", v)
			}
		}
		got.Release()
	}
}

// TestBoundedPoolRetainsAtMostTheCap: a burst of pieces must not leave an
// unbounded number of one-megabyte buffers reachable after the burst.
func TestBoundedPoolRetainsAtMostTheCap(t *testing.T) {
	p := NewBounded(4096, 4)
	// Borrow them all before releasing: a sequential borrow/release reuses the
	// same buffer and proves nothing about the cap.
	bufs := make([]Buffer, 100)
	for i := range bufs {
		bufs[i] = p.GetUncleared(4096)
	}
	for _, b := range bufs {
		b.Release()
	}
	if got := p.Retained(); got != 4 {
		t.Fatalf("retained %d buffers, want the cap of 4", got)
	}
	if got := p.TrimTo(1); got != 3 {
		t.Fatalf("TrimTo dropped %d buffers, want 3", got)
	}
	if got := p.Retained(); got != 1 {
		t.Fatalf("retained after trim = %d, want 1", got)
	}
	// A borrow after a trim still works.
	b := p.Get(16)
	if len(b.Data) != 16 {
		t.Fatalf("borrowed %d bytes, want 16", len(b.Data))
	}
	b.Release()
}

// TestNewForPiecesDerivesTheCapFromTheBudget pins the byte bound of a piece
// pool: the count of retained pieces follows the piece length (at most eight),
// so the memory a torrent keeps after a burst is budget-bounded and not
// piece-count-bounded.
func TestNewForPiecesDerivesTheCapFromTheBudget(t *testing.T) {
	const budget = 8 << 20
	cases := []struct {
		name        string
		pieceLength int
		want        int
	}{
		{"2 MiB pieces hold four of the budget", 2 << 20, 4},
		{"256 KiB pieces hit the eight-buffer ceiling", 256 << 10, 8},
		{"8 MiB pieces hold a single buffer", 8 << 20, 1},
		{"pieces larger than the budget still keep one", 64 << 20, 1},
		{"a nonsense piece length keeps one", 0, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := NewForPieces(c.pieceLength, budget)
			// Borrow them all before releasing, or the same buffer is reused
			// and the cap is not exercised.
			bufs := make([]Buffer, 12)
			for i := range bufs {
				bufs[i] = p.GetUncleared(c.pieceLength)
			}
			for _, b := range bufs {
				b.Release()
			}
			if got := p.Retained(); got != c.want {
				t.Fatalf("retained %d buffers, want %d", got, c.want)
			}
			if got := p.TrimTo(0); got != c.want {
				t.Fatalf("TrimTo(0) dropped %d buffers, want %d", got, c.want)
			}
			if got := p.Retained(); got != 0 {
				t.Fatalf("retained after TrimTo(0) = %d, want 0", got)
			}
		})
	}
}

// TestNewForPiecesKeepsTheBudgetBytes: the retained bytes never exceed the
// budget, with the single buffer floor for pieces that are themselves bigger
// than it.
func TestNewForPiecesKeepsTheBudgetBytes(t *testing.T) {
	const budget = 8 << 20
	for _, pieceLength := range []int{1 << 16, 256 << 10, 1 << 20, 2 << 20, 4 << 20, 8 << 20, 16 << 20} {
		p := NewForPieces(pieceLength, budget)
		bufs := make([]Buffer, 12)
		for i := range bufs {
			bufs[i] = p.GetUncleared(pieceLength)
		}
		for _, b := range bufs {
			b.Release()
		}
		got := p.Retained() * pieceLength
		if got > budget && !(p.Retained() == 1 && pieceLength > budget) {
			t.Fatalf("piece length %d retains %d bytes, over the %d budget", pieceLength, got, budget)
		}
	}
}

// TestReleaseOfAZeroBufferIsANoop: a hand-built or empty Buffer has no pool to
// return to, so releasing it must do nothing instead of panicking. The close
// paths release whatever the downloader holds without asking where it came
// from.
func TestReleaseOfAZeroBufferIsANoop(t *testing.T) {
	Buffer{}.Release()
	Buffer{Data: make([]byte, 8)}.Release()
}
