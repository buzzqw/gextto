package torrent

import (
	"crypto/rand"
	"crypto/sha1"
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/internal/allocator"
	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
	"github.com/buzzqw/gextto/internal/gxcore/internal/storage/filestorage"
	"github.com/buzzqw/gextto/internal/gxcore/internal/verifier"
	"github.com/zeebo/bencode"
)

// testMultiFileInfo builds the info dict of a torrent holding the given files,
// in order, hashed over their concatenation. It exists because the single-file
// helper cannot express the case at hand: one file of a torrent gone.
func testMultiFileInfo(t testing.TB, names []string, parts [][]byte, pieceLength int) *metainfo.Info {
	t.Helper()
	var content []byte
	for _, part := range parts {
		content = append(content, part...)
	}
	var pieces []byte
	for off := 0; off < len(content); off += pieceLength {
		end := min(off+pieceLength, len(content))
		sum := sha1.Sum(content[off:end])
		pieces = append(pieces, sum[:]...)
	}
	type fileEntry struct {
		Length int64    `bencode:"length"`
		Path   []string `bencode:"path"`
	}
	info := struct {
		Name        string      `bencode:"name"`
		PieceLength int         `bencode:"piece length"`
		Pieces      []byte      `bencode:"pieces"`
		Files       []fileEntry `bencode:"files"`
	}{Name: "pack", PieceLength: pieceLength, Pieces: pieces}
	for i, name := range names {
		info.Files = append(info.Files, fileEntry{Length: int64(len(parts[i])), Path: []string{name}})
	}
	raw, err := bencode.EncodeBytes(info)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := metainfo.NewInfo(raw, true, true)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// TestMissingFileKeepsThePiecesOfTheFilesThatAreThere locks the rule that one
// vanished file costs only its own pieces. The torrent reloads a resume
// bitfield claiming two pieces, the second file is not on disk, and the first
// file holds wrong bytes: a whole-torrent check would read it and clear its
// piece, while the torrent keeps it and downloads again only the piece of the
// file that is gone.
func TestMissingFileKeepsThePiecesOfTheFilesThatAreThere(t *testing.T) {
	const pieceLength = 16384
	partA := make([]byte, pieceLength)
	partB := make([]byte, pieceLength)
	if _, err := rand.Read(partA); err != nil {
		t.Fatal(err)
	}
	if _, err := rand.Read(partB); err != nil {
		t.Fatal(err)
	}
	info := testMultiFileInfo(t, []string{"a.bin", "b.bin"}, [][]byte{partA, partB}, pieceLength)

	// 0o755: the multi-file layout puts the files inside the torrent's own
	// folder, which the storage creates with the mode's directory bits.
	sto, err := filestorage.New(t.TempDir(), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	files := make([]allocator.File, len(info.Files))
	for i, f := range info.Files {
		file, _, err := sto.Open(f.Path, f.Length)
		if err != nil {
			t.Fatal(err)
		}
		files[i] = allocator.File{Storage: file, Name: f.Path, Padding: f.Padding}
	}
	// a.bin does not hold what the torrent says: only a resume-driven check
	// would keep its piece without reading it.
	if _, err := files[0].Storage.WriteAt(make([]byte, pieceLength), 0); err != nil {
		t.Fatal(err)
	}
	// b.bin was not on disk when the torrent started: the allocator created it
	// empty and reported it missing.
	files[1].Missing = true

	tr := &torrent{id: "missing-file"}
	tr.setInfo(info)
	tr.bitfield = bitfield.New(info.NumPieces)
	tr.bitfield.Set(0)
	tr.bitfield.Set(1)
	tr.session = &Session{}
	tr.verifierProgressC = make(chan verifier.Progress)
	tr.verifierResultC = make(chan *verifier.Verifier)

	al := &allocator.Allocator{Files: files, HasExisting: true, HasMissing: true}
	tr.allocator = al
	tr.handleAllocationDone(al)
	if tr.verifier == nil {
		t.Fatal("the missing-file path did not start a verifier")
	}
	ve := awaitVerifier(t, tr)

	if !ve.Bitfield.Test(0) {
		t.Error("the piece of the file that is on disk was checked again and lost")
	}
	if ve.Bitfield.Test(1) {
		t.Error("the piece of the file that is gone stayed verified")
	}
}
