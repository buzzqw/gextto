package main

import (
	"math"
	"testing"
)

// TestPeerContribution follows qBittorrent's Contribution column: bytes sent
// over the bytes the peer has, or over the whole torrent while it has none.
func TestPeerContribution(t *testing.T) {
	const mb = 1 << 20
	cases := []struct {
		uploaded int64
		progress float64
		total    int64
		want     float64
	}{
		{5 * mb, 0.05, 100 * mb, 100},
		{5 * mb, 0.50, 100 * mb, 10},
		{75 * mb, 0.50, 100 * mb, 150},
		{75 * mb, 0, 100 * mb, 75},
		{0, 0.5, 100 * mb, 0},
		{5 * mb, 0.5, 0, 0},
	}
	for _, c := range cases {
		if got := peerContribution(c.uploaded, c.progress, c.total); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("peerContribution(%d, %v, %d) = %v, want %v", c.uploaded, c.progress, c.total, got, c.want)
		}
	}
}
