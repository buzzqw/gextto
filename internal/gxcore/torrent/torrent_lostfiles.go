package torrent

// torrent_lostfiles.go: a file that disappears from the disk while the torrent
// is running (deleted or moved by hand). The upload of one of its pieces fails
// to read; the run loop then looks at the files again:
//
//   - every file is gone (or the drive is): the torrent stops with "files
//     missing" and the storage hold looks for them again, as at start;
//   - only some files are gone: the pieces they touched are no longer ours.
//     They leave the bitfield, the peers that negotiated lt_donthave are told
//     (BEP 54) so they stop asking for them, the others get the usual reject,
//     and the pieces are downloaded again like after a restart. The files
//     still on disk keep seeding.

import (
	"os"
	"path/filepath"

	"github.com/buzzqw/gextto/internal/gxcore/internal/allocator"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peerprotocol"
)

// noteUploadReadFailure is called by an upload that could not read a piece
// from the disk, from the peer's writer goroutine: it only wakes the run loop,
// and a burst of failures (every peer asking for the same lost file) wakes it
// once.
func (t *torrent) noteUploadReadFailure() {
	select {
	case t.uploadReadFailedC <- struct{}{}:
	default:
	}
}

// handleUploadReadFailure looks for files that left the disk after an upload
// failed to read. Run loop only.
func (t *torrent) handleUploadReadFailure() {
	if t.info() == nil || t.storage == nil || t.pieces == nil || len(t.files) == 0 {
		return
	}
	if t.status() == Stopped || t.status() == Stopping {
		return
	}
	if t.holdIfStorageMoved() || t.holdForStorage(nil) {
		return
	}
	lost := t.lostPiecesOnDisk()
	if len(lost) == 0 {
		// A read error that is not a missing file (a disk error): nothing is
		// known to be gone, so nothing is revoked.
		t.log.Debugln("an upload could not read a piece, but every file is still on disk")
		return
	}
	dropped := t.dropLostPieces(lost)
	if len(dropped) == 0 {
		return
	}
	t.log.Infof("A file of this torrent was removed from the disk while it was shared: %d of its %d pieces are no longer offered, the peers were told, and they are downloaded again; the files still on disk keep being shared.", len(dropped), len(t.pieces))
}

// lostPiecesOnDisk marks the pieces touching a wanted, non-padding file that is
// not on disk any more. Skipped files live in the parts folder and are left
// alone.
func (t *torrent) lostPiecesOnDisk() map[uint32]bool {
	root := t.storage.RootDir()
	skipped := t.skippedInfoFiles()
	files := make([]allocator.File, len(t.files))
	anyMissing := false
	for i, f := range t.files {
		files[i] = allocator.File{Name: f.Name, Padding: f.Padding}
		if f.Padding || (i < len(skipped) && skipped[i]) {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(f.Name))); os.IsNotExist(err) {
			files[i].Missing = true
			anyMissing = true
		}
	}
	if !anyMissing {
		return nil
	}
	return missingPieces(t.pieces, files)
}

// dropLostPieces takes the lost pieces we had out of the bitfield, tells the
// peers and reopens the download. It returns the pieces it dropped.
func (t *torrent) dropLostPieces(lost map[uint32]bool) []uint32 {
	var dropped []uint32
	t.mBitfield.Lock()
	if t.bitfield != nil {
		for i := range lost {
			if i < t.bitfield.Len() && t.bitfield.Test(i) {
				t.bitfield.Clear(i)
				t.pieces[i].Done = false
				dropped = append(dropped, i)
			}
		}
	}
	t.mBitfield.Unlock()
	if len(dropped) == 0 {
		return nil
	}
	if t.seedVerified != nil {
		for _, i := range dropped {
			if i < t.seedVerified.Len() {
				t.seedVerified.Clear(i)
			}
		}
	}
	if err := t.writeBitfield(); err != nil {
		t.log.Errorf("cannot save the pieces that are left: %s", err)
	}
	t.recomputeWantedMissing()
	t.recomputePeerWanted()
	if t.piecePicker != nil {
		t.piecePicker.RefreshPriorities()
	}
	for pe := range t.peers {
		t.sendDontHave(pe, dropped)
	}
	// A seed becomes a download again: completion, interest and the
	// downloaders follow the pieces that are missing now.
	t.resetCompletionIfWantedMissing()
	for pe := range t.peers {
		t.updateInterestedState(pe)
	}
	t.startPieceDownloaders()
	return dropped
}

// peerSupportsDontHave reports whether the peer advertised lt_donthave in its
// BEP 10 extension handshake.
func peerSupportsDontHave(pe *peer.Peer) bool {
	if pe.ExtensionHandshake == nil {
		return false
	}
	_, ok := pe.ExtensionHandshake.M[peerprotocol.ExtensionKeyDontHave]
	return ok
}

// sendDontHave tells a peer that negotiated BEP 54 which pieces we no longer
// have. A peer without the extension learns it from the rejects of its
// requests (fast extension) or simply gets nothing for them.
func (t *torrent) sendDontHave(pe *peer.Peer, pieces []uint32) {
	if !peerSupportsDontHave(pe) {
		return
	}
	id := pe.ExtensionHandshake.M[peerprotocol.ExtensionKeyDontHave]
	for _, i := range pieces {
		pe.SendMessage(peerprotocol.ExtensionMessage{
			ExtendedMessageID: id,
			Payload:           peerprotocol.DontHaveMessage{Index: i},
		})
	}
}
