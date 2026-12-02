package torrent

import (
	"fmt"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/handshaker/outgoinghandshaker"
)

// syncPieces flushes every open data file. It must run on the run loop —
// t.files belongs to it — and it precedes every resume-bitfield write, so a
// persisted bit always describes bytes already durable (no O_SYNC writes).
// Every file is attempted; any failure makes the caller withhold its bitfield.
func (t *torrent) syncPieces() error {
	t.syncingSince.Store(time.Now().UnixNano())
	defer t.syncingSince.Store(0)
	var firstErr error
	for _, f := range t.files {
		if f.Storage == nil {
			continue
		}
		if err := f.Storage.Sync(); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("cannot sync %q: %w", f.Name, err)
			}
		}
	}
	return firstErr
}

// writeBitfield persists a snapshot of the verified bitfield. The order is
// load-bearing: snapshot, then flush data, then write — a stored bit never
// anticipates undurable data.
func (t *torrent) writeBitfield() error {
	var snapshot []byte
	t.mBitfield.RLock()
	if t.bitfield != nil {
		snapshot = append([]byte(nil), t.bitfield.Bytes()...)
	}
	t.mBitfield.RUnlock()
	if err := t.syncPieces(); err != nil {
		err = fmt.Errorf("cannot write bitfield to resume db because torrent data could not be synced: %w", err)
		t.log.Error(err)
		return err
	}
	if snapshot == nil {
		return nil
	}
	if err := t.session.resumer.WriteBitfield(t.id, snapshot); err != nil {
		t.log.Errorf("cannot write bitfield to resume db: %s", err)
		return err
	}
	return nil
}

// trimPiecePool drops every recycled piece buffer. Nothing else allocates
// from it while the download is over, so the memory a burst of pieces left
// reachable can go back to the collector at once instead of waiting for a
// collection: a torrent with 2 MiB pieces stops holding megabytes after it
// completes or stops.
func (t *torrent) trimPiecePool() {
	if t.piecePool != nil {
		t.piecePool.TrimTo(0)
	}
}

// setCompleted updates completed under mBitfield so concurrent announcerFields
// snapshots never race with run-loop completion transitions.
func (t *torrent) setCompleted(v bool) {
	t.mBitfield.Lock()
	t.completed = v
	t.mBitfield.Unlock()
}

// checkCompletion flips a torrent to seed the first time every wanted piece
// lands. The transition tears down the download machinery (handshakers,
// webseeds, picker, address pool), tells peers we lost interest (BEP 21
// re-handshake), drops the uninterested, and fires the completion hook once.
func (t *torrent) checkCompletion() bool {
	if t.completed {
		return true
	}
	if !t.wantedComplete() {
		return false
	}
	t.setCompleted(true)
	close(t.completeC)
	for h := range t.outgoingHandshakers {
		h.Close()
		// A closed handshaker never reports back; free its IP now.
		delete(t.connectedPeerIPs, h.Addr.IP.String())
	}
	t.outgoingHandshakers = make(map[*outgoinghandshaker.OutgoingHandshaker]struct{})
	t.stopWebseedDownloads()
	for pe := range t.peers {
		if pe.ExtensionsEnabled {
			t.sendExtensionHandshake(pe)
		}
	}
	for pe := range t.peers {
		if !pe.PeerInterested {
			t.closePeer(pe)
		}
	}
	t.addrList.Reset()
	for _, m := range t.pieceDownloaders {
		for _, pd := range m {
			t.closePieceDownloader(pd)
			pd.CancelPending()
		}
	}
	t.piecePicker = nil
	// The piece downloaders were just retired, so their buffers are back in
	// the pool: a seeding torrent needs none of them. A write still in flight
	// returns its own buffer later, and endPieceWrite trims again when the
	// ring empties.
	t.trimPiecePool()
	t.updateSeedDuration(time.Now())
	if t.superSeeding {
		t.initSuperAvail()
		t.superSeedAllPeers()
	}
	if !t.completeCmdRun && len(t.session.config.OnCompleteCmd) > 0 {
		go t.session.runOnCompleteCmd(t)
		t.completeCmdRun = true
		if err := t.session.resumer.WriteCompleteCmdRun(t.id); err != nil {
			t.stop(err)
		}
	}
	return true
}
