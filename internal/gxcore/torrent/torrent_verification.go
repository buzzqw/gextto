package torrent

import (
	"fmt"

	"github.com/buzzqw/gextto/internal/gxcore/internal/peerprotocol"
	"github.com/buzzqw/gextto/internal/gxcore/internal/safego"
	"github.com/buzzqw/gextto/internal/gxcore/internal/verifier"
)

// handleVerifyCommand re-verifies on demand: immediately when stopped (the
// bitfield is dropped and the torrent restarts into verification), or by
// stopping first when running.
func (t *torrent) handleVerifyCommand() {
	t.log.Info("verifying")
	t.stopAfterVerify = true
	// A recheck is asked to read the data: seed mode would claim every piece
	// again on the restart and hash nothing.
	if t.seedMode {
		t.setSeedMode(false)
	}
	if t.status() == Stopped {
		t.pendingVerify = false
		t.mBitfield.Lock()
		t.bitfield = nil
		t.mBitfield.Unlock()
		// A manual recheck is meant to verify everything: a prefix from an
		// earlier interrupted check must not be carried into it.
		t.verifiedPrefix = nil
		t.start()
	} else {
		t.pendingVerify = true
		t.stop(nil)
	}
}

// handleVerificationDone installs the verified bitfield and resumes the
// pipeline: haves fan out to peers, downloads restart, or the torrent stops
// when this was a manual verification or a completed stop-after-download.
func (t *torrent) handleVerificationDone(ve *verifier.Verifier) {
	// The data came from disk: an error must stop this verification, not the
	// daemon (the health-check panics re-raise).
	defer safego.RecoverWith(t.log, "verification handler", nil)
	if t.verifier != ve {
		t.crash("invalid verifier")
	}
	t.verifier = nil
	t.verifiedPrefix = nil
	if out := t.mergeOut; out != nil {
		t.mergeOut = nil
		t.partialBlocks = out.partial
	}

	if ve.Error != nil {
		t.stop(fmt.Errorf("file verification error: %w", ve.Error))
		return
	}
	t.mBitfield.Lock()
	t.bitfield = ve.Bitfield
	t.mBitfield.Unlock()

	if err := t.writeBitfield(); err != nil {
		t.stop(err)
		return
	}
	// The verified bitfield replaces whatever the torrent believed before:
	// rebuild both counters before wantedComplete and interest use them.
	t.recomputeWantedMissing()
	t.recomputePeerWanted()

	var haveMessages []peerprotocol.HaveMessage
	for i := uint32(0); i < t.bitfield.Len(); i++ {
		if t.bitfield.Test(i) {
			t.pieces[i].Done = true
			haveMessages = append(haveMessages, peerprotocol.HaveMessage{Index: i})
		}
	}
	if t.piecePicker != nil {
		t.piecePicker.RefreshPriorities()
	}

	// Verification may demote a seed back to downloader when wanted pieces
	// turn out missing.
	if !t.wantedComplete() {
		t.setCompleted(false)
		if t.completeC == nil {
			t.completeC = make(chan struct{})
		}
	}

	if t.stopAfterVerify {
		t.stopAfterVerify = false
		t.stop(nil)
		return
	}
	for pe := range t.peers {
		for _, msg := range haveMessages {
			pe.SendMessage(msg)
		}
		t.updateInterestedState(pe)
	}
	if t.checkCompletion() && t.stopAfterDownload {
		t.stopAndSetStoppedOnComplete()
		return
	}
	// Only now does this torrent have verified pieces to lend: wake the
	// siblings that were downloading before its data was known.
	t.notifySiblings()
	t.processQueuedMessages()
	t.addFixedPeers()
	t.startAcceptor()
	t.startAnnouncers()
	t.startPieceDownloaders()
	// A sibling's new data may have arrived while this check/merge ran: merge
	// it now that the pipeline is quitting the exclusive window.
	if t.mergeRecheck {
		t.mergeRecheck = false
		t.handleLaterMergeRequest()
	}
}
