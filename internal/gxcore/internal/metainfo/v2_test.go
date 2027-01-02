package metainfo

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/internal/merkle"
	"github.com/zeebo/bencode"
)

func hybridInfoBytes(t *testing.T) []byte {
	t.Helper()
	pieces := make([]byte, sha1.Size) // one piece, all zero
	info := map[string]any{
		"name":         "hybrid",
		"piece length": 16384,
		"pieces":       pieces,
		"length":       100,
		"meta version": 2,
		"file tree": map[string]any{
			"hybrid": map[string]any{"": map[string]any{"length": 100}},
		},
	}
	b, err := bencode.EncodeBytes(info)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A hybrid torrent carries both the v1 fields and the BEP 52 ones. Both info
// hashes are computed over the same (complete) info dictionary.
func TestHybridInfoHashes(t *testing.T) {
	b := hybridInfoBytes(t)
	info, err := NewInfo(b, true, true)
	if err != nil {
		t.Fatalf("NewInfo: %v", err)
	}
	if info.MetaVersion != 2 || !info.HasV2 {
		t.Fatalf("MetaVersion=%d HasV2=%v, want 2/true", info.MetaVersion, info.HasV2)
	}
	wantV1 := sha1.Sum(b)
	if info.Hash != wantV1 {
		t.Errorf("v1 hash = %x, want %x", info.Hash, wantV1)
	}
	wantV2 := sha256.Sum256(b)
	if info.V2Hash != wantV2 {
		t.Errorf("v2 hash = %x, want %x", info.V2Hash, wantV2)
	}
	// A v1-only torrent has no v2 hash.
	plain := map[string]any{"name": "v1", "piece length": 16384, "pieces": make([]byte, sha1.Size), "length": 10}
	pb, _ := bencode.EncodeBytes(plain)
	pinfo, err := NewInfo(pb, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if pinfo.HasV2 || pinfo.V2Hash != ([32]byte{}) {
		t.Errorf("v1 torrent has v2 data: HasV2=%v", pinfo.HasV2)
	}
}

func TestV2OnlyInfoRejected(t *testing.T) {
	info := map[string]any{
		"name":         "v2only",
		"piece length": 16384,
		"meta version": 2,
		"file tree":    map[string]any{"v2only": map[string]any{"": map[string]any{"length": 10}}},
	}
	b, err := bencode.EncodeBytes(info)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewInfo(b, true, true); !errors.Is(err, ErrV2Only) {
		t.Fatalf("err = %v, want ErrV2Only", err)
	}
}

func TestUnknownMetaVersionRejected(t *testing.T) {
	info := map[string]any{
		"name":         "future",
		"piece length": 16384,
		"pieces":       make([]byte, sha1.Size),
		"length":       10,
		"meta version": 3,
	}
	b, _ := bencode.EncodeBytes(info)
	if _, err := NewInfo(b, true, true); !errors.Is(err, ErrUnknownMetaVersion) {
		t.Fatalf("err = %v, want ErrUnknownMetaVersion", err)
	}
}

func TestPieceLayersParsed(t *testing.T) {
	info := hybridInfoBytes(t)
	root := string(make([]byte, net32)) // a 32-byte merkle root key
	layer := make([]byte, net32)        // one hash in the layer
	torrent := struct {
		Info        bencode.RawMessage `bencode:"info"`
		PieceLayers map[string][]byte  `bencode:"piece layers"`
	}{Info: info, PieceLayers: map[string][]byte{root: layer}}
	tb, err := bencode.EncodeBytes(torrent)
	if err != nil {
		t.Fatal(err)
	}
	mi, err := New(bytes.NewReader(tb))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if len(mi.PieceLayers) != 1 {
		t.Fatalf("piece layers = %d, want 1", len(mi.PieceLayers))
	}
	if got := mi.PieceLayers[root]; !bytes.Equal(got, layer) {
		t.Errorf("layer value = %x, want %x", got, layer)
	}
}

func TestPieceLayersRoundTrip(t *testing.T) {
	m := map[string][]byte{"root": {1, 2, 3, 4}}
	b, err := EncodePieceLayers(m)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if len(b) == 0 {
		t.Fatal("encode returned empty")
	}
	got, err := DecodePieceLayers(b)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != 1 || !bytes.Equal(got["root"], []byte{1, 2, 3, 4}) {
		t.Fatalf("round-trip = %v", got)
	}
}

const net32 = 32

func TestV2FilePathTraversalRejected(t *testing.T) {
	info := map[string]any{
		"name":         "t",
		"piece length": 16384,
		"meta version": 2,
		"file tree": map[string]any{
			"..": map[string]any{"evil": map[string]any{"": map[string]any{"length": 10}}},
		},
	}
	raw, err := bencode.EncodeBytes(info)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewV2Info(raw); err == nil {
		t.Fatal("a .. component in the v2 file tree must be rejected")
	}
}

func TestV2PerFilePieces(t *testing.T) {
	block := merkle.BlockSize
	pieceLength := 2 * block
	dataA := bytes.Repeat([]byte{0xA1}, 5*block)
	dataB := bytes.Repeat([]byte{0xB2}, 3*block)
	leavesA := merkle.LeafHashes(dataA)
	rootA := merkle.Root(leavesA)
	layerA := merkle.PieceLayer(leavesA, pieceLength)
	leavesB := merkle.LeafHashes(dataB)
	rootB := merkle.Root(leavesB)
	layerB := merkle.PieceLayer(leavesB, pieceLength)

	info := map[string]any{
		"name":         "v2set",
		"piece length": pieceLength,
		"meta version": 2,
		"file tree": map[string]any{
			"a.bin": map[string]any{"": map[string]any{"length": len(dataA), "pieces root": rootA[:]}},
			"b.bin": map[string]any{"": map[string]any{"length": len(dataB), "pieces root": rootB[:]}},
		},
	}
	raw, err := bencode.EncodeBytes(info)
	if err != nil {
		t.Fatal(err)
	}
	i, err := NewV2Info(raw)
	if err != nil {
		t.Fatalf("NewV2Info: %v", err)
	}
	if !i.V2 || i.NumPieces != 5 {
		t.Fatalf("V2=%v NumPieces=%d, want true/5", i.V2, i.NumPieces)
	}
	if len(i.Files) != 2 || i.Files[0].Length != int64(len(dataA)) || i.Files[1].Length != int64(len(dataB)) {
		t.Fatalf("files = %+v", i.Files)
	}
	concat := func(l [][32]byte) []byte {
		var b []byte
		for _, h := range l {
			b = append(b, h[:]...)
		}
		return b
	}
	layers := map[string][]byte{string(rootA[:]): concat(layerA), string(rootB[:]): concat(layerB)}
	if err := i.AttachV2Pieces(layers); err != nil {
		t.Fatalf("AttachV2Pieces: %v", err)
	}
	// Pieces are file by file: a.bin's 3 pieces, then b.bin's 2.
	if !bytes.Equal(i.PieceHash(3), concat(layerB)[:32]) {
		t.Fatalf("piece 3 = %x, want the first b.bin piece", i.PieceHash(3))
	}
}

func TestParseFileTree(t *testing.T) {
	tree := map[string]any{
		"a.txt": map[string]any{"": map[string]any{"length": 100}},
		"dir": map[string]any{
			"b.bin": map[string]any{"": map[string]any{"length": 200}},
			"c.bin": map[string]any{"": map[string]any{"length": 50}},
		},
	}
	raw, err := bencode.EncodeBytes(tree)
	if err != nil {
		t.Fatal(err)
	}
	files, err := ParseFileTree(raw)
	if err != nil {
		t.Fatalf("ParseFileTree: %v", err)
	}
	want := []struct {
		path   string
		length int64
	}{{"a.txt", 100}, {"dir/b.bin", 200}, {"dir/c.bin", 50}}
	if len(files) != len(want) {
		t.Fatalf("got %d files, want %d", len(files), len(want))
	}
	for i, w := range want {
		if files[i].Path != w.path || files[i].Length != w.length {
			t.Errorf("file %d = %q/%d, want %q/%d", i, files[i].Path, files[i].Length, w.path, w.length)
		}
	}
}

func TestParseFileTreePiecesRoot(t *testing.T) {
	root := make([]byte, net32)
	for i := range root {
		root[i] = byte(i)
	}
	tree := map[string]any{"f": map[string]any{"": map[string]any{"length": 5, "pieces root": root}}}
	raw, _ := bencode.EncodeBytes(tree)
	files, err := ParseFileTree(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || !files[0].HasRoot {
		t.Fatalf("expected one file with a pieces root, got %+v", files)
	}
	if files[0].PiecesRoot[net32-1] != net32-1 {
		t.Errorf("pieces root = %x", files[0].PiecesRoot)
	}
}

func TestNewV2InfoOnly(t *testing.T) {
	info := map[string]any{
		"name":         "v2only",
		"piece length": 16384,
		"meta version": 2,
		"file tree": map[string]any{
			"v2only": map[string]any{"": map[string]any{"length": 10}},
		},
	}
	raw, _ := bencode.EncodeBytes(info)
	i, err := NewV2Info(raw)
	if err != nil {
		t.Fatalf("NewV2Info: %v", err)
	}
	if i.MetaVersion != 2 || !i.HasV2 || i.NumPieces != 1 {
		t.Fatalf("MetaVersion=%d HasV2=%v NumPieces=%d", i.MetaVersion, i.HasV2, i.NumPieces)
	}
	if len(i.V2Files) != 1 || i.V2Files[0].Path != "v2only" || i.V2Files[0].Length != 10 {
		t.Fatalf("V2Files = %+v", i.V2Files)
	}
	if i.V2Hash != sha256.Sum256(raw) {
		t.Errorf("v2 hash mismatch")
	}
	if i.Length != 10 {
		t.Errorf("length = %d, want 10", i.Length)
	}
}

func TestVerifyPieceLayers(t *testing.T) {
	block := merkle.BlockSize
	pieceLength := 2 * block
	data := make([]byte, 5*block) // 5 blocks: last layer group is partial
	for i := range data {
		data[i] = byte(i*7 + 1)
	}
	leaves := merkle.LeafHashes(data)
	root := merkle.Root(leaves)
	layer := merkle.PieceLayer(leaves, pieceLength)
	if len(layer) != 3 { // ceil(5 / 2)
		t.Fatalf("piece layer has %d hashes, want 3", len(layer))
	}
	layerBytes := make([]byte, 0, len(layer)*merkle.HashSize)
	for _, h := range layer {
		layerBytes = append(layerBytes, h[:]...)
	}
	files := []V2File{{Path: "f.bin", Length: int64(len(data)), PiecesRoot: root, HasRoot: true}}
	key := string(root[:])

	if err := VerifyPieceLayers(files, pieceLength, map[string][]byte{key: layerBytes}); err != nil {
		t.Fatalf("valid piece layer rejected: %v", err)
	}
	// A corrupted hash must not match the pieces root.
	corrupt := append([]byte{}, layerBytes...)
	corrupt[0] ^= 0xff
	if err := VerifyPieceLayers(files, pieceLength, map[string][]byte{key: corrupt}); err == nil {
		t.Fatal("corrupted piece layer accepted")
	}
	// The wrong number of hashes is rejected.
	if err := VerifyPieceLayers(files, pieceLength, map[string][]byte{key: layerBytes[:merkle.HashSize]}); err == nil {
		t.Fatal("short piece layer accepted")
	}
	// A missing entry is rejected.
	if err := VerifyPieceLayers(files, pieceLength, nil); err == nil {
		t.Fatal("missing piece layer accepted")
	}
}

func concatHashes(l [][32]byte) []byte {
	var b []byte
	for _, h := range l {
		b = append(b, h[:]...)
	}
	return b
}

// TestV2NumPiecesProperty checks the per-file piece count over many sizes and
// piece lengths (a property test, not a single example).
func TestV2NumPiecesProperty(t *testing.T) {
	block := merkle.BlockSize
	for _, pieceLen := range []int{block, 2 * block, 4 * block} {
		for _, sizes := range [][]int{{0, 1, block - 1}, {block, block + 1, 3 * block}, {5 * block, 2 * block}} {
			tree := map[string]any{}
			var want uint32
			for i, sz := range sizes {
				data := bytes.Repeat([]byte{byte(i + 1)}, sz)
				root := merkle.Root(merkle.LeafHashes(data))
				name := "f" + string(rune('0'+i)) + ".bin"
				tree[name] = map[string]any{"": map[string]any{"length": sz, "pieces root": root[:]}}
				if sz > 0 {
					want += uint32((sz + pieceLen - 1) / pieceLen)
				}
			}
			info := map[string]any{"name": "p", "piece length": pieceLen, "meta version": 2, "file tree": tree}
			raw, err := bencode.EncodeBytes(info)
			if err != nil {
				t.Fatal(err)
			}
			got, err := NewV2Info(raw)
			if err != nil {
				t.Fatalf("pieceLen=%d sizes=%v: %v", pieceLen, sizes, err)
			}
			if got.NumPieces != want {
				t.Fatalf("pieceLen=%d sizes=%v: NumPieces=%d want %d", pieceLen, sizes, got.NumPieces, want)
			}
			if len(got.Files) != len(sizes) {
				t.Fatalf("pieceLen=%d sizes=%v: files=%d want %d", pieceLen, sizes, len(got.Files), len(sizes))
			}
		}
	}
}

// TestV2ExportRoundTrip checks that a v2 torrent survives export and re-parse
// (the piece layers and the info hash must be preserved).
func TestV2ExportRoundTrip(t *testing.T) {
	block := merkle.BlockSize
	data := bytes.Repeat([]byte{0x33}, 3*block)
	leaves := merkle.LeafHashes(data)
	root := merkle.Root(leaves)
	layer := merkle.PieceLayer(leaves, 2*block)
	infoBytes, err := bencode.EncodeBytes(map[string]any{
		"name": "x", "piece length": 2 * block, "meta version": 2,
		"file tree": map[string]any{"x": map[string]any{"": map[string]any{"length": len(data), "pieces root": root[:]}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	top, err := bencode.EncodeBytes(struct {
		Info bencode.RawMessage `bencode:"info"`
		PL   map[string][]byte  `bencode:"piece layers"`
	}{infoBytes, map[string][]byte{string(root[:]): concatHashes(layer)}})
	if err != nil {
		t.Fatal(err)
	}
	mi, err := New(bytes.NewReader(top))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := NewBytesWithLayers(mi.Info.Bytes, nil, nil, mi.PieceLayers, "")
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	mi2, err := New(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("re-parse: %v", err)
	}
	if mi2.Info.V2Hash != mi.Info.V2Hash {
		t.Fatal("v2 info hash changed on export")
	}
	if len(mi2.PieceLayers) != 1 {
		t.Fatalf("piece layers lost on export: %d", len(mi2.PieceLayers))
	}
}

// v2 file tree with two files sharing a pieces root; the caller chooses their
// sizes (identical sizes are the legitimate duplicated-file case).
func v2SharedRootInfo(t *testing.T, lenA, lenB int64, hybrid bool) []byte {
	t.Helper()
	root := string(bytes.Repeat([]byte{0xab}, 32))
	tree := map[string]any{
		"shared": map[string]any{
			"a": map[string]any{"": map[string]any{"length": lenA, "pieces root": root}},
			"b": map[string]any{"": map[string]any{"length": lenB, "pieces root": root}},
		},
	}
	info := map[string]any{
		"name":         "shared",
		"piece length": 16384,
		"meta version": 2,
		"file tree":    tree,
	}
	if hybrid {
		info["pieces"] = make([]byte, sha1.Size)
		info["files"] = []map[string]any{
			{"length": lenA, "path": []string{"a"}},
			{"length": lenB, "path": []string{"b"}},
		}
	}
	b, err := bencode.EncodeBytes(info)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A pieces root is the root of a file's merkle tree and depends on the file
// length: two files of different sizes cannot share one. libtorrent refuses
// such torrents and so do we, in v2-only and hybrid alike.
func TestV2SharedPiecesRootDifferentLengthRejected(t *testing.T) {
	for _, hybrid := range []bool{false, true} {
		b := v2SharedRootInfo(t, 100, 200, hybrid)
		var err error
		if hybrid {
			_, err = NewInfo(b, true, true)
		} else {
			_, err = NewV2Info(b)
		}
		if err == nil || !strings.Contains(err.Error(), "share a pieces root") {
			t.Errorf("hybrid=%v: err = %v, want shared pieces root refusal", hybrid, err)
		}
	}
}

// Two files of the same size may share a pieces root: they are identical
// copies, which v2 torrents legitimately carry.
func TestV2SharedPiecesRootSameLengthAllowed(t *testing.T) {
	b := v2SharedRootInfo(t, 100, 100, false)
	info, err := NewV2Info(b)
	if err != nil {
		t.Fatalf("NewV2Info: %v", err)
	}
	if len(info.V2Files) != 2 {
		t.Fatalf("V2Files = %d, want 2", len(info.V2Files))
	}
}

// TestV2PieceLengthMustBeAPowerOfTwo: BEP 52 wants a power of two of at least
// 16 KiB; any other size was accepted and no piece could ever be verified.
func TestV2PieceLengthMustBeAPowerOfTwo(t *testing.T) {
	for length, valid := range map[int]bool{8192: false, 16384: true, 49152: false, 65536: true} {
		b, err := bencode.EncodeBytes(map[string]any{
			"name": "x", "piece length": length, "meta version": 2,
			"file tree": map[string]any{
				"x": map[string]any{"": map[string]any{"length": 100, "pieces root": string(make([]byte, merkle.HashSize))}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := NewV2Info(b); (err == nil) != valid {
			t.Errorf("piece length %d: error %v, want valid = %v", length, err, valid)
		}
	}
}
