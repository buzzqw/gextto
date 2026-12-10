package torrent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/allocator"
	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
	"github.com/buzzqw/gextto/internal/gxcore/internal/filesection"
	"github.com/buzzqw/gextto/internal/gxcore/internal/logger"
	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piece"
	"github.com/buzzqw/gextto/internal/gxcore/internal/storage"
)

// rootStorage is the smallest storage.Storage for the storage-gone tests: only
// RootDir and Open are meaningful.
type rootStorage struct{ root string }

func (s rootStorage) RootDir() string { return s.root }

func (s rootStorage) Open(string, int64) (storage.File, bool, error) {
	return nil, false, os.ErrNotExist
}

// newStorageGoneTorrent builds a torrent that claims one piece and expects one
// file called data.bin under root.
func newStorageGoneTorrent(t *testing.T, root string, claimed bool) *torrent {
	t.Helper()
	tr := &torrent{storage: rootStorage{root: root}}
	tr.infoPtr.Store(&metainfo.Info{Files: []metainfo.File{{Path: "data.bin", Length: 4}}})
	tr.bitfield = bitfield.New(1)
	if claimed {
		tr.bitfield.Set(0)
	}
	return tr
}

// TestStorageGoneOnlyWhenDataIsClaimedAndAbsent locks the rule that decides
// between holding a torrent and stopping it with the error: a delay on a pulled
// drive is held, while a fresh download (nothing claimed) or a folder that
// still has the data is not.
func TestStorageGoneOnlyWhenDataIsClaimedAndAbsent(t *testing.T) {
	root := t.TempDir()
	claimed := newStorageGoneTorrent(t, root, true)
	if !claimed.storageGone() {
		t.Fatal("a torrent claiming data whose file is absent must read as gone")
	}
	if err := os.WriteFile(filepath.Join(root, "data.bin"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if claimed.storageGone() {
		t.Fatal("a torrent whose file is on disk must not read as gone")
	}
	fresh := newStorageGoneTorrent(t, t.TempDir(), false)
	if fresh.storageGone() {
		t.Fatal("a fresh download with nothing claimed is never gone")
	}
}

// TestHoldForStorageArmsAndClearsTheRetry covers the wait itself: holding
// returns true and arms a look, clearing forgets both.
func TestHoldForStorageArmsAndClearsTheRetry(t *testing.T) {
	root := t.TempDir()
	tr := newStorageGoneTorrent(t, root, true)
	tr.log = logger.New("storage test")
	if !tr.holdForStorage(os.ErrNotExist) {
		t.Fatal("a gone storage must be held")
	}
	if !tr.storageHeld {
		t.Fatal("the hold was not recorded")
	}
	if tr.storageRetryTimer == nil {
		t.Fatal("no retry was armed")
	}
	tr.clearStorageHold()
	if tr.storageHeld || tr.storageRetryTimer != nil || tr.stopQuietly {
		t.Fatal("clearing the hold left state behind")
	}
	// The files are back: the next look finds them and the hold ends.
	if err := os.WriteFile(filepath.Join(root, "data.bin"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tr.storageGone() {
		t.Fatal("the storage still reads as gone with the file back")
	}
}

// TestHoldForStorageLeavesRealErrorsAlone: when the data is still on disk the
// allocation failure is an ordinary error and the torrent stops as before.
func TestHoldForStorageLeavesRealErrorsAlone(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "data.bin"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	tr := newStorageGoneTorrent(t, root, true)
	if tr.holdForStorage(os.ErrPermission) {
		t.Fatal("an error with the data on disk must not be held")
	}
	if tr.storageHeld || tr.storageRetryTimer != nil {
		t.Fatal("a non-held failure armed a retry")
	}
}

// TestRetryStorageWaitsWhileStillGone: a look that finds nothing rearms instead
// of starting the torrent on a mount point with no data.
func TestRetryStorageWaitsWhileStillGone(t *testing.T) {
	tr := newStorageGoneTorrent(t, t.TempDir(), true)
	tr.log = logger.New("storage test")
	tr.storageHeld = true
	tr.retryStorage()
	if !tr.storageHeld {
		t.Fatal("the hold ended while the storage was still gone")
	}
	if tr.storageRetryTimer == nil {
		t.Fatal("the look was not rescheduled")
	}
	tr.clearStorageHold()
}

// TestRetryStorageIgnoresATorrentThatIsNotHeld: an ordinary stopped torrent is
// never restarted by the retry.
func TestRetryStorageIgnoresATorrentThatIsNotHeld(t *testing.T) {
	tr := newStorageGoneTorrent(t, t.TempDir(), true)
	tr.retryStorage()
	if tr.storageRetryTimer != nil {
		t.Fatal("a torrent that is not held armed a retry")
	}
}

// TestStartHoldsInsteadOfAllocatingOnAGoneStorage covers the start path: a
// torrent that claims data which is no longer on disk must not allocate, or it
// would create the files empty on whatever is mounted at the path and download
// everything again; once the files are back the same start allocates them.
func TestStartHoldsInsteadOfAllocatingOnAGoneStorage(t *testing.T) {
	root := t.TempDir()
	file := newLifecycleWriteFile()
	tr := newStopLifecycleTorrent(t, file, lifecyclePiece(file, []byte("payload")))
	tr.id = "storage-hold"
	tr.log = logger.New("storage test")
	tr.storage = rootStorage{root: root}
	tr.infoPtr.Store(&metainfo.Info{Files: []metainfo.File{{Path: "data.bin", Length: 7}}})
	tr.bitfield = bitfield.New(1)
	tr.bitfield.Set(0)
	// A stopped torrent has no pieces and files, and no error channel: the
	// start rebuilds them.
	tr.pieces = nil
	tr.files = nil
	tr.errC = nil
	t.Cleanup(tr.clearStorageHold)

	tr.start()
	if _, err := os.Stat(filepath.Join(root, "data.bin")); err == nil {
		t.Fatal("start created the file on a storage that has gone")
	}
	if !tr.storageHeld {
		t.Fatal("the torrent was not held")
	}

	// The run loop lands the stop and closes the error channel; without a loop
	// the test does those two steps by hand.
	select {
	case <-tr.announcersStoppedC:
		tr.handleStopped()
	case <-time.After(2 * time.Second):
		t.Fatal("the stop never completed")
	}

	// The files are back: the same start reaches the allocator.
	if err := os.WriteFile(filepath.Join(root, "data.bin"), []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	tr.start()
	if tr.storageHeld {
		t.Fatal("a torrent whose files are back stayed held")
	}
	if tr.allocator == nil {
		t.Fatal("the torrent did not reach the allocator with its files back")
	}
	tr.stopAllocator()
}

// pieceOf builds one piece from the files it spans, in order: only the names
// matter to the rule under test.
func pieceOf(index uint32, names ...string) piece.Piece {
	p := piece.Piece{Index: index}
	for _, name := range names {
		p.Data = append(p.Data, filesection.FileSection{Name: name, Length: 1})
	}
	return p
}

// TestMissingPiecesMarksOnlyWhatTouchesAMissingFile locks the rule that lets a
// torrent skip a whole-file check: the pieces a vanished file held are lost,
// the ones that stay inside the files still on disk are not.
func TestMissingPiecesMarksOnlyWhatTouchesAMissingFile(t *testing.T) {
	files := []allocator.File{
		{Name: "first.bin"},
		{Name: "second.bin", Missing: true},
	}
	// One piece per file.
	lost := missingPieces([]piece.Piece{
		pieceOf(0, "first.bin"),
		pieceOf(1, "second.bin"),
	}, files)
	if len(lost) != 1 || !lost[1] {
		t.Fatalf("lost = %v, want only piece 1", lost)
	}
	// One piece spans both files: the whole piece is lost.
	lost = missingPieces([]piece.Piece{pieceOf(0, "first.bin", "second.bin")}, files)
	if len(lost) != 1 || !lost[0] {
		t.Fatalf("straddling piece: lost = %v, want only piece 0", lost)
	}
	// Nothing missing: nothing is lost.
	lost = missingPieces([]piece.Piece{pieceOf(0, "first.bin"), pieceOf(1, "second.bin")}, []allocator.File{
		{Name: "first.bin"},
		{Name: "second.bin"},
	})
	if len(lost) != 0 {
		t.Fatalf("nothing missing: lost = %v, want none", lost)
	}
}

// TestResumeWithoutLostPiecesKeepsTheRest: the resume bitfield handed to the
// check keeps every piece the files on disk prove and clears only the lost
// ones, reporting how many it cleared.
func TestResumeWithoutLostPiecesKeepsTheRest(t *testing.T) {
	lost := map[uint32]bool{1: true}
	complete := bitfield.New(2)
	complete.Set(0)
	complete.Set(1)
	resume, dropped := resumeWithoutLostPieces(complete.Bytes(), 2, lost)
	if dropped != 1 {
		t.Fatalf("dropped = %d, want 1", dropped)
	}
	got, err := bitfield.NewBytes(resume, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Test(0) || got.Test(1) {
		t.Fatalf("resume = %v, want piece 0 kept and piece 1 cleared", got.Bytes())
	}
	// The caller's bitfield is not touched.
	if !complete.Test(1) {
		t.Fatal("resumeWithoutLostPieces modified the caller's bitfield")
	}
}

// TestStorageMovedOnlyWhenTheFilesystemChanges locks the check behind "a mount
// removed while the torrent runs": the same folder, the same device, no stop;
// another device, a stop. A torrent that never recorded a device is never
// stopped by it.
func TestStorageMovedOnlyWhenTheFilesystemChanges(t *testing.T) {
	root := t.TempDir()
	tr := &torrent{storage: rootStorage{root: root}}
	tr.rememberStorageDevice()
	if !tr.storageDevOK {
		t.Skip("this platform reports no filesystem identity")
	}
	if tr.storageMoved() {
		t.Fatal("a folder that did not move is reported as moved")
	}
	tr.storageDev++
	if !tr.storageMoved() {
		t.Fatal("a folder now on another filesystem is not reported as moved")
	}
	fresh := &torrent{storage: rootStorage{root: root}}
	if fresh.storageMoved() {
		t.Fatal("a torrent with no recorded device must not stop for this")
	}
}
