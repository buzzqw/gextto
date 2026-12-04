package torrent

import (
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peer"
)

// threeFileTorrent is three files of one piece each: "b" is piece 1, so a
// selection is a mask over whole pieces and the test can read it at a glance.
func threeFileTorrent(t *testing.T) *torrent {
	t.Helper()
	info := &metainfo.Info{
		PieceLength: 10,
		NumPieces:   3,
		Length:      30,
		Files: []metainfo.File{
			{Path: "a", Length: 10},
			{Path: "b", Length: 10},
			{Path: "c", Length: 10},
		},
	}
	tr := torrentWithInfo(info)
	tr.session = &Session{config: Config{
		// The selection the torrent has now: the file "b" came back.
		FilePriorities: func(string) []int { return []int{4, 4, 4} },
	}}
	tr.bitfield = bitfield.New(3)
	tr.bitfield.Set(0)
	tr.bitfield.Set(2)
	tr.peers = map[*peer.Peer]struct{}{}
	return tr
}

// TestStartReopensACompletedTorrentWhoseSelectionGrew: the masks and the
// wanted-piece counter are cached from the previous selection, and after a
// selection grew they describe the old files. A start that trusts them leaves
// the torrent reading as a seed until allocation rebuilds them, and in that
// window every peer that connects is told we are a seed and dropped as "both
// seeds": the download that was about to start has nobody left to ask.
func TestStartReopensACompletedTorrentWhoseSelectionGrew(t *testing.T) {
	tr := threeFileTorrent(t)
	// What the caches look like after completing the selection {a, c}.
	tr.completed = true
	tr.selectionMask, tr.selectionMaskSet = []bool{false, true, false}, true
	tr.wantedMissing, tr.wantedCountValid = 0, true

	tr.reopenForGrownSelection()

	if tr.completed {
		t.Fatal("the torrent still reads as a seed: the peers that arrive before allocation are dropped")
	}
	if tr.wantedComplete() {
		t.Fatal("piece 1 of the grown selection is missing: the torrent is not complete")
	}
	if tr.completeC == nil {
		t.Fatal("a reopened torrent needs a fresh completion channel")
	}
}

// TestReopeningForgetsTheBothSeedsAddresses: a peer that had nothing for us
// while we seeded is remembered by address and skipped as a dial candidate.
// Once pieces are wanted again that peer is a candidate like any other.
func TestReopeningForgetsTheBothSeedsAddresses(t *testing.T) {
	tr := threeFileTorrent(t)
	tr.completed = true
	tr.selectionMask, tr.selectionMaskSet = []bool{false, true, false}, true
	tr.wantedMissing, tr.wantedCountValid = 0, true
	tr.seedPeerIPs = map[string]struct{}{"127.0.0.1": {}}

	tr.reopenForGrownSelection()

	if _, ok := tr.seedPeerIPs["127.0.0.1"]; ok {
		t.Fatal("the address is still skipped as 'both seeds' although the torrent wants pieces again")
	}
}
