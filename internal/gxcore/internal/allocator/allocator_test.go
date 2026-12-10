package allocator

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
	"github.com/buzzqw/gextto/internal/gxcore/internal/storage/filestorage"
)

// TestMissingIsSetOnlyForAFileThatWasNotOnDisk locks what the torrent relies on
// to skip a whole-torrent check: a wanted file that was not there is reported
// missing, a file that was there is not, and a padding file never is.
func TestMissingIsSetOnlyForAFileThatWasNotOnDisk(t *testing.T) {
	dir := t.TempDir()
	sto, err := filestorage.New(dir, 0o600)
	if err != nil {
		t.Fatalf("filestorage.New: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "present.bin"), bytes.Repeat([]byte{7}, 4), 0o600); err != nil {
		t.Fatal(err)
	}
	info := &metainfo.Info{
		PieceLength: 4,
		Length:      14,
		NumPieces:   4,
		Files: []metainfo.File{
			{Path: "present.bin", Length: 4},
			{Path: "gone.bin", Length: 8},
			{Path: "pad", Length: 2, Padding: true},
		},
	}

	a := New()
	progressC := make(chan Progress, 16)
	resultC := make(chan *Allocator, 1)
	go a.Run(info, sto, progressC, resultC)
	got := <-resultC
	if got.Error != nil {
		t.Fatalf("allocation error: %v", got.Error)
	}
	if got.Files[0].Missing {
		t.Error("a file that was on disk is reported missing")
	}
	if !got.Files[1].Missing {
		t.Error("a file that was not on disk is not reported missing")
	}
	if got.Files[2].Missing {
		t.Error("a padding file is reported missing")
	}
	if !got.HasExisting || !got.HasMissing {
		t.Errorf("HasExisting = %v, HasMissing = %v, want true and true", got.HasExisting, got.HasMissing)
	}
}
