package torrent

import (
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
)

// TestV2BlockTreeRefusesOverBudgetFile: a file whose block tree cannot fit the
// cache must not reserve anything, while an ordinary file still builds and
// caches its tree. Over-budget requests are left to the paced partial path,
// which refuses the ones it cannot answer.
func TestV2BlockTreeRefusesOverBudgetFile(t *testing.T) {
	const hugeLength = int64(1) << 40 // 1 TiB needs about 4 GiB of hashes
	huge := &torrent{}
	huge.setInfo(&metainfo.Info{
		PieceLength: 64 << 10,
		V2:          true,
		V2Files:     []metainfo.V2File{{Length: hugeLength, HasRoot: true}},
	})
	if est := expectedV2BlockTreeBytes(hugeLength); est <= v2BlockCacheBudget {
		t.Fatalf("fixture estimate %d is not over the %d budget", est, v2BlockCacheBudget)
	}
	if tree := huge.v2BlockTree(0); tree != nil {
		t.Fatal("an over-budget file must not build a tree")
	}
	huge.v2BlockMu.Lock()
	bytes, busy, builds, trees := huge.v2BlockBytes, len(huge.v2BlockBusy), huge.v2BlockBuilds, len(huge.v2BlockTrees)
	huge.v2BlockMu.Unlock()
	if bytes != 0 || busy != 0 || builds != 0 || trees != 0 {
		t.Fatalf("over-budget file reserved memory or started a build: bytes=%d busy=%d builds=%d trees=%d", bytes, busy, builds, trees)
	}

	normal, root := v2ServeFixture(t, 0, 1, 2, 3, 4, 5) // every piece verified
	if tree := normal.v2BlockTree(0); tree != nil {
		t.Fatal("a missing block tree must start a background build")
	}
	key := string(root[:])
	deadline := time.Now().Add(5 * time.Second)
	for {
		normal.v2BlockMu.Lock()
		entry, cached := normal.v2BlockTrees[key]
		builds := normal.v2BlockBuilds
		normal.v2BlockMu.Unlock()
		if cached && builds == 0 {
			if entry.bytes <= 0 || entry.bytes > v2BlockCacheBudget {
				t.Fatalf("cached tree size %d outside the budget", entry.bytes)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("block-tree build did not finish: cached=%v builds=%d", cached, builds)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// walkV2FilePieceRange is the old per-call walk, kept as the reference for the
// precomputed table.
func walkV2FilePieceRange(info *metainfo.Info, fi int) (start, count int) {
	perFile := func(i int) int {
		f := info.V2Files[i]
		switch {
		case f.Length == 0:
			return 0
		case f.Length <= int64(info.PieceLength):
			return 1
		default:
			return int((f.Length + int64(info.PieceLength) - 1) / int64(info.PieceLength))
		}
	}
	for i := 0; i < fi; i++ {
		start += perFile(i)
	}
	return start, perFile(fi)
}

// TestV2FilePieceRangeMatchesWalk checks every file of a multi-file v2
// torrent against the walk, before initialization (fallback), after the
// prefix table is built, and after the metadata is replaced (stale table).
func TestV2FilePieceRangeMatchesWalk(t *testing.T) {
	pieceLength := int64(64 << 10)
	files := []metainfo.V2File{
		{Length: 0},
		{Length: 1},
		{Length: pieceLength},
		{Length: pieceLength + 1},
		{Length: 5 * pieceLength},
		{Length: 0},
		{Length: 3*pieceLength - 7},
	}
	info := &metainfo.Info{PieceLength: uint32(pieceLength), V2: true, V2Files: files}
	tr := &torrent{}
	tr.setInfo(info)

	check := func(label string, wantInfo *metainfo.Info) {
		t.Helper()
		for fi := range wantInfo.V2Files {
			gotStart, gotCount := tr.v2FilePieceRange(fi)
			wantStart, wantCount := walkV2FilePieceRange(wantInfo, fi)
			if gotStart != wantStart || gotCount != wantCount {
				t.Fatalf("%s file %d: range=(%d,%d), want (%d,%d)", label, fi, gotStart, gotCount, wantStart, wantCount)
			}
		}
	}
	check("without a table", info)

	tr.initV2Layers()
	if len(tr.v2FilePiecePrefix) != len(files)+1 {
		t.Fatalf("prefix table has %d entries, want %d", len(tr.v2FilePiecePrefix), len(files)+1)
	}
	check("with a table", info)

	// Replaced metadata must invalidate the table rather than use its offsets.
	other := &metainfo.Info{
		PieceLength: uint32(pieceLength),
		V2:          true,
		V2Files: []metainfo.V2File{
			{Length: 2 * pieceLength},
			{Length: 7 * pieceLength},
			{Length: 0},
		},
	}
	tr.setInfo(other)
	check("after metadata replacement", other)

	// A second initialization refreshes the table for the new metadata.
	tr.initV2Layers()
	if tr.v2FilePiecePrefixFor != other {
		t.Fatal("initV2Layers did not refresh the prefix table")
	}
	check("after reinitialization", other)
}
