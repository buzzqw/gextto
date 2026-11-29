package torrent

import (
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/merkle"
	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
)

// TestClearRebuildableCaches: every cache that can be rebuilt on demand is
// dropped, so a stopped torrent does not keep its hashes, prefix table,
// super-seeding tables or merge snapshot in memory.
func TestClearRebuildableCaches(t *testing.T) {
	info := &metainfo.Info{}
	tr := &torrent{
		v2BlockTrees:         map[string]*v2BlockTreeEntry{"a": {bytes: 10}},
		v2BlockBytes:         10,
		v2BlockBusy:          map[string]bool{"b": true},
		v2BlockBuilds:        1,
		v2BlockFailed:        map[string]time.Time{"c": time.Now()},
		v2Trees:              map[string]*merkle.LayerTree{"d": nil},
		v2FilePiecePrefix:    []int{0, 1, 2},
		v2FilePiecePrefixFor: info,
		superAvail:           []uint16{1, 2},
		superAdv:             []bool{true, false},
		superCandidate:       []int32{0, 1},
	}
	tr.localData.Store(&localDataSnapshot{})

	tr.clearRebuildableCaches()

	if tr.v2BlockTrees != nil || tr.v2BlockBytes != 0 || tr.v2BlockBusy != nil ||
		tr.v2BlockBuilds != 0 || tr.v2BlockFailed != nil {
		t.Fatal("block-tree cache not cleared")
	}
	if tr.v2Trees != nil {
		t.Fatalf("piece tree cache not cleared: %v", tr.v2Trees)
	}
	if tr.v2FilePiecePrefix != nil || tr.v2FilePiecePrefixFor != nil {
		t.Fatalf("v2 prefix table not cleared: %v/%v", tr.v2FilePiecePrefix, tr.v2FilePiecePrefixFor)
	}
	if tr.superAvail != nil || tr.superAdv != nil || tr.superCandidate != nil {
		t.Fatalf("super-seeding tables not cleared: %v/%v/%v", tr.superAvail, tr.superAdv, tr.superCandidate)
	}
	if tr.localData.Load() != nil {
		t.Fatal("local-data snapshot not cleared")
	}
}

// TestClearRebuildableCachesOnAnEmptyTorrent: the clearing hook is safe on a
// torrent that never built any cache and can run twice.
func TestClearRebuildableCachesOnAnEmptyTorrent(t *testing.T) {
	tr := &torrent{}
	tr.clearRebuildableCaches()
	tr.clearRebuildableCaches()
	if tr.localData.Load() != nil {
		t.Fatal("local-data snapshot appeared")
	}
}
