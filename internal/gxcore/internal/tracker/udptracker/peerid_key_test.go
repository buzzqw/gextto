package udptracker

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/internal/tracker"
)

// TestAnnounceKeepsThePeerID: a UDP tracker sees the same peer id as peers and
// HTTP trackers, and the key is its tail, as the HTTP announce sends it.
func TestAnnounceKeepsThePeerID(t *testing.T) {
	var req tracker.AnnounceRequest
	copy(req.Torrent.PeerID[:], "-GX1.1.405-abcdefghi")
	r := newTransportRequest(context.Background(), req, "127.0.0.1:1", "")
	if r.PeerID != req.Torrent.PeerID {
		t.Fatalf("peer id sent = %q, want %q", r.PeerID, req.Torrent.PeerID)
	}
	if want := binary.BigEndian.Uint32(req.Torrent.PeerID[16:20]); r.Key != want {
		t.Fatalf("key = %#x, want %#x", r.Key, want)
	}
}
