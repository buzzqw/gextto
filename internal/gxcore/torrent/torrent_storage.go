package torrent

// torrent_storage.go: a torrent whose storage has gone (a USB disk pulled, a
// network share not mounted, a drive letter that is not ready yet) is held
// instead of being stopped for good: the pieces it already has stay in the
// resume data, the run loop looks for the storage again every
// storageRetryDelay, and when it comes back the torrent restarts and finds its
// files without hashing them again.

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/allocator"
	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piece"
)

// storageRetryDelay is how long a torrent whose files are not on disk waits
// before looking again: long enough not to hammer a sleeping disk or a missing
// mount, short enough that a mounted share is picked up while the person is
// still looking at the screen.
const storageRetryDelay = 30 * time.Second

// storageGone reports whether the data this torrent claims to hold is not on
// disk at all: the drive is gone or the share is not mounted. Only then is a
// failed allocation held for a retry, because allocating would create the
// folders on whatever filesystem sits at the mount point and download
// everything again. A torrent that claims nothing (a fresh download) is never
// held: there, missing files are simply files still to download.
func (t *torrent) storageGone() bool {
	info := t.info()
	if info == nil || t.storage == nil {
		return false
	}
	t.mBitfield.Lock()
	bf := t.bitfield
	t.mBitfield.Unlock()
	if bf == nil || bf.Count() == 0 {
		return false
	}
	root := t.storage.RootDir()
	for _, f := range info.Files {
		if f.Padding {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(f.Path))); err == nil {
			return false
		}
	}
	return true
}

// holdForStorage keeps a torrent whose storage has gone: it stops as usual, but
// the wait is remembered and the run loop looks for the storage again. cause is
// the allocation error, nil when the check ran before the allocation. It
// reports false when the files are still on disk, so the caller goes on (or
// stops with the error as before: an unwritable folder, a broken mapping).
func (t *torrent) holdForStorage(err error) bool {
	if !t.storageGone() {
		return false
	}
	// The person is told once: every further attempt that fails the same way
	// stays quiet, or a pulled disk with many torrents would fill the log and
	// the history.
	quiet := t.storageHeld
	t.storageHeld = true
	t.stopQuietly = quiet
	t.scheduleStorageRetry()
	if !quiet {
		t.log.Infof("The files are not on disk: waiting for the drive, the share or the folder to come back.")
	}
	t.stop(filesMissingError{err})
	return true
}

// filesMissingError is the error a held torrent carries: it says what is wrong
// in the words the interface shows. The cause is nil when the check ran before
// the allocation, so there is no operating-system error to report.
type filesMissingError struct{ err error }

func (e filesMissingError) Error() string {
	if e.err == nil {
		return "files missing: the drive, the share or the folder is not available"
	}
	return "files missing: the drive, the share or the folder is not available (" + e.err.Error() + ")"
}

func (e filesMissingError) Unwrap() error { return e.err }

// scheduleStorageRetry arms the next look for the storage. Run loop only.
func (t *torrent) scheduleStorageRetry() {
	if t.storageRetryTimer != nil {
		t.storageRetryTimer.Stop()
	}
	t.storageRetryTimer = time.AfterFunc(storageRetryDelay, func() {
		select {
		case t.storageRetryC <- struct{}{}:
		default: // a look is already waiting to be served
		}
	})
}

// clearStorageHold forgets a wait for the storage: the files are back, or the
// person stopped the torrent and does not want it restarted.
func (t *torrent) clearStorageHold() {
	t.storageHeld = false
	t.stopQuietly = false
	if t.storageRetryTimer != nil {
		t.storageRetryTimer.Stop()
		t.storageRetryTimer = nil
	}
}

// rememberStorageDevice records the filesystem the save folder is on, once the
// files are open. Run loop only.
func (t *torrent) rememberStorageDevice() {
	if t.storage == nil {
		t.storageDev, t.storageDevOK = 0, false
		return
	}
	t.storageDev, t.storageDevOK = storageDevice(t.storage.RootDir())
}

// storageMoved reports whether the save folder is now on another filesystem
// than the one the torrent started on: a mount was removed (the folder of an
// unmounted mount point is still there, on the disk underneath, and new files
// would land there) or replaced by another drive.
func (t *torrent) storageMoved() bool {
	if !t.storageDevOK || t.storage == nil {
		return false
	}
	now, ok := storageDevice(t.storage.RootDir())
	return ok && now != t.storageDev
}

// holdIfStorageMoved stops the torrent instead of writing to the disk under an
// unmounted mount point. It keeps the pieces, looks for the storage again like
// any other hold, and says what happened. Run loop only; reports whether it
// took the torrent.
func (t *torrent) holdIfStorageMoved() bool {
	if !t.storageMoved() {
		return false
	}
	if !t.storageHeld {
		t.storageHeld = true
		t.stopQuietly = false
		t.scheduleStorageRetry()
		t.log.Infof("The folder that holds the files is now on another disk (a mount was removed or replaced): waiting for it to come back.")
	}
	t.stop(filesMissingError{errors.New("the drive is not mounted any more")})
	return true
}

// retryStorage starts a held torrent again once its storage is back, and looks
// again later while it is still gone. Run loop only.
func (t *torrent) retryStorage() {
	if !t.storageHeld {
		return
	}
	if t.status() != Stopped {
		// The stop or the start before it is still unwinding: look again.
		t.scheduleStorageRetry()
		return
	}
	if t.storageGone() {
		t.scheduleStorageRetry()
		return
	}
	t.clearStorageHold()
	t.log.Infof("The files are back: the download continues.")
	t.start()
}

// missingPieces marks every piece that touches a file the allocator did not
// find on disk. The file was just created empty, so those pieces cannot be
// complete: no read can prove them, and they have to be downloaded again.
// Padding files are skipped (they hold no data) and so is a file that is not
// in the list.
func missingPieces(pieces []piece.Piece, files []allocator.File) map[uint32]bool {
	var missingNames map[string]struct{}
	for _, f := range files {
		if f.Missing {
			if missingNames == nil {
				missingNames = make(map[string]struct{})
			}
			missingNames[f.Name] = struct{}{}
		}
	}
	if missingNames == nil {
		return nil
	}
	lost := make(map[uint32]bool)
	for i := range pieces {
		for _, sec := range pieces[i].Data {
			if sec.Padding {
				continue
			}
			if _, ok := missingNames[sec.Name]; ok {
				lost[pieces[i].Index] = true
				break
			}
		}
	}
	return lost
}

// resumeWithoutLostPieces copies a resume bitfield and clears the pieces in
// lost, so a check starts from what the files still on disk prove. It returns
// the copy and how many pieces it cleared, or nil when there is nothing to
// copy (a bitfield of the wrong length, which only a bug can produce).
func resumeWithoutLostPieces(bits []byte, numPieces uint32, lost map[uint32]bool) ([]byte, int) {
	copied := append([]byte(nil), bits...)
	bf, err := bitfield.NewBytes(copied, numPieces)
	if err != nil {
		return nil, 0
	}
	dropped := 0
	for i := range lost {
		if i < numPieces && bf.Test(i) {
			bf.Clear(i)
			dropped++
		}
	}
	return bf.Bytes(), dropped
}
